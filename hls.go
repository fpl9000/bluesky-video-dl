package main

// This file handles Bluesky's HLS (HTTP Live Streaming) stream: parsing the
// master and media playlists, choosing a rendition, downloading its MPEG-TS
// segments, and handing them to the remuxer to produce an MP4.
//
// HLS in one paragraph: a "master" playlist (.m3u8 text file) lists several
// renditions ("variants") of the same video at different resolutions and
// bitrates. Each variant has its own "media" playlist, which lists the URLs
// of short segments (here MPEG-TS files of about 6 seconds each). Playing
// the segments one after another gives the whole video. Bluesky's segments
// carry H.264 video and AAC audio multiplexed together.

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// qualityKind says how the -q flag picks a variant.
type qualityKind int

const (
	qualityBest   qualityKind = iota // highest resolution available
	qualityWorst                     // lowest resolution available
	qualityHeight                    // a specific resolution, e.g. 720
)

// quality is the parsed -q flag.
type quality struct {
	kind qualityKind
	p    int // for qualityHeight: the "p" number (the short side, as in 720p)
}

// parseQuality accepts "best", "worst", "720", "720p" and the like.
func parseQuality(s string) (quality, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	switch s {
	case "", "best", "highest", "max":
		return quality{kind: qualityBest}, nil
	case "worst", "lowest", "min":
		return quality{kind: qualityWorst}, nil
	}
	n, err := strconv.Atoi(strings.TrimSuffix(s, "p"))
	if err != nil || n <= 0 {
		return quality{}, fmt.Errorf("-q must be best, worst or a resolution such as 720, not %q", s)
	}
	return quality{kind: qualityHeight, p: n}, nil
}

// variant is one rendition listed in a master playlist.
type variant struct {
	uri        *url.URL
	bandwidth  int
	width      int
	height     int
	codecs     string
	audioGroup string // GROUP-ID of a separate audio rendition, if any
}

// pValue is the variant's "p" number. Video resolutions are named after the
// short side of the frame (a portrait 720x1280 video is "720p"), so this is
// the smaller of width and height. Zero means unknown.
func (v variant) pValue() int {
	if v.width == 0 || v.height == 0 {
		return 0
	}
	return min(v.width, v.height)
}

func (v variant) String() string {
	if v.width > 0 {
		return fmt.Sprintf("%dp (%dx%d, %d kbit/s)", v.pValue(), v.width, v.height, v.bandwidth/1000)
	}
	return fmt.Sprintf("%d kbit/s", v.bandwidth/1000)
}

// audioRendition is an #EXT-X-MEDIA:TYPE=AUDIO entry that has its own URI,
// i.e. audio delivered separately from the video.
type audioRendition struct {
	groupID string
	uri     *url.URL
}

// masterPlaylist holds what was parsed from a master playlist.
type masterPlaylist struct {
	variants []variant
	audio    []audioRendition
}

// parseAttributes splits an HLS attribute list such as
// `BANDWIDTH=984368,CODECS="avc1.4d401e,mp4a.40.2",RESOLUTION=360x640`
// into a map. Quoted values may contain commas.
func parseAttributes(s string) map[string]string {
	attrs := map[string]string{}
	for len(s) > 0 {
		eq := strings.IndexByte(s, '=')
		if eq < 0 {
			break
		}
		key := strings.TrimSpace(s[:eq])
		s = s[eq+1:]
		var val string
		if strings.HasPrefix(s, `"`) {
			end := strings.IndexByte(s[1:], '"')
			if end < 0 {
				val, s = s[1:], ""
			} else {
				val, s = s[1:1+end], s[2+end:]
			}
			s = strings.TrimPrefix(s, ",")
		} else if comma := strings.IndexByte(s, ','); comma >= 0 {
			val, s = s[:comma], s[comma+1:]
		} else {
			val, s = s, ""
		}
		attrs[key] = val
	}
	return attrs
}

