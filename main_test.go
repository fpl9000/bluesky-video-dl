package main

// Unit tests for the parts that can be checked without the network. The
// end-to-end path (download and remux of a real post) is exercised by
// running the tool; see the README's "Testing" section.

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"testing"
)

func TestParsePostURL(t *testing.T) {
	good := map[string]postRef{
		"https://bsky.app/profile/emollick.bsky.social/post/3n4ra53kqws2t":      {"emollick.bsky.social", "3n4ra53kqws2t"},
		"bsky.app/profile/emollick.bsky.social/post/3n4ra53kqws2t":              {"emollick.bsky.social", "3n4ra53kqws2t"},
		"https://bsky.app/profile/did:plc:abc123/post/3n4ra53kqws2t?ref=x#frag": {"did:plc:abc123", "3n4ra53kqws2t"},
		"https://bsky.app/profile/did%3Aplc%3Aabc123/post/3n4ra53kqws2t":        {"did:plc:abc123", "3n4ra53kqws2t"},
		"at://did:plc:abc123/app.bsky.feed.post/3n4ra53kqws2t":                  {"did:plc:abc123", "3n4ra53kqws2t"},
		"  https://bsky.app/profile/a.example.com/post/3abc/  ":                 {"a.example.com", "3abc"},
	}
	for in, want := range good {
		got, err := parsePostURL(in)
		if err != nil || got != want {
			t.Errorf("parsePostURL(%q) = %+v, %v; want %+v", in, got, err, want)
		}
	}
	for _, in := range []string{
		"https://bsky.app/profile/emollick.bsky.social",
		"https://example.com/",
		"at://did:plc:abc/app.bsky.feed.like/3abc",
		"https://bsky.app/profile/x/post/bad%20key",
	} {
		if _, err := parsePostURL(in); err == nil {
			t.Errorf("parsePostURL(%q) succeeded; want an error", in)
		}
	}
}

func TestSHA256FromCID(t *testing.T) {
	// The CID and SHA-256 of the test video's original upload.
	got, err := sha256FromCID("bafkreifjwk2bnxgwpkimoksiyoxplcjjbnvtuxd6wq7fn6dny6j4zjb3ii")
	if err != nil {
		t.Fatal(err)
	}
	want, _ := hex.DecodeString("a9b2b416dcd67a90c72a48c3aef589290b6b3a5c7eb43e56f86dc793cca43b42")
	if !bytes.Equal(got, want) {
		t.Fatalf("digest %x, want %x", got, want)
	}
	if _, err := sha256FromCID("Qmnotabase32cid"); err == nil {
		t.Error("expected an error for a CIDv0 string")
	}
}

func TestQualityAndVariants(t *testing.T) {
	vs := []variant{
		{width: 720, height: 1280, bandwidth: 3_300_000},
		{width: 360, height: 640, bandwidth: 980_000},
		{width: 1080, height: 1920, bandwidth: 6_000_000},
	}
	cases := map[string]int{"best": 1080, "worst": 360, "720": 720, "720p": 720, "480": 360, "240": 360, "2160": 1080}
	for in, wantP := range cases {
		q, err := parseQuality(in)
		if err != nil {
			t.Fatalf("parseQuality(%q): %v", in, err)
		}
		if got := chooseVariant(vs, q).pValue(); got != wantP {
			t.Errorf("quality %q chose %dp, want %dp", in, got, wantP)
		}
	}
	if _, err := parseQuality("high"); err == nil {
		t.Error("parseQuality(high) succeeded; want an error")
	}
}

func TestParseMaster(t *testing.T) {
	base, _ := url.Parse("https://video.bsky.app/watch/did/cid/playlist.m3u8")
	text := "#EXTM3U\n#EXT-X-VERSION:3\n" +
		`#EXT-X-STREAM-INF:PROGRAM-ID=0,BANDWIDTH=984368,CODECS="avc1.4d401e,mp4a.40.2",RESOLUTION=360x640` + "\n" +
		"360p/video.m3u8?session_id=abc\n"
	m, err := parseMaster(base, text)
	if err != nil || len(m.variants) != 1 {
		t.Fatalf("parseMaster: %v, %d variants", err, len(m.variants))
	}
	v := m.variants[0]
	if v.uri.String() != "https://video.bsky.app/watch/did/cid/360p/video.m3u8?session_id=abc" ||
		v.width != 360 || v.height != 640 || v.bandwidth != 984368 || v.codecs != "avc1.4d401e,mp4a.40.2" {
		t.Errorf("unexpected variant %+v (uri %s)", v, v.uri)
	}
}

