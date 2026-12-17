package main

// This file writes a standard (non-fragmented) MP4 file, ISO/IEC 14496-12
// "ISO base media file format" with the 14496-14/15 additions for AAC and
// H.264.
//
// An MP4 file is a tree of "boxes" (also called atoms). Each box is a 32-bit
// size, a 4-character type, and a payload that may itself contain boxes.
// The layout written here is:
//
//	ftyp                      file type and compatible brands
//	moov                      all metadata ("movie")
//	  mvhd                    movie header: timescale, duration
//	  trak (one per track)
//	    tkhd                  track header: id, duration, display size
//	    edts/elst             edit list: when the track starts playing
//	    mdia
//	      mdhd                media header: the track's own timescale
//	      hdlr                handler: video or sound
//	      minf
//	        vmhd / smhd       video / sound media header
//	        dinf/dref         "data is in this same file"
//	        stbl              sample table: where each sample is and when
//	          stsd            sample description: codec and its config
//	          stts            decoding time-to-sample (durations)
//	          ctts            composition offsets (B-frame reordering)
//	          stss            sync samples (keyframes)
//	          stsc            samples per chunk
//	          stsz            sample sizes
//	          stco            chunk offsets in the file
//	mdat                      the media data itself
//
// The moov box is placed before mdat ("fast start") so that a player or a
// browser can start playing before reading the whole file. Audio and video
// samples are interleaved in mdat in chunks of about one second, so playback
// reads the file roughly sequentially.

import (
	"encoding/binary"
	"errors"
	"io"
	"math"
	"sort"
)

const movieTimescale = 1000 // mvhd/tkhd/elst time units per second

// mp4Sample is one coded frame (video) or one AAC frame (audio).
type mp4Sample struct {
	data     []byte
	duration uint32  // in the track's timescale
	ctsOff   int32   // composition time minus decoding time (video only)
	sync     bool    // a keyframe, decodable on its own
	timeSec  float64 // decoding time in seconds from the movie start, for interleaving
}

// mp4Track is everything needed to write one trak box.
type mp4Track struct {
	id            uint32
	video         bool
	timescale     uint32
	samples       []mp4Sample
	sampleEntry   []byte // the codec-specific stsd entry ("avc1" or "mp4a" box)
	width, height int    // video display size

	// Edit list: the track starts playing emptyDelay (movie timescale) after
	// the movie starts, showing its media from mediaTime (track timescale)
	// for presentDur (movie timescale).
	emptyDelay uint64
	mediaTime  int64
	presentDur uint64

	chunks []mp4Chunk // filled in by writeMP4
}

// mp4Chunk is a run of consecutive samples of one track stored together.
type mp4Chunk struct {
	track    *mp4Track
	first, n int     // sample index range
	startSec float64 // decoding time of the first sample
	offset   uint64  // file offset, once laid out
}

// mediaDuration is the sum of all sample durations, in the track timescale.
func (t *mp4Track) mediaDuration() uint64 {
	var d uint64
	for _, s := range t.samples {
		d += uint64(s.duration)
	}
	return d
}

// trackDuration is the track's length as the edit list presents it.
func (t *mp4Track) trackDuration() uint64 { return t.emptyDelay + t.presentDur }

// ---------------------------------------------------------------------------
// Box building helpers

// bw is a byte-slice builder for big-endian fields.
type bw struct{ b []byte }

func (w *bw) u8(v uint8)   { w.b = append(w.b, v) }
func (w *bw) u16(v uint16) { w.b = binary.BigEndian.AppendUint16(w.b, v) }
func (w *bw) u32(v uint32) { w.b = binary.BigEndian.AppendUint32(w.b, v) }
func (w *bw) u64(v uint64) { w.b = binary.BigEndian.AppendUint64(w.b, v) }
func (w *bw) raw(p ...[]byte) {
	for _, x := range p {
		w.b = append(w.b, x...)
	}
}
func (w *bw) zeros(n int) { w.b = append(w.b, make([]byte, n)...) }