// parseMaster parses a master playlist. base is the playlist's own URL,
// against which relative URIs are resolved.
func parseMaster(base *url.URL, text string) (*masterPlaylist, error) {
	m := &masterPlaylist{}
	var pending map[string]string // attributes of the last #EXT-X-STREAM-INF
	sc := bufio.NewScanner(strings.NewReader(text))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		switch {
		case line == "":
		case strings.HasPrefix(line, "#EXT-X-STREAM-INF:"):
			pending = parseAttributes(strings.TrimPrefix(line, "#EXT-X-STREAM-INF:"))
		case strings.HasPrefix(line, "#EXT-X-MEDIA:"):
			a := parseAttributes(strings.TrimPrefix(line, "#EXT-X-MEDIA:"))
			if a["TYPE"] == "AUDIO" && a["URI"] != "" {
				u, err := base.Parse(a["URI"])
				if err == nil {
					m.audio = append(m.audio, audioRendition{groupID: a["GROUP-ID"], uri: u})
				}
			}
		case strings.HasPrefix(line, "#"):
			// Other tags and comments are not needed.
		default:
			// A URI line: it belongs to the preceding #EXT-X-STREAM-INF.
			if pending == nil {
				continue
			}
			u, err := base.Parse(line)
			if err != nil {
				return nil, fmt.Errorf("bad variant URI %q: %w", line, err)
			}
			v := variant{uri: u, codecs: pending["CODECS"], audioGroup: pending["AUDIO"]}
			v.bandwidth, _ = strconv.Atoi(pending["BANDWIDTH"])
			if w, h, ok := strings.Cut(pending["RESOLUTION"], "x"); ok {
				v.width, _ = strconv.Atoi(w)
				v.height, _ = strconv.Atoi(h)
			}
			m.variants = append(m.variants, v)
			pending = nil
		}
	}
	return m, sc.Err()
}

// parseMedia parses a media playlist and returns its segment URLs in order.
// Encrypted streams and fragmented-MP4 segments are rejected, because the
// remuxer only reads plain MPEG transport streams.
func parseMedia(base *url.URL, text string) ([]*url.URL, error) {
	var segs []*url.URL
	sc := bufio.NewScanner(strings.NewReader(text))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		switch {
		case line == "":
		case strings.HasPrefix(line, "#EXT-X-KEY:"):
			a := parseAttributes(strings.TrimPrefix(line, "#EXT-X-KEY:"))
			if a["METHOD"] != "" && a["METHOD"] != "NONE" {
				return nil, errors.New("the stream is encrypted, which this tool does not support")
			}
		case strings.HasPrefix(line, "#EXT-X-MAP:"):
			return nil, errors.New("the stream uses fragmented MP4 segments, which this tool does not support")
		case strings.HasPrefix(line, "#"):
		default:
			u, err := base.Parse(line)
			if err != nil {
				return nil, fmt.Errorf("bad segment URI %q: %w", line, err)
			}
			segs = append(segs, u)
		}
	}
	if len(segs) == 0 {
		return nil, errors.New("the media playlist lists no segments")
	}
	return segs, sc.Err()
}

// chooseVariant picks the variant that matches the requested quality.
// For a specific resolution it takes an exact match if there is one, else
// the best variant not above the request, else the lowest available.
func chooseVariant(vs []variant, q quality) variant {
	sorted := append([]variant(nil), vs...)
	// Order from lowest to highest quality: by resolution, then bitrate.
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i].pValue() != sorted[j].pValue() {
			return sorted[i].pValue() < sorted[j].pValue()
		}
		return sorted[i].bandwidth < sorted[j].bandwidth
	})
	switch q.kind {
	case qualityWorst:
		return sorted[0]
	case qualityHeight:
		// Walk from highest to lowest quality. An exact match wins (the
		// highest-bitrate one, if there are several); otherwise remember
		// the first, i.e. highest, variant that is below the request.
		var below *variant
		for i := len(sorted) - 1; i >= 0; i-- {
			if sorted[i].pValue() == q.p {
				return sorted[i]
			}
			if below == nil && sorted[i].pValue() < q.p {
				below = &sorted[i]
			}
		}
		if below != nil {
			return *below
		}
		return sorted[0] // everything is above the request: take the lowest
	}
	return sorted[len(sorted)-1]
}