func TestSplitAnnexB(t *testing.T) {
	in := []byte{0, 0, 0, 1, 9, 0xF0, 0, 0, 1, 0x67, 1, 2, 0, 0, 0, 1, 0x68, 3, 0, 0, 1, 0x65, 4, 5}
	got := splitAnnexB(in)
	want := [][]byte{{9, 0xF0}, {0x67, 1, 2}, {0x68, 3}, {0x65, 4, 5}}
	if len(got) != len(want) {
		t.Fatalf("got %d NAL units, want %d: %x", len(got), len(want), got)
	}
	for i := range want {
		if !bytes.Equal(got[i], want[i]) {
			t.Errorf("NAL %d = %x, want %x", i, got[i], want[i])
		}
	}
}

func TestParseSPS(t *testing.T) {
	// A real Main-profile SPS for 720x1280 (from the test video's 720p stream).
	sps, _ := hex.DecodeString("674d401f96528168143602d404040500000303e80000ea60e000000895440000b71b0bbca23e38532c")
	info, err := parseSPS(sps)
	if err != nil {
		t.Fatal(err)
	}
	if info.width != 720 || info.height != 1280 || info.profileIDC != 77 {
		t.Errorf("got %dx%d profile %d, want 720x1280 profile 77", info.width, info.height, info.profileIDC)
	}
}

func TestExpGolomb(t *testing.T) {
	// Bits: 1 | 010 | 011 | 00100 | 00101 -> ue 0, 1, 2, 3, 4
	r := &bitReader{data: []byte{0b10100110, 0b01000010, 0b10000000}}
	for want := uint(0); want <= 4; want++ {
		if got := r.ue(); got != want {
			t.Errorf("ue = %d, want %d", got, want)
		}
	}
	// se mapping: codeNum 1 -> 1, 2 -> -1.
	r = &bitReader{data: []byte{0b01001100}}
	if a, b := r.se(), r.se(); a != 1 || b != -1 {
		t.Errorf("se = %d, %d; want 1, -1", a, b)
	}
}

func TestParseADTSAndASC(t *testing.T) {
	// Two ADTS frames: AAC LC (profile 1), 48 kHz (index 3), stereo, no CRC.
	frame := func(payload ...byte) []byte {
		n := 7 + len(payload)
		h := []byte{0xFF, 0xF1, 0x4C, 0x80 | byte(n>>11), byte(n >> 3), byte(n<<5) | 0x1F, 0xFC}
		return append(h, payload...)
	}
	buf := append(frame(1, 2, 3), frame(4, 5)...)
	cfg, frames, err := parseADTS(buf)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.sampleRate != 48000 || cfg.channels != 2 || cfg.objectType != 2 || len(frames) != 2 {
		t.Fatalf("got %+v with %d frames", cfg, len(frames))
	}
	if asc := cfg.audioSpecificConfig(); !bytes.Equal(asc, []byte{0x11, 0x90}) {
		t.Errorf("AudioSpecificConfig = %x, want 1190", asc)
	}
}

func TestFindVideoInQuote(t *testing.T) {
	// A post with no media of its own that quotes a post with a video.
	embed := `{"$type":"app.bsky.embed.record#view","record":{"$type":"app.bsky.embed.record#viewRecord",
		"author":{"did":"did:plc:quoted","handle":"q.example"},
		"value":{"embed":{"video":{"mimeType":"video/mp4"}}},
		"embeds":[{"$type":"app.bsky.embed.video#view","cid":"bafkcid","playlist":"https://video.bsky.app/p.m3u8"}]}}`
	p := &postView{Author: actor{DID: "did:plc:me", Handle: "me.example"}, Embed: json.RawMessage(embed)}
	v, err := findVideo(p)
	if err != nil {
		t.Fatal(err)
	}
	if !v.Quoted || v.OwnerDID != "did:plc:quoted" || v.CID != "bafkcid" || v.MimeType != "video/mp4" {
		t.Errorf("unexpected result %+v", v)
	}

	// An image post has no video.
	p.Embed = json.RawMessage(`{"$type":"app.bsky.embed.images#view","images":[]}`)
	if _, err := findVideo(p); err == nil {
		t.Error("expected an error for an image-only post")
	}
}

func TestSanitizeFileName(t *testing.T) {
	if got := sanitizeFileName("did:plc:abc_3k.mp4"); got != "did_plc_abc_3k.mp4" {
		t.Errorf("got %q", got)
	}
}