// box wraps payload parts in a box header (32-bit size + type).
func box(typ string, parts ...[]byte) []byte {
	size := 8
	for _, p := range parts {
		size += len(p)
	}
	w := &bw{b: make([]byte, 0, size)}
	w.u32(uint32(size))
	w.raw([]byte(typ))
	w.raw(parts...)
	return w.b
}

// fullBox is a box whose payload starts with a version byte and 24-bit flags.
func fullBox(typ string, version uint8, flags uint32, parts ...[]byte) []byte {
	hdr := []byte{version, byte(flags >> 16), byte(flags >> 8), byte(flags)}
	return box(typ, append([][]byte{hdr}, parts...)...)
}

// unityMatrix is the identity transformation matrix used in mvhd and tkhd
// (fixed-point 16.16 values, except the last column which is 2.30).
func unityMatrix(w *bw) {
	for _, v := range []uint32{0x00010000, 0, 0, 0, 0x00010000, 0, 0, 0, 0x40000000} {
		w.u32(v)
	}
}

// ---------------------------------------------------------------------------
// Sample entries (stsd contents)

// avc1Entry builds the "avc1" visual sample entry with its avcC box.
func avc1Entry(width, height int, avcC []byte) []byte {
	w := &bw{}
	w.zeros(6)               // reserved
	w.u16(1)                 // data_reference_index (first dref entry)
	w.u16(0)                 // pre_defined
	w.u16(0)                 // reserved
	w.zeros(12)              // pre_defined
	w.u16(uint16(width))     // width
	w.u16(uint16(height))    // height
	w.u32(0x00480000)        // horizontal resolution: 72 dpi
	w.u32(0x00480000)        // vertical resolution: 72 dpi
	w.u32(0)                 // reserved
	w.u16(1)                 // frame_count: one frame per sample
	w.zeros(32)              // compressorname (empty Pascal string)
	w.u16(0x0018)            // depth: 24-bit colour
	w.u16(0xFFFF)            // pre_defined = -1
	w.raw(box("avcC", avcC)) // decoder configuration
	return box("avc1", w.b)
}

// mp4aEntry builds the "mp4a" audio sample entry with its esds box.
func mp4aEntry(cfg aacConfig, avgBitrate, maxBitrate, maxFrame uint32) []byte {
	w := &bw{}
	w.zeros(6)                  // reserved
	w.u16(1)                    // data_reference_index
	w.zeros(8)                  // reserved
	w.u16(uint16(cfg.channels)) // channelcount
	w.u16(16)                   // samplesize
	w.u16(0)                    // pre_defined
	w.u16(0)                    // reserved
	rate := uint32(0)           // samplerate as 16.16 fixed point
	if cfg.sampleRate < 65536 { // (rates that don't fit are given only in the ASC)
		rate = uint32(cfg.sampleRate) << 16
	}
	w.u32(rate)
	w.raw(esdsBox(cfg, avgBitrate, maxBitrate, maxFrame))
	return box("mp4a", w.b)
}

// esdsBox builds the elementary stream descriptor (ISO/IEC 14496-1 section
// 7.2.6.5), which wraps the AudioSpecificConfig. Descriptors are tag-length-
// value records; every length here is under 128, so a 1-byte length works.
func esdsBox(cfg aacConfig, avgBitrate, maxBitrate, maxFrame uint32) []byte {
	desc := func(tag byte, body []byte) []byte {
		return append([]byte{tag, byte(len(body))}, body...)
	}
	asc := cfg.audioSpecificConfig()

	dc := &bw{}
	dc.u8(0x40)                 // objectTypeIndication: MPEG-4 Audio
	dc.u8(0x05<<2 | 1)          // streamType 5 (audio), upStream 0, reserved 1
	dc.u8(byte(maxFrame >> 16)) // bufferSizeDB (24 bits)
	dc.u16(uint16(maxFrame))
	dc.u32(maxBitrate)
	dc.u32(avgBitrate)
	dc.raw(desc(0x05, asc)) // DecoderSpecificInfo

	es := &bw{}
	es.u16(0)                        // ES_ID
	es.u8(0)                         // flags: no stream dependence, URL or OCR stream
	es.raw(desc(0x04, dc.b))         // DecoderConfigDescriptor
	es.raw(desc(0x06, []byte{0x02})) // SLConfigDescriptor: predefined = 2 (MP4)

	return fullBox("esds", 0, 0, desc(0x03, es.b)) // ES_Descriptor
}

