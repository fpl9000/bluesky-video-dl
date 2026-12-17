package main

// This file connects the pieces: it demultiplexes the downloaded transport
// stream, turns PES packets into MP4 samples, works out the timing (decoding
// durations, B-frame composition offsets and audio/video start alignment),
// and writes the MP4.

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
)

const tsClock = 90000 // MPEG-TS timestamps tick at 90 kHz

// videoBuilder accumulates H.264 access units.
type videoBuilder struct {
	spsNAL  []byte
	sps     *spsInfo
	ppsNALs [][]byte // every distinct PPS seen (usually exactly one)
	samples []mp4Sample
	dts     []int64 // per sample, 90 kHz
	pts     []int64 // per sample, 90 kHz
	dropped int     // frames dropped before the first keyframe
}

// add processes one PES packet holding one access unit (one coded picture).
// Encoders that produce HLS put exactly one access unit in each video PES
// packet, which is what the HLS specification expects.
func (v *videoBuilder) add(p *pesPacket) error {
	nals := splitAnnexB(p.data)
	keep := nals[:0:0]
	key := false
	for _, n := range nals {
		switch n[0] & 0x1f {
		case nalSPS:
			if v.spsNAL == nil {
				sps, err := parseSPS(n)
				if err != nil {
					return fmt.Errorf("H.264 SPS: %w", err)
				}
				v.spsNAL, v.sps = bytes.Clone(n), sps
			} else if !bytes.Equal(n, v.spsNAL) {
				return errors.New("the video's format (SPS) changes mid-stream, which MP4 remuxing here does not support")
			}
			continue // parameter sets go in the avcC box, not the samples
		case nalPPS:
			seen := false
			for _, q := range v.ppsNALs {
				seen = seen || bytes.Equal(q, n)
			}
			if !seen {
				v.ppsNALs = append(v.ppsNALs, bytes.Clone(n))
			}
			continue
		case nalAUD:
			continue // access unit delimiters are not used in MP4
		case nalIDR:
			key = true
		}
		keep = append(keep, n)
	}
	if len(keep) == 0 {
		return nil
	}
	// A decoder can only start at a keyframe, with the SPS/PPS known.
	if len(v.samples) == 0 && (!key || v.sps == nil || len(v.ppsNALs) == 0) {
		v.dropped++
		return nil
	}

	pts, dts := p.pts, p.dts
	if !p.hasPTS {
		// No timestamp: assume it follows the previous frame by one frame
		// duration. Never seen in Bluesky streams, but cheap to handle.
		last := len(v.dts) - 1
		step := int64(3000) // 1/30 s
		if last >= 1 {
			step = v.dts[last] - v.dts[last-1]
		}
		dts = v.dts[last] + step
		pts = dts + (v.pts[last] - v.dts[last])
	}
	v.samples = append(v.samples, mp4Sample{data: toAVCC(keep), sync: key})
	v.dts = append(v.dts, dts)
	v.pts = append(v.pts, pts)
	return nil
}

// audioBuilder accumulates AAC frames.
type audioBuilder struct {
	cfg       aacConfig
	haveCfg   bool
	firstPTS  int64    // 90 kHz timestamp of the first frame
	frames    [][]byte // raw AAC frames
	durations []uint32 // per frame, in samples (normally 1024)
	total     int64    // sum of durations: the audio timeline so far
	gaps      int      // timestamp gaps found and preserved
}

// add processes one PES packet holding one or more ADTS frames.
//
// Each AAC frame holds 1024 samples, so normally a frame's timestamp is just
// the previous one plus 1024 samples, and only the first timestamp matters.
// But encoders sometimes leave a gap in the audio (Bluesky's streams do: one
// test video has 80 ms of audio missing 24.7 s in). If the frames were simply
// laid end to end, everything after such a gap would play early and drift out
// of sync with the video. So each PES packet's timestamp is compared with
// where the audio timeline has got to, and a gap is preserved by lengthening
// the previous frame's duration, exactly as ffmpeg does when it remuxes the
// same stream. Small differences (under a quarter of a frame) are timestamp
// rounding and are ignored.
func (a *audioBuilder) add(p *pesPacket) error {
	cfg, frames, err := parseADTS(p.data)
	if err != nil {
		return err
	}
	if len(frames) == 0 {
		return nil
	}
	if !a.haveCfg {
		if !p.hasPTS {
			return nil // wait for a frame with a timestamp to anchor timing
		}
		a.cfg, a.haveCfg, a.firstPTS = cfg, true, p.pts
	} else if cfg != a.cfg {
		return errors.New("the audio format changes mid-stream")
	}

	if p.hasPTS && len(a.durations) > 0 {
		// Where this packet should start, and where it says it starts,
		// both in samples from the first frame.
		actual := (p.pts - a.firstPTS) * int64(a.cfg.sampleRate) / tsClock
		if gap := actual - a.total; gap >= 256 {
			a.durations[len(a.durations)-1] += uint32(gap)
			a.total += gap
			a.gaps++
			logv("audio gap of %d ms preserved at %.2f s", gap*1000/int64(a.cfg.sampleRate), float64(actual)/float64(a.cfg.sampleRate))
		}
		// An overlap (negative gap) is left alone: shortening frames would
		// cut audio, and overlaps of any size have not been seen in practice.
	}
	for _, f := range frames {
		a.frames = append(a.frames, f)
		a.durations = append(a.durations, 1024)
		a.total += 1024
	}
	return nil
}

