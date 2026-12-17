package main

// This file talks to the Bluesky / AT Protocol network: it parses post URLs,
// resolves handles to DIDs, fetches posts from the public AppView, locates
// the video inside a post's embed, and finds an account's PDS.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// appViewBase is Bluesky's public, unauthenticated AppView API. It serves
// read-only views of posts and profiles to anyone, no account required.
const appViewBase = "https://public.api.bsky.app"

// apiClient is used for small JSON requests. Large downloads use
// downloadClient (see download.go), which has no overall time limit.
var apiClient = &http.Client{Timeout: 30 * time.Second}

// userAgent identifies the tool to the servers it talks to.
func userAgent() string { return "bluesky-video-dl/" + version }

// postRef identifies a post: the author (a handle or a DID) and the post's
// record key ("rkey"), the last part of the post URL.
type postRef struct {
	Actor string
	RKey  string
}

// rkeyPattern matches a valid AT Protocol record key.
var rkeyPattern = regexp.MustCompile(`^[A-Za-z0-9._:~-]{1,512}$`)

// parsePostURL accepts a bsky.app style URL, the same URL without a scheme,
// or an at:// URI, and extracts the author and record key.
//
//	https://bsky.app/profile/<handle-or-did>/post/<rkey>
//	at://<handle-or-did>/app.bsky.feed.post/<rkey>
func parsePostURL(s string) (postRef, error) {
	s = strings.TrimSpace(s)
	bad := fmt.Errorf("%q does not look like a Bluesky post URL (expected https://bsky.app/profile/<handle>/post/<id>)", s)

	if rest, ok := strings.CutPrefix(s, "at://"); ok {
		parts := strings.Split(strings.Trim(rest, "/"), "/")
		if len(parts) != 3 || parts[1] != "app.bsky.feed.post" || !rkeyPattern.MatchString(parts[2]) {
			return postRef{}, bad
		}
		return postRef{Actor: parts[0], RKey: parts[2]}, nil
	}

	if !strings.Contains(s, "://") {
		s = "https://" + s
	}
	u, err := url.Parse(s)
	if err != nil {
		return postRef{}, bad
	}
	// Look for ".../profile/<actor>/post/<rkey>" anywhere in the path, so that
	// URLs from other Bluesky web clients with the same layout also work.
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	for i := 0; i+3 < len(parts); i++ {
		if parts[i] == "profile" && parts[i+2] == "post" {
			actor, _ := url.PathUnescape(parts[i+1])
			rkey := parts[i+3]
			if actor == "" || !rkeyPattern.MatchString(rkey) {
				return postRef{}, bad
			}
			return postRef{Actor: actor, RKey: rkey}, nil
		}
	}
	return postRef{}, bad
}

// xrpcError is the JSON body an AT Protocol server returns on failure.
type xrpcError struct {
	Error   string `json:"error"`
	Message string `json:"message"`
}

// getJSON performs a GET request and decodes a JSON response into out.
// Non-2xx responses are turned into errors that include the server's message.
func getJSON(ctx context.Context, rawURL string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", userAgent())
	req.Header.Set("Accept", "application/json")
	resp, err := apiClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		var xe xrpcError
		if json.Unmarshal(body, &xe) == nil && (xe.Error != "" || xe.Message != "") {
			return fmt.Errorf("%s: HTTP %d: %s %s", hostOf(rawURL), resp.StatusCode, xe.Error, xe.Message)
		}
		return fmt.Errorf("%s: HTTP %d", hostOf(rawURL), resp.StatusCode)
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("%s: bad JSON response: %w", hostOf(rawURL), err)
	}
	return nil
}

// hostOf returns just the host part of a URL, for short error messages.
func hostOf(rawURL string) string {
	if u, err := url.Parse(rawURL); err == nil && u.Host != "" {
		return u.Host
	}
	return rawURL
}

// resolveHandle turns a handle such as "emollick.bsky.social" into a DID.
func resolveHandle(ctx context.Context, handle string) (string, error) {
	handle = strings.TrimPrefix(handle, "@")
	var out struct {
		DID string `json:"did"`
	}
	u := appViewBase + "/xrpc/com.atproto.identity.resolveHandle?handle=" + url.QueryEscape(handle)
	if err := getJSON(ctx, u, &out); err != nil {
		return "", fmt.Errorf("could not resolve handle @%s: %w", handle, err)
	}
	if !strings.HasPrefix(out.DID, "did:") {
		return "", fmt.Errorf("could not resolve handle @%s", handle)
	}
	return out.DID, nil
}