// ---------------------------------------------------------------------------
// Sample table boxes

// sttsBox run-length encodes sample durations.
func sttsBox(t *mp4Track) []byte {
	w := &bw{}
	var entries [][2]uint32 // (count, duration)
	for _, s := range t.samples {
		if n := len(entries); n > 0 && entries[n-1][1] == s.duration {
			entries[n-1][0]++
		} else {
			entries = append(entries, [2]uint32{1, s.duration})
		}
	}
	w.u32(uint32(len(entries)))
	for _, e := range entries {
		w.u32(e[0])
		w.u32(e[1])
	}
	return fullBox("stts", 0, 0, w.b)
}

// cttsBox run-length encodes composition offsets. It returns nil when every
// offset is zero (no B-frames), in which case the box is omitted. Version 1
// (signed offsets) is used only if some offset is negative.
func cttsBox(t *mp4Track) []byte {
	any, negative := false, false
	for _, s := range t.samples {
		any = any || s.ctsOff != 0
		negative = negative || s.ctsOff < 0
	}
	if !any {
		return nil
	}
	var entries [][2]uint32 // (count, offset)
	for _, s := range t.samples {
		off := uint32(s.ctsOff) // two's complement for version 1
		if n := len(entries); n > 0 && entries[n-1][1] == off {
			entries[n-1][0]++
		} else {
			entries = append(entries, [2]uint32{1, off})
		}
	}
	w := &bw{}
	w.u32(uint32(len(entries)))
	for _, e := range entries {
		w.u32(e[0])
		w.u32(e[1])
	}
	version := uint8(0)
	if negative {
		version = 1
	}
	return fullBox("ctts", version, 0, w.b)
}

// stssBox lists keyframes (1-based sample numbers). For audio, where every
// sample is a sync sample, the box is omitted, which means exactly that.
func stssBox(t *mp4Track) []byte {
	if !t.video {
		return nil
	}
	w := &bw{}
	var keys []uint32
	for i, s := range t.samples {
		if s.sync {
			keys = append(keys, uint32(i+1))
		}
	}
	w.u32(uint32(len(keys)))
	for _, k := range keys {
		w.u32(k)
	}
	return fullBox("stss", 0, 0, w.b)
}

// stscBox maps chunks to sample counts, merging runs of equal-sized chunks.
func stscBox(t *mp4Track) []byte {
	w := &bw{}
	var entries [][2]uint32 // (first chunk, samples per chunk)
	for i, c := range t.chunks {
		if n := len(entries); n == 0 || entries[n-1][1] != uint32(c.n) {
			entries = append(entries, [2]uint32{uint32(i + 1), uint32(c.n)})
		}
	}
	w.u32(uint32(len(entries)))
	for _, e := range entries {
		w.u32(e[0])
		w.u32(e[1])
		w.u32(1) // sample_description_index
	}
	return fullBox("stsc", 0, 0, w.b)
}

// stszBox lists every sample's size.
func stszBox(t *mp4Track) []byte {
	w := &bw{}
	w.u32(0) // sample_size 0: sizes are listed individually
	w.u32(uint32(len(t.samples)))
	for _, s := range t.samples {
		w.u32(uint32(len(s.data)))
	}
	return fullBox("stsz", 0, 0, w.b)
}

