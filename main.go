// Command bluesky-video-dl downloads the video attached to a Bluesky post.
//
// Usage:
//
//	bluesky-video-dl [flags] <post-url>
//
// The post URL is the address shown in a browser's address bar when viewing a
// post on bsky.app, for example:
//
//	https://bsky.app/profile/emollick.bsky.social/post/3n4ra53kqws2t
//
// An at:// URI (at://<did-or-handle>/app.bsky.feed.post/<rkey>) is accepted too.
//
// How it works, in brief:
//
//  1. The post is looked up through Bluesky's public, unauthenticated AppView
//     API (public.api.bsky.app), which returns the post's "embed view". A video
//     embed names the video blob's CID and an HLS playlist on video.bsky.app.
//
//  2. By default the tool downloads the ORIGINAL uploaded file (the "blob")
//     from the author's Personal Data Server (PDS), which it finds through the
//     author's DID document. The original is usually higher resolution than
//     anything Bluesky's streaming service offers (for example 1080p versus a
//     720p maximum), and it is already an MP4, so it is saved byte for byte.
//     Its SHA-256 hash is checked against the CID, which is a content hash.
//
//  3. If the original cannot be fetched (or -source hls is given, or a lower
//     -quality is asked for), the tool falls back to Bluesky's HLS stream:
//     it downloads the MPEG transport stream (.ts) segments of one rendition
//     and remuxes them, in pure Go, into a regular MP4 file. Remuxing means
//     the H.264 video and AAC audio are copied unchanged into a new container;
//     nothing is re-encoded, so no quality is lost and no ffmpeg is needed.
//
// The program uses only the Go standard library, so it builds into a single
// self-contained executable for Windows (or any other platform Go supports).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
)

// version is overwritten at build time with -ldflags "-X main.version=...".
var version = "dev"

// options holds the parsed command-line settings.
type options struct {
	output  string // -o: output file name, or an existing directory to save into
	quality string // -q: "best", "worst", or a resolution such as 720 or 720p
	source  string // -source: "auto", "original" or "hls"
	force   bool   // -f: overwrite an existing output file
	verbose bool   // -v: print extra diagnostic detail
}

// logv prints a diagnostic line to stderr when -v was given.
var verboseLogging bool

func logv(format string, args ...any) {
	if verboseLogging {
		fmt.Fprintf(os.Stderr, "  "+format+"\n", args...)
	}
}

// logf prints a normal progress line to stderr. Progress goes to stderr so
// that stdout stays clean; the only thing printed to stdout is the final path.
func logf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
}

func main() {
	opts, postArg, err := parseArgs(os.Args[1:])
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(0)
		}
		fmt.Fprintln(os.Stderr, "error:", err)
		fmt.Fprintln(os.Stderr, "Run 'bluesky-video-dl -h' for help.")
		os.Exit(2)
	}
	verboseLogging = opts.verbose

	// Cancel cleanly (removing partial files) when the user presses Ctrl+C.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	path, err := run(ctx, opts, postArg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	// Print the saved file's path on stdout so scripts can capture it.
	fmt.Println(path)
}

// parseArgs parses flags and the single positional argument (the post URL).
//
// Go's flag package stops at the first non-flag argument, which would make
// "bluesky-video-dl <url> -o x.mp4" silently ignore "-o x.mp4". To let flags
// appear before or after the URL, parsing is repeated on whatever remains
// after each positional argument is taken off.
func parseArgs(args []string) (options, string, error) {
	var o options
	fs := flag.NewFlagSet("bluesky-video-dl", flag.ContinueOnError)
	fs.StringVar(&o.output, "o", "", "output `file` name, or an existing directory to save into\n(default: <handle>_<post-id>.mp4 in the current directory)")
	fs.StringVar(&o.quality, "q", "best", "`quality`: best, worst, or a resolution such as 720 or 360p. The original\nupload has one fixed resolution, so with -source auto a lower -q (or worst)\nmakes the tool use Bluesky's stream, which offers smaller renditions")
	fs.StringVar(&o.source, "source", "auto", "where to get the video: `auto` (original upload, falling back to HLS),\noriginal (original upload only) or hls (Bluesky's stream only)")
	fs.BoolVar(&o.force, "f", false, "overwrite the output file if it already exists")
	fs.BoolVar(&o.verbose, "v", false, "print extra diagnostic detail")
	showVersion := fs.Bool("version", false, "print the version and exit")
	fs.Usage = func() {
		out := fs.Output()
		fmt.Fprintf(out, "bluesky-video-dl %s: download the video in a Bluesky post\n\n", version)
		fmt.Fprintf(out, "Usage:\n  bluesky-video-dl [flags] <post-url>\n\n")
		fmt.Fprintf(out, "Example:\n  bluesky-video-dl https://bsky.app/profile/emollick.bsky.social/post/3n4ra53kqws2t\n\n")
		fmt.Fprintf(out, "Flags:\n")
		fs.PrintDefaults()
	}

	var positional []string
	for {
		if err := fs.Parse(args); err != nil {
			return o, "", err
		}
		if fs.NArg() == 0 {
			break
		}
		positional = append(positional, fs.Arg(0))
		args = fs.Args()[1:]
	}
	if *showVersion {
		fmt.Println("bluesky-video-dl", version)
		return o, "", flag.ErrHelp
	}
	if len(positional) != 1 {
		fs.Usage()
		return o, "", errors.New("expected exactly one post URL")
	}

	o.source = strings.ToLower(o.source)
	switch o.source {
	case "auto", "original", "hls":
	default:
		return o, "", fmt.Errorf("-source must be auto, original or hls, not %q", o.source)
	}
	if _, err := parseQuality(o.quality); err != nil {
		return o, "", err
	}
	return o, positional[0], nil
}