// actor is the author block of a post view.
type actor struct {
	DID    string `json:"did"`
	Handle string `json:"handle"`
}

// postView is the subset of app.bsky.feed.defs#postView that this tool uses.
// Record is the post record exactly as the author wrote it; Embed is the
// AppView's "hydrated" view of the embed, which adds things like the HLS
// playlist URL. Both are kept raw and decoded on demand.
type postView struct {
	URI    string          `json:"uri"`
	Author actor           `json:"author"`
	Record json.RawMessage `json:"record"`
	Embed  json.RawMessage `json:"embed"`
}

// getPost fetches one post from the AppView. The at:// URI must use the DID,
// not the handle: the AppView answers a handle-based URI with an error.
func getPost(ctx context.Context, did, rkey string) (*postView, error) {
	uri := "at://" + did + "/app.bsky.feed.post/" + rkey
	var out struct {
		Posts []postView `json:"posts"`
	}
	u := appViewBase + "/xrpc/app.bsky.feed.getPosts?uris=" + url.QueryEscape(uri)
	if err := getJSON(ctx, u, &out); err != nil {
		return nil, fmt.Errorf("could not fetch the post: %w", err)
	}
	if len(out.Posts) == 0 {
		return nil, errors.New("post not found (it may have been deleted, or the author may limit who can see it)")
	}
	return &out.Posts[0], nil
}

// videoInfo describes the video found in a post.
type videoInfo struct {
	OwnerDID    string // DID of the account whose repository holds the video blob
	OwnerHandle string // that account's handle, for messages
	CID         string // content identifier (hash) of the original uploaded file
	Playlist    string // HLS master playlist URL on video.bsky.app
	MimeType    string // MIME type of the original upload, e.g. "video/mp4"
	Quoted      bool   // true if the video belongs to a quoted post
	// Width and Height come from the embed's "aspectRatio", which the
	// Bluesky app fills in with the uploaded video's pixel dimensions.
	// Zero if absent.
	Width, Height int
}

// embedView is a loose decoding of the several embed view types. Only the
// fields relevant to finding a video are listed; which ones are present
// depends on Type.
type embedView struct {
	Type     string `json:"$type"`
	CID      string `json:"cid"`      // video#view
	Playlist string `json:"playlist"` // video#view
	Aspect   *struct {
		Width  int `json:"width"`
		Height int `json:"height"`
	} `json:"aspectRatio"` // video#view
	Media  json.RawMessage `json:"media"`  // recordWithMedia#view
	Record json.RawMessage `json:"record"` // record#view, recordWithMedia#view
}

// viewRecord is a quoted post as it appears inside a record#view embed.
type viewRecord struct {
	Type   string            `json:"$type"`
	Author actor             `json:"author"`
	Value  json.RawMessage   `json:"value"`
	Embeds []json.RawMessage `json:"embeds"`
}

// findVideo locates the video in a post. It looks first at the post's own
// embed (a plain video, or a video alongside a quoted post), and only then
// inside a quoted post, so that "the video in this post" means the post's
// own video whenever it has one.
func findVideo(p *postView) (*videoInfo, error) {
	if len(p.Embed) == 0 {
		return nil, errors.New("this post has no attached media")
	}
	v := findVideoInEmbed(p.Embed, p.Author, p.Record, false)
	if v == nil {
		return nil, errors.New("this post has no video (it may have images, a link card or a GIF from an external site instead)")
	}
	return v, nil
}

// findVideoInEmbed searches one embed view. author and record describe the
// post that owns this embed; quoted says whether that post is a quoted one.
func findVideoInEmbed(raw json.RawMessage, author actor, record json.RawMessage, quoted bool) *videoInfo {
	var e embedView
	if json.Unmarshal(raw, &e) != nil {
		return nil
	}
	switch e.Type {
	case "app.bsky.embed.video#view":
		if e.Playlist == "" {
			return nil
		}
		v := &videoInfo{
			OwnerDID:    author.DID,
			OwnerHandle: author.Handle,
			CID:         e.CID,
			Playlist:    e.Playlist,
			MimeType:    mimeFromRecord(record),
			Quoted:      quoted,
		}
		if e.Aspect != nil {
			v.Width, v.Height = e.Aspect.Width, e.Aspect.Height
		}
		return v

	case "app.bsky.embed.recordWithMedia#view":
		// A post that quotes another post AND carries its own media. Its own
		// media wins; the quoted post (in Record, a record#view) is the
		// fallback.
		if len(e.Media) > 0 {
			if v := findVideoInEmbed(e.Media, author, record, quoted); v != nil {
				return v
			}
		}
		if len(e.Record) > 0 && !quoted {
			return findVideoInEmbed(e.Record, author, record, quoted)
		}

	case "app.bsky.embed.record#view":
		// A quoted post. Its embed list holds that post's own media. Only
		// one level of quoting is followed: Bluesky itself does not show
		// media from a quote of a quote.
		if quoted {
			return nil
		}
		var vr viewRecord
		if json.Unmarshal(e.Record, &vr) != nil || vr.Type != "app.bsky.embed.record#viewRecord" {
			return nil
		}
		for _, sub := range vr.Embeds {
			if v := findVideoInEmbed(sub, vr.Author, vr.Value, true); v != nil {
				return v
			}
		}
	}
	return nil
}