// chunkOffsetBox lists chunk positions: "stco" (32-bit) when everything fits
// below 4 GiB, else "co64".
func chunkOffsetBox(t *mp4Track, use64 bool) []byte {
	w := &bw{}
	w.u32(uint32(len(t.chunks)))
	for _, c := range t.chunks {
		if use64 {
			w.u64(c.offset)
		} else {
			w.u32(uint32(c.offset))
		}
	}
	if use64 {
		return fullBox("co64", 0, 0, w.b)
	}
	return fullBox("stco", 0, 0, w.b)
}

// ---------------------------------------------------------------------------
// Track and movie boxes

func trakBox(t *mp4Track, use64 bool) []byte {
	// tkhd: flags 3 = track enabled and used in the presentation.
	th := &bw{}
	th.u32(0)                         // creation_time
	th.u32(0)                         // modification_time
	th.u32(t.id)                      // track_ID
	th.u32(0)                         // reserved
	th.u32(uint32(t.trackDuration())) // duration (movie timescale)
	th.zeros(8)                       // reserved
	th.u16(0)                         // layer
	th.u16(0)                         // alternate_group
	if t.video {
		th.u16(0) // volume
	} else {
		th.u16(0x0100) // volume 1.0
	}
	th.u16(0) // reserved
	unityMatrix(th)
	th.u32(uint32(t.width) << 16)  // width, 16.16 fixed point
	th.u32(uint32(t.height) << 16) // height
	tkhd := fullBox("tkhd", 0, 3, th.b)

	// Edit list (version 0: 32-bit durations and media times).
	el := &bw{}
	var n uint32
	entries := &bw{}
	if t.emptyDelay > 0 {
		entries.u32(uint32(t.emptyDelay)) // segment_duration
		entries.u32(0xFFFFFFFF)           // media_time -1: an empty edit
		entries.u32(0x00010000)           // media_rate 1.0
		n++
	}
	entries.u32(uint32(t.presentDur))
	entries.u32(uint32(t.mediaTime))
	entries.u32(0x00010000)
	n++
	el.u32(n)
	el.raw(entries.b)
	edts := box("edts", fullBox("elst", 0, 0, el.b))

	mh := &bw{}
	mh.u32(0)                         // creation_time
	mh.u32(0)                         // modification_time
	mh.u32(t.timescale)               // timescale
	mh.u32(uint32(t.mediaDuration())) // duration
	mh.u16(0x55C4)                    // language "und", packed 3x5 bits
	mh.u16(0)                         // pre_defined
	mdhd := fullBox("mdhd", 0, 0, mh.b)

	handler, name, mediaHeader := "soun", "SoundHandler", fullBox("smhd", 0, 0, make([]byte, 4))
	if t.video {
		// vmhd flags must be 1; graphicsmode copy (0) and opcolor (0,0,0).
		handler, name, mediaHeader = "vide", "VideoHandler", fullBox("vmhd", 0, 1, make([]byte, 8))
	}
	hd := &bw{}
	hd.u32(0) // pre_defined
	hd.raw([]byte(handler))
	hd.zeros(12) // reserved
	hd.raw([]byte(name), []byte{0})
	hdlr := fullBox("hdlr", 0, 0, hd.b)

	// dref with one "url " entry whose flag 1 means "media is in this file".
	dr := &bw{}
	dr.u32(1)
	dr.raw(fullBox("url ", 0, 1))
	dinf := box("dinf", fullBox("dref", 0, 0, dr.b))

	sd := &bw{}
	sd.u32(1) // entry_count
	sd.raw(t.sampleEntry)
	stbl := box("stbl",
		fullBox("stsd", 0, 0, sd.b),
		sttsBox(t),
		cttsBox(t),
		stssBox(t),
		stscBox(t),
		stszBox(t),
		chunkOffsetBox(t, use64),
	)
	minf := box("minf", mediaHeader, dinf, stbl)
	mdia := box("mdia", mdhd, hdlr, minf)
	return box("trak", tkhd, edts, mdia)
}