// run does the actual work and returns the path of the saved file.
func run(ctx context.Context, opts options, postArg string) (string, error) {
	ref, err := parsePostURL(postArg)
	if err != nil {
		return "", err
	}

	// Step 1: turn the handle (if any) into a DID, then fetch the post.
	did := ref.Actor
	if !strings.HasPrefix(did, "did:") {
		logf("Resolving handle @%s ...", ref.Actor)
		did, err = resolveHandle(ctx, ref.Actor)
		if err != nil {
			return "", err
		}
		logv("handle %s is %s", ref.Actor, did)
	}
	post, err := getPost(ctx, did, ref.RKey)
	if err != nil {
		return "", err
	}
	video, err := findVideo(post)
	if err != nil {
		return "", err
	}
	if video.Quoted {
		logf("This post has no video of its own; using the video in the post it quotes (by @%s).", video.OwnerHandle)
	}
	logv("video blob CID %s, owner %s, type %s", video.CID, video.OwnerDID, video.MimeType)
	logv("HLS playlist %s", video.Playlist)

	// Step 2: work out the output path. The default name is built from the
	// handle of the post's author and the post's record key, which together
	// identify the post uniquely.
	handle := post.Author.Handle
	if handle == "" || handle == "handle.invalid" {
		handle = did
	}
	defaultName := sanitizeFileName(handle + "_" + ref.RKey + ".mp4")
	outPath, err := chooseOutputPath(opts.output, defaultName)
	if err != nil {
		return "", err
	}

	// Step 3: decide which source to use. In auto mode the original upload
	// is preferred. A -q of "worst", or a resolution below the original's,
	// asks for a smaller file, which only the HLS stream offers. (The
	// original's size comes from the post's aspectRatio field, which the
	// Bluesky app sets to the video's pixel dimensions.)
	q, _ := parseQuality(opts.quality)
	useOriginal := false
	switch opts.source {
	case "original":
		useOriginal = true
		if q.kind != qualityBest {
			logf("Note: -q is ignored with -source original (the original has one fixed resolution).")
		}
	case "auto":
		origP := min(video.Width, video.Height)
		switch q.kind {
		case qualityBest:
			useOriginal = true
		case qualityHeight:
			// Unknown size (origP 0): assume the request is meant for HLS.
			useOriginal = origP > 0 && q.p >= origP
		}
	}

	if useOriginal {
		// An original that is not an MP4 (for example a .mov or .webm upload)
		// is still saved as-is with -source original, but with the right
		// file extension. In auto mode the tool prefers a playable .mp4, so
		// it goes to the HLS stream instead.
		ext := extensionForMime(video.MimeType)
		if ext != ".mp4" && opts.source == "auto" {
			logf("The original upload is %s, not MP4; using Bluesky's stream to get an MP4.", video.MimeType)
		} else {
			if ext != ".mp4" && opts.output == "" {
				outPath = strings.TrimSuffix(outPath, ".mp4") + ext
			}
			if err := checkOverwrite(outPath, opts.force); err != nil {
				return "", err
			}
			err := downloadOriginal(ctx, video, outPath)
			if err == nil {
				return outPath, nil
			}
			if opts.source == "original" || ctx.Err() != nil {
				return "", err
			}
			logf("Could not get the original upload (%v).", err)
			logf("Falling back to Bluesky's HLS stream.")
		}
	}

	if err := checkOverwrite(outPath, opts.force); err != nil {
		return "", err
	}
	return downloadHLSToMP4(ctx, video.Playlist, q, outPath)
}

// chooseOutputPath applies the -o flag. If -o names an existing directory,
// the default file name is placed inside it; otherwise -o is the file name.
func chooseOutputPath(flagValue, defaultName string) (string, error) {
	if flagValue == "" {
		return defaultName, nil
	}
	if st, err := os.Stat(flagValue); err == nil && st.IsDir() {
		return filepath.Join(flagValue, defaultName), nil
	}
	return flagValue, nil
}

// checkOverwrite refuses to replace an existing file unless -f was given.
func checkOverwrite(path string, force bool) error {
	if force {
		return nil
	}
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("%s already exists (use -f to overwrite it)", path)
	}
	return nil
}

// sanitizeFileName replaces characters that Windows does not allow in file
// names. Bluesky handles are DNS names and DIDs contain colons, so in
// practice only ':' is ever replaced, but the rest are handled for safety.
func sanitizeFileName(name string) string {
	return strings.Map(func(r rune) rune {
		switch r {
		case '<', '>', ':', '"', '/', '\\', '|', '?', '*':
			return '_'
		}
		if r < 32 {
			return '_'
		}
		return r
	}, name)
}

// extensionForMime maps the original blob's MIME type to a file extension.
func extensionForMime(mime string) string {
	switch strings.ToLower(mime) {
	case "", "video/mp4":
		return ".mp4"
	case "video/quicktime":
		return ".mov"
	case "video/webm":
		return ".webm"
	case "video/mpeg":
		return ".mpg"
	case "image/gif":
		return ".gif"
	}
	return ".bin"
}