// downloadHLSToMP4 downloads one rendition of the HLS stream and remuxes it
// into an MP4 at outPath. If the remux fails (for example because Bluesky
// someday switches to a codec the remuxer does not understand), the raw
// transport stream is kept instead, as a .ts file that VLC and most other
// players can still play, and its path is returned with a warning.
func downloadHLSToMP4(ctx context.Context, playlistURL string, q quality, outPath string) (string, error) {
	base, err := url.Parse(playlistURL)
	if err != nil {
		return "", fmt.Errorf("bad playlist URL: %w", err)
	}
	body, err := fetchBytes(ctx, playlistURL)
	if err != nil {
		return "", fmt.Errorf("could not fetch the video playlist: %w", err)
	}
	text := string(body)
	if !strings.HasPrefix(strings.TrimSpace(text), "#EXTM3U") {
		return "", errors.New("the video playlist is not an HLS playlist")
	}

	// A master playlist lists variants; if this is already a media playlist
	// (it has #EXTINF segment entries), use it directly.
	mediaURL := base
	var audioURL *url.URL
	if !strings.Contains(text, "#EXTINF") {
		master, err := parseMaster(base, text)
		if err != nil {
			return "", err
		}
		if len(master.variants) == 0 {
			return "", errors.New("the video playlist lists no renditions")
		}
		for _, v := range master.variants {
			logv("available: %s %s", v, v.codecs)
		}
		v := chooseVariant(master.variants, q)
		if q.kind == qualityHeight && v.pValue() != q.p {
			logf("No %dp rendition; using the closest available.", q.p)
		}
		logf("Using Bluesky's stream at %s.", v)
		mediaURL = v.uri
		// Separate audio (not used by Bluesky today, but allowed by HLS).
		if v.audioGroup != "" {
			for _, a := range master.audio {
				if a.groupID == v.audioGroup {
					audioURL = a.uri
					break
				}
			}
		}
	}

	dir := filepath.Dir(outPath)
	videoTS, err := downloadSegments(ctx, mediaURL, dir, "video")
	if err != nil {
		return "", err
	}
	defer os.Remove(videoTS) // removed unless it was renamed to the .ts fallback
	var audioTS string
	if audioURL != nil {
		audioTS, err = downloadSegments(ctx, audioURL, dir, "audio")
		if err != nil {
			return "", err
		}
		defer os.Remove(audioTS)
	}

	logf("Remuxing to MP4 ...")
	err = remuxTSToMP4(videoTS, audioTS, outPath)
	if err == nil {
		return outPath, nil
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	// Keep the raw stream rather than leaving the user with nothing.
	tsPath := strings.TrimSuffix(outPath, filepath.Ext(outPath)) + ".ts"
	if _, statErr := os.Stat(tsPath); statErr == nil {
		return "", fmt.Errorf("could not convert to MP4 (%v), and %s already exists", err, tsPath)
	}
	if renameErr := os.Rename(videoTS, tsPath); renameErr != nil {
		return "", fmt.Errorf("could not convert to MP4: %w", err)
	}
	logf("Warning: could not convert to MP4 (%v).", err)
	logf("Saved the raw MPEG transport stream instead; VLC and most players can play it.")
	return tsPath, nil
}

// downloadSegments fetches every segment of a media playlist and appends them
// to one temporary .ts file in dir, whose path it returns. MPEG-TS is designed
// to be concatenated this way: each segment starts with its own program
// tables, and timestamps run on continuously from one segment to the next.
func downloadSegments(ctx context.Context, mediaURL *url.URL, dir, what string) (string, error) {
	body, err := fetchBytes(ctx, mediaURL.String())
	if err != nil {
		return "", fmt.Errorf("could not fetch the %s playlist: %w", what, err)
	}
	segs, err := parseMedia(mediaURL, string(body))
	if err != nil {
		return "", err
	}

	f, err := os.CreateTemp(dir, ".bluesky-video-dl-*.ts")
	if err != nil {
		return "", err
	}
	ok := false
	defer func() {
		if !ok {
			f.Close()
			os.Remove(f.Name())
		}
	}()

	var total int64
	for i, seg := range segs {
		fmt.Fprintf(os.Stderr, "\rDownloading %s segment %d of %d (%s)", what, i+1, len(segs), humanBytes(total))
		data, err := fetchBytes(ctx, seg.String())
		if err != nil {
			fmt.Fprintln(os.Stderr)
			return "", fmt.Errorf("segment %d of %d: %w", i+1, len(segs), err)
		}
		if _, err := f.Write(data); err != nil {
			fmt.Fprintln(os.Stderr)
			return "", err
		}
		total += int64(len(data))
	}
	fmt.Fprintf(os.Stderr, "\rDownloaded %d %s segments (%s).            \n", len(segs), what, humanBytes(total))
	if err := f.Close(); err != nil {
		return "", err
	}
	ok = true
	return f.Name(), nil
}