func moovBox(tracks []*mp4Track, use64 bool) []byte {
	var dur uint64
	for _, t := range tracks {
		dur = max(dur, t.trackDuration())
	}
	mv := &bw{}
	mv.u32(0)              // creation_time
	mv.u32(0)              // modification_time
	mv.u32(movieTimescale) // timescale
	mv.u32(uint32(dur))    // duration
	mv.u32(0x00010000)     // rate 1.0
	mv.u16(0x0100)         // volume 1.0
	mv.zeros(10)           // reserved
	unityMatrix(mv)
	mv.zeros(24)                    // pre_defined
	mv.u32(uint32(len(tracks) + 1)) // next_track_ID
	parts := [][]byte{fullBox("mvhd", 0, 0, mv.b)}
	for _, t := range tracks {
		parts = append(parts, trakBox(t, use64))
	}
	return box("moov", parts...)
}

// writeMP4 lays out and writes the whole file to w.
func writeMP4(w io.Writer, tracks []*mp4Track) error {
	ftyp := box("ftyp",
		[]byte("isom"),             // major brand
		[]byte{0, 0, 0x02, 0x00},   // minor version 512
		[]byte("isomiso2avc1mp41"), // compatible brands
	)

	// Split each track into chunks of about one second, then order all
	// chunks by time so that audio and video are interleaved.
	const chunkSeconds = 1.0
	var all []*mp4Chunk
	for _, t := range tracks {
		t.chunks = nil
		for i, s := range t.samples {
			n := len(t.chunks)
			if n == 0 || s.timeSec-t.chunks[n-1].startSec >= chunkSeconds {
				t.chunks = append(t.chunks, mp4Chunk{track: t, first: i, startSec: s.timeSec})
			}
			t.chunks[len(t.chunks)-1].n++
		}
	}
	for _, t := range tracks {
		for i := range t.chunks {
			all = append(all, &t.chunks[i])
		}
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].startSec < all[j].startSec })

	// Total media size decides between 32- and 64-bit offsets. The moov box
	// size does not depend on the offset values, only on their width, so
	// it can be measured first and the real offsets filled in after.
	var mdatSize uint64
	for _, c := range all {
		for _, s := range c.track.samples[c.first : c.first+c.n] {
			mdatSize += uint64(len(s.data))
		}
	}
	use64 := mdatSize > math.MaxUint32-(64<<20)
	moovLen := uint64(len(moovBox(tracks, use64)))

	mdatHeaderLen := uint64(8)
	if mdatSize+8 > math.MaxUint32 {
		mdatHeaderLen = 16 // "largesize" form of the box header
	}
	off := uint64(len(ftyp)) + moovLen + mdatHeaderLen
	for _, c := range all {
		c.offset = off
		for _, s := range c.track.samples[c.first : c.first+c.n] {
			off += uint64(len(s.data))
		}
	}
	moov := moovBox(tracks, use64)
	if uint64(len(moov)) != moovLen {
		return errors.New("internal error: moov size changed during layout")
	}

	// Write ftyp, moov, then the mdat header and every chunk in order.
	hdr := &bw{}
	if mdatHeaderLen == 8 {
		hdr.u32(uint32(mdatSize + 8))
		hdr.raw([]byte("mdat"))
	} else {
		hdr.u32(1) // size 1 means a 64-bit size follows the type
		hdr.raw([]byte("mdat"))
		hdr.u64(mdatSize + 16)
	}
	for _, part := range [][]byte{ftyp, moov, hdr.b} {
		if _, err := w.Write(part); err != nil {
			return err
		}
	}
	for _, c := range all {
		for _, s := range c.track.samples[c.first : c.first+c.n] {
			if _, err := w.Write(s.data); err != nil {
				return err
			}
		}
	}
	return nil
}
