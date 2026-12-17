package main

// This file holds the HTTP download helpers and the "original upload" path:
// fetching the video blob from the author's PDS and checking it against its
// CID before saving it.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base32"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"
)

// downloadClient is used for media downloads. It has no overall timeout,
// because a large file on a slow link can legitimately take minutes, but it
// does time out a server that never starts answering. Redirects are followed
// automatically (the PDS answers getBlob with a redirect to cloud storage,
// and video.bsky.app redirects segments to its CDN).
var downloadClient = &http.Client{
	Transport: &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   30 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConnsPerHost:   4,
		ForceAttemptHTTP2:     true,
	},
}

// openURL starts a GET request and returns the response if the status is 2xx.
// The caller must close the body.
func openURL(ctx context.Context, rawURL string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent())
	resp, err := downloadClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		resp.Body.Close()
		return nil, &statusError{host: hostOf(rawURL), code: resp.StatusCode}
	}
	return resp, nil
}

// fetchBytes downloads a (small or medium sized) resource into memory,
// retrying a few times on network errors and server-side (5xx) failures.
func fetchBytes(ctx context.Context, rawURL string) ([]byte, error) {
	var lastErr error
	for attempt := 1; attempt <= 4; attempt++ {
		if attempt > 1 {
			logv("retrying %s (attempt %d): %v", hostOf(rawURL), attempt, lastErr)
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Duration(attempt-1) * time.Second):
			}
		}
		resp, err := openURL(ctx, rawURL)
		if err != nil {
			lastErr = err
			if !isRetryable(err) {
				break
			}
			continue
		}
		data, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err == nil {
			return data, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

// isRetryable reports whether a failed request is worth trying again:
// network-level errors and 5xx/429 responses are, other HTTP errors are not.
func isRetryable(err error) bool {
	if errors.Is(err, context.Canceled) {
		return false
	}
	var se *statusError
	if errors.As(err, &se) {
		return se.code >= 500 || se.code == http.StatusTooManyRequests
	}
	return true
}

// statusError is returned by openURL for a non-2xx HTTP response.
type statusError struct {
	host string
	code int
}

func (e *statusError) Error() string {
	return fmt.Sprintf("%s: HTTP %d %s", e.host, e.code, http.StatusText(e.code))
}

// progressWriter prints a percentage (or a byte count when the total size is
// unknown) while data flows through it. It rewrites one line using '\r',
// which works in both the Windows console and Unix terminals.
type progressWriter struct {
	label   string
	total   int64
	written int64
	lastPct int64
	lastAt  time.Time
}

func (p *progressWriter) Write(b []byte) (int, error) {
	p.written += int64(len(b))
	if p.total > 0 {
		pct := p.written * 100 / p.total
		// Redraw at most 5 times a second, but always show 100%.
		if pct != p.lastPct && (pct == 100 || time.Since(p.lastAt) > 200*time.Millisecond) {
			p.lastPct, p.lastAt = pct, time.Now()
			fmt.Fprintf(os.Stderr, "\r%s %3d%% (%s of %s)", p.label, pct, humanBytes(p.written), humanBytes(p.total))
		}
	} else if time.Since(p.lastAt) > 200*time.Millisecond {
		p.lastAt = time.Now()
		fmt.Fprintf(os.Stderr, "\r%s %s", p.label, humanBytes(p.written))
	}
	return len(b), nil
}

// done ends the progress line.
func (p *progressWriter) done() {
	if p.total <= 0 {
		fmt.Fprintf(os.Stderr, "\r%s %s", p.label, humanBytes(p.written))
	}
	fmt.Fprintln(os.Stderr)
}

// humanBytes formats a byte count as e.g. "9.3 MB".
func humanBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d bytes", n)
}

