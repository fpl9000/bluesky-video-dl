package main

// This file is a minimal MPEG-2 Transport Stream (MPEG-TS) demultiplexer,
// enough to pull H.264 video and AAC audio out of HLS segments.
//
// MPEG-TS basics (ISO/IEC 13818-1):
//
//   - The stream is a sequence of fixed 188-byte packets, each starting with
//     the sync byte 0x47. A 13-bit packet ID (PID) says which logical stream
//     the packet's payload belongs to.
//   - PID 0 carries the Program Association Table (PAT), which gives the PID
//     of each program's Program Map Table (PMT). The PMT lists the program's
//     elementary streams: their PIDs and stream types (0x1B = H.264 video,
//     0x0F = AAC audio in ADTS framing, and so on).
//   - An elementary stream is carried as PES (Packetized Elementary Stream)
//     packets, split across as many TS packets as needed. A TS packet with
//     the "payload unit start indicator" (PUSI) bit set begins a new PES
//     packet. Each PES header can carry a presentation timestamp (PTS) and a
//     decoding timestamp (DTS), in units of a 90 kHz clock.
//
// The demuxer reassembles PES packets and hands each finished one, with its
// timestamps, to a callback.

import (
	"bufio"
	"errors"
	"fmt"
	"io"
)

const (
	tsPacketSize = 188
	tsSyncByte   = 0x47

	streamTypeH264 = 0x1B // ITU-T H.264 / ISO/IEC 14496-10 video
	streamTypeAAC  = 0x0F // ISO/IEC 13818-7 AAC audio with ADTS framing
	streamTypeHEVC = 0x24 // H.265, recognized only to give a clear error
)

// pesPacket is one reassembled PES packet.
type pesPacket struct {
	streamType byte
	pts, dts   int64 // 90 kHz units; already "unwrapped" (see unwrap33)
	hasPTS     bool
	hasDTS     bool
	data       []byte // the elementary stream payload (PES header removed)
}

// pesAssembler collects the payload of one PES packet as it arrives.
type pesAssembler struct {
	streamType byte
	buf        []byte
	started    bool
	lastPTS    int64 // last unwrapped PTS, for 33-bit wraparound handling
	lastDTS    int64
	seenTS     bool
}

// tsDemuxer holds the parsing state for one transport stream.
type tsDemuxer struct {
	pmtPIDs map[uint16]bool          // PIDs that carry a PMT (from the PAT)
	streams map[uint16]*pesAssembler // elementary streams (from the PMT)
	onPES   func(*pesPacket) error   // called for each complete PES packet
	// unsupported records stream types seen in the PMT that cannot be
	// remuxed, so that a stream with no usable video can be explained.
	unsupported map[byte]bool
}

func newTSDemuxer(onPES func(*pesPacket) error) *tsDemuxer {
	return &tsDemuxer{
		pmtPIDs:     map[uint16]bool{},
		streams:     map[uint16]*pesAssembler{},
		onPES:       onPES,
		unsupported: map[byte]bool{},
	}
}

// demuxFile reads a whole transport stream from r.
func (d *tsDemuxer) demux(r io.Reader) error {
	br := bufio.NewReaderSize(r, 1<<20)
	pkt := make([]byte, tsPacketSize)
	for n := 0; ; n++ {
		if _, err := io.ReadFull(br, pkt); err != nil {
			if err == io.EOF {
				break
			}
			if err == io.ErrUnexpectedEOF {
				break // a truncated final packet is ignored
			}
			return err
		}
		if pkt[0] != tsSyncByte {
			return fmt.Errorf("lost MPEG-TS sync at packet %d (not a transport stream?)", n)
		}
		if err := d.packet(pkt); err != nil {
			return err
		}
	}
	// Flush the last PES packet of every stream.
	for _, s := range d.streams {
		if err := d.flush(s); err != nil {
			return err
		}
	}
	return nil
}

// packet processes one 188-byte TS packet.
func (d *tsDemuxer) packet(p []byte) error {
	pusi := p[1]&0x40 != 0
	pid := uint16(p[1]&0x1f)<<8 | uint16(p[2])
	afc := (p[3] >> 4) & 0x3 // adaptation field control

	payload := p[4:]
	if afc&0x2 != 0 { // an adaptation field precedes the payload
		afLen := int(payload[0])
		if 1+afLen > len(payload) {
			return nil // malformed; skip the packet
		}
		payload = payload[1+afLen:]
	}
	if afc&0x1 == 0 || len(payload) == 0 {
		return nil // no payload in this packet
	}

	switch {
	case pid == 0:
		if pusi {
			d.parsePAT(payload)
		}
	case d.pmtPIDs[pid]:
		if pusi {
			d.parsePMT(payload)
		}
	default:
		s := d.streams[pid]
		if s == nil {
			return nil // a stream that is not wanted (or PID 0x1FFF padding)
		}
		if pusi {
			// A new PES packet begins, so the previous one is complete.
			if err := d.flush(s); err != nil {
				return err
			}
			s.started = true
		}
		if s.started {
			s.buf = append(s.buf, payload...)
		}
	}
	return nil
}