// remuxTSToMP4 converts the transport stream in videoTS (and optionally a
// separate audio-only stream in audioTS) to an MP4 file at outPath.
func remuxTSToMP4(videoTS, audioTS, outPath string) error {
	v := &videoBuilder{}
	a := &audioBuilder{}

	// Pass 1: the main stream. Its audio is used unless a separate audio
	// stream was downloaded.
	takeAudio := audioTS == ""
	unsupported, err := demuxFile(videoTS, func(p *pesPacket) error {
		switch p.streamType {
		case streamTypeH264:
			return v.add(p)
		case streamTypeAAC:
			if takeAudio {
				return a.add(p)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if audioTS != "" {
		if _, err := demuxFile(audioTS, func(p *pesPacket) error {
			if p.streamType == streamTypeAAC {
				return a.add(p)
			}
			return nil
		}); err != nil {
			return fmt.Errorf("audio stream: %w", err)
		}
	}
	if len(v.samples) == 0 {
		if unsupported[streamTypeHEVC] {
			return errors.New("the video is H.265/HEVC, which this tool cannot remux")
		}
		if len(unsupported) > 0 {
			return fmt.Errorf("%w (stream types present: %v)", errNoVideo, sortedKeys(unsupported))
		}
		return errNoVideo
	}
	if v.dropped > 0 {
		logv("dropped %d video frames before the first keyframe", v.dropped)
	}

	tracks, err := buildTracks(v, a)
	if err != nil {
		return err
	}

	// Write to a temporary file and rename it into place only when complete.
	tmp, err := os.CreateTemp(filepath.Dir(outPath), ".bluesky-video-dl-*.mp4")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	_ = tmp.Chmod(0o644) // ordinary permissions, as for any saved file
	if err := writeMP4(tmp, tracks); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, outPath); err != nil {
		os.Remove(tmpName)
		return err
	}

	vt := tracks[0]
	msg := fmt.Sprintf("Saved %dx%d H.264 video, %.1f s", vt.width, vt.height, float64(vt.trackDuration())/movieTimescale)
	if len(tracks) > 1 {
		msg += fmt.Sprintf(", with %d Hz AAC audio", a.cfg.sampleRate)
	} else {
		msg += ", no audio track"
	}
	logf("%s.", msg)
	return nil
}

// demuxFile runs the TS demuxer over a file and reports the unsupported
// stream types it saw.
func demuxFile(path string, onPES func(*pesPacket) error) (map[byte]bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	d := newTSDemuxer(onPES)
	if err := d.demux(f); err != nil {
		return nil, err
	}
	return d.unsupported, nil
}

// buildTracks turns the collected samples into MP4 tracks with timing.
//
// Timing model. Every video frame has a decoding timestamp (DTS) and a
// presentation timestamp (PTS); they differ when B-frames make the decoding
// order differ from the display order. In MP4:
//   - each sample's duration is the gap to the next sample's DTS ("stts");
//   - its composition offset is PTS - DTS ("ctts");
//   - the edit list ("elst") says which media time is shown first, so that
//     playback starts at the first frame to be displayed, not the first to
//     be decoded.
//
// Audio and video rarely start at exactly the same timestamp. The earlier of
// the two defines time zero, and the later track gets an "empty edit" (a
// delay) of the difference, which keeps them in sync exactly as in the
// original stream.
func buildTracks(v *videoBuilder, a *audioBuilder) ([]*mp4Track, error) {
	n := len(v.samples)
	for i := 1; i < n; i++ {
		if v.dts[i] <= v.dts[i-1] {
			return nil, fmt.Errorf("video timestamps go backwards at frame %d", i)
		}
	}

	// Video durations from DTS differences; the last frame repeats the
	// previous frame's duration (or 1/30 s for a one-frame video).
	minPTS, endPTS := int64(math.MaxInt64), int64(math.MinInt64)
	for i := 0; i < n; i++ {
		var dur int64 = 3000
		if i+1 < n {
			dur = v.dts[i+1] - v.dts[i]
		} else if i > 0 {
			dur = v.dts[i] - v.dts[i-1]
		}
		s := &v.samples[i]
		s.duration = uint32(dur)
		s.ctsOff = int32(v.pts[i] - v.dts[i])
		minPTS = min(minPTS, v.pts[i])
		endPTS = max(endPTS, v.pts[i]+dur)
	}

	// Time zero of the movie, in 90 kHz units.
	t0 := minPTS
	hasAudio := a.haveCfg && len(a.frames) > 0
	if hasAudio {
		t0 = min(t0, a.firstPTS)
	}
	// toMovie converts a duration to the movie timescale (milliseconds),
	// rounding to nearest; toMovieCeil rounds up, used for the length of
	// a track's presentation so that rounding never cuts off its end.
	toMovie := func(ticks int64, timescale int64) uint64 {
		return uint64(math.Round(float64(ticks) * movieTimescale / float64(timescale)))
	}
	toMovieCeil := func(ticks int64, timescale int64) uint64 {
		return uint64(math.Ceil(float64(ticks) * movieTimescale / float64(timescale)))
	}

	// Video track.
	if len(v.ppsNALs) > 255 {
		return nil, errors.New("too many H.264 picture parameter sets")
	}
	avcC := avcDecoderConfig(v.sps, v.spsNAL, v.ppsNALs)
	vt := &mp4Track{
		id:          1,
		video:       true,
		timescale:   tsClock,
		samples:     v.samples,
		sampleEntry: avc1Entry(v.sps.width, v.sps.height, avcC),
		width:       v.sps.width,
		height:      v.sps.height,
		emptyDelay:  toMovie(minPTS-t0, tsClock),
		mediaTime:   minPTS - v.dts[0], // first displayed frame, in media time
		presentDur:  toMovieCeil(endPTS-minPTS, tsClock),
	}
	for i := range vt.samples {
		vt.samples[i].timeSec = float64(v.dts[i]-t0) / tsClock
	}
	tracks := []*mp4Track{vt}

	if hasAudio {
		// The audio track's timescale is the sample rate, so durations are
		// in samples: 1024 per AAC frame, more where a gap was preserved.
		var total, maxFrame uint64
		samples := make([]mp4Sample, len(a.frames))
		start := float64(a.firstPTS-t0) / tsClock
		var at0 int64 // decoding time of the current frame, in samples
		for i, f := range a.frames {
			samples[i] = mp4Sample{
				data:     f,
				duration: a.durations[i],
				sync:     true,
				timeSec:  start + float64(at0)/float64(a.cfg.sampleRate),
			}
			at0 += int64(a.durations[i])
			total += uint64(len(f))
			maxFrame = max(maxFrame, uint64(len(f)))
		}
		seconds := float64(len(a.frames)) * 1024 / float64(a.cfg.sampleRate)
		avg := uint32(float64(total*8) / seconds)
		at := &mp4Track{
			id:          2,
			timescale:   uint32(a.cfg.sampleRate),
			samples:     samples,
			sampleEntry: mp4aEntry(a.cfg, avg, peakBitrate(samples, a.cfg.sampleRate), uint32(maxFrame)),
			emptyDelay:  toMovie(a.firstPTS-t0, tsClock),
			mediaTime:   0,
			presentDur:  toMovieCeil(a.total, int64(a.cfg.sampleRate)),
		}
		tracks = append(tracks, at)
	}
	return tracks, nil
}

// peakBitrate is the highest bitrate over any one-second window of audio,
// which the esds box reports as maxBitrate.
func peakBitrate(samples []mp4Sample, sampleRate int) uint32 {
	perSecond := max(1, sampleRate/1024) // frames per second, rounded down
	var window, peak uint64
	for i, s := range samples {
		window += uint64(len(s.data))
		if i >= perSecond {
			window -= uint64(len(samples[i-perSecond].data))
		}
		peak = max(peak, window)
	}
	// Scale the window (perSecond frames) to exactly one second.
	return uint32(float64(peak*8) * float64(sampleRate) / float64(perSecond*1024))
}

// sortedKeys is a small helper for deterministic diagnostics.
func sortedKeys(m map[byte]bool) []int {
	var ks []int
	for k := range m {
		ks = append(ks, int(k))
	}
	sort.Ints(ks)
	return ks
}