// downloadOriginal fetches the original uploaded video file from the owner's
// PDS with com.atproto.sync.getBlob and saves it to outPath.
//
// The file is written to a temporary name in the same directory first and
// renamed only after its hash has been checked, so an interrupted or corrupt
// download never leaves a file that looks complete.
func downloadOriginal(ctx context.Context, v *videoInfo, outPath string) error {
	if v.CID == "" || v.OwnerDID == "" {
		return errors.New("the post does not name the video's blob")
	}
	pds, err := resolvePDS(ctx, v.OwnerDID)
	if err != nil {
		return err
	}
	logv("PDS is %s", pds)

	blobURL := pds + "/xrpc/com.atproto.sync.getBlob?did=" + url.QueryEscape(v.OwnerDID) + "&cid=" + url.QueryEscape(v.CID)
	resp, err := openURL(ctx, blobURL)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	tmp, err := os.CreateTemp(filepath.Dir(outPath), ".bluesky-video-dl-*.part")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			tmp.Close()
			os.Remove(tmpName)
		}
	}()

	// Hash while writing: the file is read from the network only once.
	hasher := sha256.New()
	prog := &progressWriter{label: "Downloading original upload:", total: resp.ContentLength}
	_, err = io.Copy(io.MultiWriter(tmp, hasher, prog), resp.Body)
	prog.done()
	if err != nil {
		return err
	}
	// CreateTemp makes files readable by the owner only; give the saved
	// video ordinary permissions (on Windows this only clears read-only).
	_ = tmp.Chmod(0o644)
	if err := tmp.Close(); err != nil {
		return err
	}

	// Check the content against the CID, which is a hash of the file.
	want, err := sha256FromCID(v.CID)
	switch {
	case err != nil:
		logf("Note: could not check the file against its CID (%v).", err)
	case !bytes.Equal(want, hasher.Sum(nil)):
		return errors.New("downloaded file does not match its CID (corrupt or altered in transit)")
	default:
		logv("SHA-256 matches the CID")
	}

	if err := os.Rename(tmpName, outPath); err != nil {
		return err
	}
	ok = true
	logf("Saved the original upload (%s).", humanBytes(prog.written))
	return nil
}

// sha256FromCID extracts the SHA-256 digest from a CID.
//
// Blob CIDs are CIDv1 strings in multibase base32, recognizable by their
// "b" prefix ("bafkrei..."). Decoded, a CIDv1 is a sequence of unsigned
// varints and bytes:
//
//	<version=1> <content codec> <hash function code> <digest length> <digest>
//
// For blobs the codec is 0x55 ("raw") and the hash function is 0x12
// (SHA2-256) with a 32-byte digest. Other combinations are reported as
// unsupported rather than guessed at.
func sha256FromCID(cid string) ([]byte, error) {
	if len(cid) < 2 || cid[0] != 'b' {
		return nil, fmt.Errorf("unsupported CID encoding %q", cid)
	}
	raw, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(toUpperASCII(cid[1:]))
	if err != nil {
		return nil, fmt.Errorf("bad CID: %w", err)
	}
	r := bytes.NewReader(raw)
	readVarint := func() (uint64, error) {
		var x uint64
		for shift := uint(0); shift < 64; shift += 7 {
			b, err := r.ReadByte()
			if err != nil {
				return 0, errors.New("truncated CID")
			}
			x |= uint64(b&0x7f) << shift
			if b < 0x80 {
				return x, nil
			}
		}
		return 0, errors.New("bad varint in CID")
	}
	version, err := readVarint()
	if err != nil {
		return nil, err
	}
	if version != 1 {
		return nil, fmt.Errorf("unsupported CID version %d", version)
	}
	if _, err := readVarint(); err != nil { // content codec (0x55 raw for blobs)
		return nil, err
	}
	hashCode, err := readVarint()
	if err != nil {
		return nil, err
	}
	length, err := readVarint()
	if err != nil {
		return nil, err
	}
	if hashCode != 0x12 || length != 32 {
		return nil, fmt.Errorf("CID uses hash function 0x%x, not SHA-256", hashCode)
	}
	digest := make([]byte, 32)
	if _, err := io.ReadFull(r, digest); err != nil {
		return nil, errors.New("truncated CID digest")
	}
	return digest, nil
}

// toUpperASCII upper-cases a base32 string (multibase "b" is lower case,
// while Go's base32 decoder expects the RFC 4648 upper-case alphabet).
func toUpperASCII(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'a' && c <= 'z' {
			b[i] = c - 'a' + 'A'
		}
	}
	return string(b)
}