// psiSection returns the table section in a PSI payload, skipping the
// "pointer field" that precedes it. Sections are assumed to fit in one TS
// packet, which is always true for the small PAT and PMT used in HLS.
func psiSection(payload []byte) []byte {
	ptr := int(payload[0])
	if 1+ptr+3 > len(payload) {
		return nil
	}
	sec := payload[1+ptr:]
	secLen := int(sec[1]&0x0f)<<8 | int(sec[2])
	if 3+secLen > len(sec) || secLen < 9 {
		return nil
	}
	// Return the section body without its CRC32 (the last 4 bytes).
	return sec[:3+secLen-4]
}

// parsePAT records the PMT PID of every program.
func (d *tsDemuxer) parsePAT(payload []byte) {
	sec := psiSection(payload)
	if sec == nil || sec[0] != 0x00 { // table_id 0 = PAT
		return
	}
	// Program loop starts after the 8-byte section header.
	for i := 8; i+4 <= len(sec); i += 4 {
		program := uint16(sec[i])<<8 | uint16(sec[i+1])
		pid := uint16(sec[i+2]&0x1f)<<8 | uint16(sec[i+3])
		if program != 0 { // program 0 points to the network table instead
			d.pmtPIDs[pid] = true
		}
	}
}

// parsePMT records the PID and type of each elementary stream we can use.
func (d *tsDemuxer) parsePMT(payload []byte) {
	sec := psiSection(payload)
	if sec == nil || sec[0] != 0x02 { // table_id 2 = PMT
		return
	}
	progInfoLen := int(sec[10]&0x0f)<<8 | int(sec[11])
	for i := 12 + progInfoLen; i+5 <= len(sec); {
		streamType := sec[i]
		pid := uint16(sec[i+1]&0x1f)<<8 | uint16(sec[i+2])
		esInfoLen := int(sec[i+3]&0x0f)<<8 | int(sec[i+4])
		i += 5 + esInfoLen
		switch streamType {
		case streamTypeH264, streamTypeAAC:
			if d.streams[pid] == nil {
				d.streams[pid] = &pesAssembler{streamType: streamType}
			}
		default:
			d.unsupported[streamType] = true
		}
	}
}

// flush parses the PES packet collected so far for s and passes it on.
func (d *tsDemuxer) flush(s *pesAssembler) error {
	buf := s.buf
	s.buf = s.buf[:0:0] // the callback keeps buf, so start a fresh slice
	if len(buf) < 9 || buf[0] != 0 || buf[1] != 0 || buf[2] != 1 {
		return nil // nothing collected, or not a PES packet start
	}
	pesLen := int(buf[4])<<8 | int(buf[5]) // 0 means "unbounded" (video)
	flags := buf[7]
	hdrLen := int(buf[8])
	if 9+hdrLen > len(buf) {
		return nil
	}
	data := buf[9+hdrLen:]
	if pesLen > 0 && 6+pesLen <= len(buf) {
		data = buf[9+hdrLen : 6+pesLen]
	}

	pkt := &pesPacket{streamType: s.streamType, data: data}
	ptsDTS := flags >> 6
	if ptsDTS&0x2 != 0 && hdrLen >= 5 {
		pkt.pts = s.unwrap(readTimestamp(buf[9:14]), &s.lastPTS)
		pkt.hasPTS = true
	}
	if ptsDTS == 0x3 && hdrLen >= 10 {
		pkt.dts = s.unwrap(readTimestamp(buf[14:19]), &s.lastDTS)
		pkt.hasDTS = true
	}
	if pkt.hasPTS && !pkt.hasDTS {
		pkt.dts, pkt.hasDTS = pkt.pts, true // DTS equals PTS when absent
	}
	if pkt.hasPTS {
		s.seenTS = true
	}
	return d.onPES(pkt)
}

// readTimestamp decodes a 33-bit PTS/DTS spread over 5 bytes with marker bits:
//
//	xxxx TTT1  TTTTTTTT TTTTTTT1  TTTTTTTT TTTTTTT1
func readTimestamp(b []byte) int64 {
	return int64(b[0]>>1&0x07)<<30 |
		int64(b[1])<<22 | int64(b[2]>>1)<<15 |
		int64(b[3])<<7 | int64(b[4]>>1)
}

// unwrap turns a 33-bit timestamp into a continuous 64-bit one. The 90 kHz
// clock wraps around every 2^33 ticks (about 26.5 hours), and a stream may
// start shortly before a wrap. Each value is placed in the 2^33 period that
// puts it closest to the previous value from the same stream.
func (s *pesAssembler) unwrap(ts int64, last *int64) int64 {
	const period = int64(1) << 33
	if !s.seenTS {
		*last = ts
		return ts
	}
	ts += (*last / period) * period
	if ts-*last > period/2 {
		ts -= period
	} else if *last-ts > period/2 {
		ts += period
	}
	*last = ts
	return ts
}

// errNoVideo is returned when a stream has no H.264 video to remux.
var errNoVideo = errors.New("no H.264 video found in the stream")
