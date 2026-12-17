# bluesky-video-dl

Downloads a video given a Bluesky post URL.

`bluesky-video-dl` is a small command-line program, written in Go using only the standard library. It builds into a single self-contained executable with no dependencies: no ffmpeg, no runtime, no installer.

## Usage

```
bluesky-video-dl [flags] <post-url>
```

Copy the post's address from your browser's address bar (or use "Copy link to post" in the post's menu) and pass it to the program:

```
bluesky-video-dl https://bsky.app/profile/emollick.bsky.social/post/3n4ra53kqws2t
```

The video is saved in the current directory as `<handle>_<post-id>.mp4`, for example `emollick.bsky.social_3n4ra53kqws2t.mp4`. Progress messages go to stderr; the only thing printed to stdout is the path of the saved file, so the program is easy to use from scripts.

Flags may come before or after the URL:

| Flag | Meaning |
|------|---------|
| `-o <path>` | Output file name. If `<path>` is an existing directory, the default file name is used inside it. |
| `-q <quality>` | `best` (default), `worst`, or a resolution such as `720` or `360p`. See "Where the video comes from" below. |
| `-source <src>` | `auto` (default), `original` or `hls`. See below. |
| `-f` | Overwrite the output file if it already exists. Without `-f` the program refuses to overwrite. |
| `-v` | Print extra diagnostic detail (the DID, PDS, CID, available renditions, and so on). |
| `-version` | Print the version and exit. |

Besides `https://bsky.app/profile/<handle>/post/<id>` URLs, the program accepts the same URL with a DID in place of the handle, the URL without `https://`, and `at://` URIs (`at://<did-or-handle>/app.bsky.feed.post/<id>`). If a post has no video of its own but quotes a post that does, the quoted post's video is downloaded and the program says so.

## Where the video comes from

A Bluesky video exists in two forms, and the program can use either.

1. **The original upload.** When someone posts a video, the file they uploaded is stored as a "blob" in their account's repository on their Personal Data Server (PDS). The post record refers to it by its CID, which is a SHA-256 content hash. This is the best possible copy: typically the full resolution that was uploaded (1080x1920 for the test video above), already in MP4 form. The program finds the author's PDS through their DID document (from `plc.directory` for `did:plc` identities, or `/.well-known/did.json` for `did:web`, with the `bsky.social` entryway as a fallback), downloads the blob with `com.atproto.sync.getBlob`, checks its SHA-256 hash against the CID, and saves it byte for byte.

2. **Bluesky's streaming copy (HLS).** Bluesky's video service transcodes each upload into an HLS stream (HTTP Live Streaming) with a few renditions, currently 360p and 720p. Each rendition is a playlist of MPEG transport stream (`.ts`) segments about 6 seconds long. This is what the Bluesky app plays.

With `-source auto` (the default) the program downloads the original upload, and falls back to the HLS stream if that fails for any reason (for example a PDS that is offline, or a blob that is missing). It also uses the HLS stream when `-q` asks for something smaller than the original, such as `-q 360` or `-q worst`, because only the stream offers smaller renditions; a `-q` at or above the original's resolution still gets the original. `-source original` uses only the original upload, and `-source hls` uses only the stream (where `-q` picks the rendition: an exact match if there is one, otherwise the closest one below, otherwise the lowest).

If the original upload is not an MP4 (for example a `.mov` file), `-source auto` uses the HLS stream so that the result is an `.mp4`, while `-source original` saves the original with its proper extension.

## How the HLS stream becomes an MP4

The `.ts` segments can be concatenated into one valid transport stream, but `.ts` files are awkward: Windows' built-in apps and many editors and web services handle them badly. So the program remuxes the stream into a standard MP4 file. Remuxing copies the compressed H.264 video and AAC audio unchanged into a different container; nothing is decoded or re-encoded, so it is fast and loses no quality.

Rather than depending on ffmpeg (which would mean shipping or requiring a second, much larger program) or on a third-party Go media library, the program has its own small remuxer, about 1,600 lines of heavily commented Go:

- `ts.go` demultiplexes the transport stream: it reads the PAT and PMT tables to find the H.264 and AAC streams, reassembles PES packets, and decodes their 90 kHz presentation and decoding timestamps (handling the 33-bit timestamp wraparound).
- `h264.go` converts H.264 from the "Annex B" start-code format used in transport streams to the length-prefixed "AVCC" format used in MP4, moves the SPS and PPS parameter sets into the MP4 header's `avcC` box, and parses the SPS to learn the frame size.
- `aac.go` strips the ADTS header from each AAC frame and builds the MP4 `AudioSpecificConfig` from it.
- `remux.go` works out the timing: frame durations from decoding timestamps, composition offsets for B-frames (`ctts`), and edit lists (`elst`) that keep audio and video in sync even though their first timestamps differ. It also preserves gaps in the audio timeline. The test video, for example, has 80 ms of audio missing 24.7 s in; laying the audio frames end to end would leave the last few seconds 80 ms out of sync.
- `mp4.go` writes a standard, non-fragmented MP4 with the `moov` index before the media data ("fast start") and audio and video interleaved in one-second chunks, which is the layout that plays most widely and streams well.

If remuxing ever fails (for example if Bluesky someday switches to a codec this remuxer does not handle, such as H.265), the program keeps the raw transport stream as a `.ts` file instead, which VLC and most other players can still play, and says so.

The other files are `main.go` (command line and overall flow), `bsky.go` (post URLs, handles, the AppView API, finding the video in a post, and finding the PDS), `download.go` (HTTP helpers and the original-upload download with CID check) and `hls.go` (playlists, rendition choice and segment download).

## Building

Install Go 1.22 or later, then in the repository directory:

```
go build -trimpath -ldflags "-s -w" .
```

To build the Windows executable from any platform (Go cross-compiles with no extra tools):

```
GOOS=windows GOARCH=amd64 go build -trimpath -ldflags "-s -w -X main.version=v1.0.0" -o bluesky-video-dl.exe .
```

In a Windows Command Prompt, set the variables first with `set GOOS=windows` and `set GOARCH=amd64`. Use `GOARCH=arm64` for Windows on ARM. `-s -w` strips debugging symbols to make the file smaller, `-trimpath` removes local file paths from the binary, and `-X main.version=...` sets the version that `-version` prints.

Prebuilt Windows executables, when there are any, are attached to the repository's [releases](https://github.com/fpl9000/bluesky-video-dl/releases). Do not commit executables to the repository itself; `.gitignore` already excludes `*.exe`.

## Testing

`go test ./...` runs unit tests for the parts that need no network: URL parsing, CID decoding, playlist parsing and rendition choice, Annex B splitting, SPS and Exp-Golomb parsing, ADTS parsing, and finding the video in a post (including a quoted post).

The end-to-end paths were checked against the test post above (a 27.6-second portrait video with stereo audio):

- The original download is byte-identical to the blob, and its hash matches the CID.
- The HLS-to-MP4 remux of both the 360p and 720p renditions decodes with no errors in ffmpeg, has the same frame counts and timestamps (including the audio gap) as ffmpeg's own `-c copy` remux of the same stream, and produces identical decoded video frames and audio samples.

## Notes and limitations

- Only public posts can be downloaded. The program uses Bluesky's public API and needs no account or login. Posts from accounts that hide their content from logged-out viewers are not available through that API, and the program reports them as not found.
- The program holds the HLS stream's samples in memory while remuxing. Bluesky videos are at most a few minutes long, so this is a few tens of megabytes at most.
- Temporary files (named `.bluesky-video-dl-*`) are created next to the output file and removed when the program finishes or is interrupted with Ctrl+C.

## License

GNU General Public License v3.0; see [LICENSE](LICENSE).