// mimeFromRecord reads the original upload's MIME type out of the post record
// (the embed's "video" blob reference). An empty string means unknown.
func mimeFromRecord(record json.RawMessage) string {
	type blobRef struct {
		MimeType string `json:"mimeType"`
	}
	var r struct {
		Embed struct {
			Video *blobRef `json:"video"` // app.bsky.embed.video
			Media *struct {
				Video *blobRef `json:"video"` // app.bsky.embed.recordWithMedia
			} `json:"media"`
		} `json:"embed"`
	}
	if json.Unmarshal(record, &r) != nil {
		return ""
	}
	if r.Embed.Video != nil {
		return r.Embed.Video.MimeType
	}
	if r.Embed.Media != nil && r.Embed.Media.Video != nil {
		return r.Embed.Media.Video.MimeType
	}
	return ""
}

// didDocument is the part of a DID document needed to find the PDS.
type didDocument struct {
	Service []struct {
		ID              string `json:"id"`
		Type            string `json:"type"`
		ServiceEndpoint any    `json:"serviceEndpoint"`
	} `json:"service"`
}

// pdsEndpoint returns the URL of the AT Protocol PDS listed in a DID document.
func (d *didDocument) pdsEndpoint() string {
	for _, s := range d.Service {
		if strings.HasSuffix(s.ID, "#atproto_pds") || s.Type == "AtprotoPersonalDataServer" {
			if ep, ok := s.ServiceEndpoint.(string); ok && strings.HasPrefix(ep, "https://") {
				return strings.TrimRight(ep, "/")
			}
		}
	}
	return ""
}

// resolvePDS finds the Personal Data Server that hosts an account's data,
// which is where the original video blob lives.
//
//   - did:plc identities are looked up in the PLC directory (plc.directory).
//   - did:web identities publish their document at
//     https://<host>/.well-known/did.json.
//
// If that lookup fails (for instance a firewall blocks plc.directory), the
// bsky.social entryway is asked as a fallback. It can answer for accounts
// hosted by Bluesky itself, which is most of them.
func resolvePDS(ctx context.Context, did string) (string, error) {
	var docURL string
	switch {
	case strings.HasPrefix(did, "did:plc:"):
		docURL = "https://plc.directory/" + did
	case strings.HasPrefix(did, "did:web:"):
		// did:web:example.com -> https://example.com/.well-known/did.json.
		// A port is written percent-encoded in the DID (example.com%3A8443).
		host, err := url.PathUnescape(strings.TrimPrefix(did, "did:web:"))
		if err != nil || strings.Contains(host, "/") {
			return "", fmt.Errorf("unsupported did:web identifier %s", did)
		}
		docURL = "https://" + host + "/.well-known/did.json"
	default:
		return "", fmt.Errorf("unsupported DID method in %s", did)
	}

	var doc didDocument
	firstErr := getJSON(ctx, docURL, &doc)
	if firstErr == nil {
		if ep := doc.pdsEndpoint(); ep != "" {
			return ep, nil
		}
		firstErr = errors.New("DID document lists no PDS")
	}
	logv("DID document lookup failed (%v); asking bsky.social instead", firstErr)

	// Fallback: com.atproto.repo.describeRepo includes the DID document.
	var dr struct {
		DIDDoc didDocument `json:"didDoc"`
	}
	u := "https://bsky.social/xrpc/com.atproto.repo.describeRepo?repo=" + url.QueryEscape(did)
	if err := getJSON(ctx, u, &dr); err == nil {
		if ep := dr.DIDDoc.pdsEndpoint(); ep != "" {
			return ep, nil
		}
	}
	return "", fmt.Errorf("could not find the author's PDS: %w", firstErr)
}
