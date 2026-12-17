package main

// This file handles the H.264 (AVC) side of the remux.
//
// In an MPEG transport stream, H.264 is in "Annex B" byte-stream format:
// NAL units (the codec's basic packets) separated by start codes 00 00 01
// or 00 00 00 01. MP4 files instead use "AVCC" format: each NAL unit is
// preceded by its length (here 4 bytes, big-endian), and the decoder setup
// data (the SPS and PPS parameter sets) is stored once in the file header
// in an "avcC" box rather than repeated in the stream.
//
// So remuxing H.264 means: split each access unit (one coded frame) into
// NAL units, pull out the SPS and PPS, drop access unit delimiters, and
// write the remaining NAL units with length prefixes.

import (
	"encoding/binary"
	"errors"
)

// H.264 NAL unit types used here (ITU-T H.264 Table 7-1).
const (
	nalSlice = 1 // coded slice of a non-IDR picture
	nalIDR   = 5 // coded slice of an IDR (instantaneous decoder refresh) picture
	nalSEI   = 6 // supplemental enhancement information
	nalSPS   = 7 // sequence parameter set
	nalPPS   = 8 // picture parameter set
	nalAUD   = 9 // access unit delimiter
)

// splitAnnexB splits an Annex B byte stream into NAL units (without start
// codes). Zero bytes before a start code belong to the start code (a 4-byte
// start code, or "trailing_zero_8bits"), so they are trimmed from the end of
// the preceding NAL unit; a NAL unit never legitimately ends in 0x00.
func splitAnnexB(b []byte) [][]byte {
	var nals [][]byte
	start := -1 // index of the current NAL unit's first byte
	i := 0
	for i+2 < len(b) {
		if b[i] == 0 && b[i+1] == 0 && b[i+2] == 1 {
			if start >= 0 {
				nals = appendNAL(nals, b[start:i])
			}
			i += 3
			start = i
			continue
		}
		i++
	}
	if start >= 0 && start < len(b) {
		nals = appendNAL(nals, b[start:])
	}
	return nals
}

// appendNAL trims trailing zero bytes and appends a non-empty NAL unit.
func appendNAL(nals [][]byte, nal []byte) [][]byte {
	for len(nal) > 0 && nal[len(nal)-1] == 0 {
		nal = nal[:len(nal)-1]
	}
	if len(nal) > 0 {
		nals = append(nals, nal)
	}
	return nals
}

// toAVCC converts NAL units to one MP4 sample: each unit gets a 4-byte
// big-endian length prefix.
func toAVCC(nals [][]byte) []byte {
	size := 0
	for _, n := range nals {
		size += 4 + len(n)
	}
	out := make([]byte, 0, size)
	for _, n := range nals {
		out = binary.BigEndian.AppendUint32(out, uint32(len(n)))
		out = append(out, n...)
	}
	return out
}

// spsInfo holds the fields of a sequence parameter set that the MP4 header
// needs: the profile and level (copied into the avcC box), the chroma format
// and bit depths (also in avcC for High profiles), and the frame size.
type spsInfo struct {
	profileIDC         byte
	constraintFlags    byte
	levelIDC           byte
	chromaFormatIDC    uint
	bitDepthLumaMinus8 uint
	bitDepthChromaM8   uint
	width, height      int
}

// highProfile reports whether the profile carries the extra chroma/bit-depth
// fields in the SPS (and therefore in the avcC box).
func highProfile(p byte) bool {
	switch p {
	case 100, 110, 122, 244, 44, 83, 86, 118, 128, 138, 139, 134, 135:
		return true
	}
	return false
}

// parseSPS decodes enough of a sequence parameter set (H.264 section 7.3.2.1)
// to learn the frame dimensions. The NAL unit passed in includes its 1-byte
// header.
func parseSPS(nal []byte) (*spsInfo, error) {
	if len(nal) < 4 || nal[0]&0x1f != nalSPS {
		return nil, errors.New("not an SPS")
	}
	s := &spsInfo{profileIDC: nal[1], constraintFlags: nal[2], levelIDC: nal[3], chromaFormatIDC: 1}
	r := &bitReader{data: unescapeRBSP(nal[4:])}

	r.ue() // seq_parameter_set_id
	if highProfile(s.profileIDC) {
		s.chromaFormatIDC = r.ue()
		if s.chromaFormatIDC == 3 {
			r.bit() // separate_colour_plane_flag
		}
		s.bitDepthLumaMinus8 = r.ue()
		s.bitDepthChromaM8 = r.ue()
		r.bit()           // qpprime_y_zero_transform_bypass_flag
		if r.bit() == 1 { // seq_scaling_matrix_present_flag
			n := 8
			if s.chromaFormatIDC == 3 {
				n = 12
			}
			for i := 0; i < n; i++ {
				if r.bit() == 1 { // seq_scaling_list_present_flag[i]
					size := 16
					if i >= 6 {
						size = 64
					}
					skipScalingList(r, size)
				}
			}
		}
	}
	r.ue()          // log2_max_frame_num_minus4
	switch r.ue() { // pic_order_cnt_type
	case 0:
		r.ue() // log2_max_pic_order_cnt_lsb_minus4
	case 1:
		r.bit() // delta_pic_order_always_zero_flag
		r.se()  // offset_for_non_ref_pic
		r.se()  // offset_for_top_to_bottom_field
		n := r.ue()
		for i := uint(0); i < n && !r.failed; i++ {
			r.se() // offset_for_ref_frame[i]
		}
	}
	r.ue()  // max_num_ref_frames
	r.bit() // gaps_in_frame_num_value_allowed_flag
	widthMbs := r.ue() + 1
	heightMapUnits := r.ue() + 1
	frameMbsOnly := r.bit()
	if frameMbsOnly == 0 {
		r.bit() // mb_adaptive_frame_field_flag
	}
	r.bit() // direct_8x8_inference_flag
	var cropL, cropR, cropT, cropB uint
	if r.bit() == 1 { // frame_cropping_flag
		cropL, cropR, cropT, cropB = r.ue(), r.ue(), r.ue(), r.ue()
	}
	if r.failed {
		return nil, errors.New("truncated SPS")
	}

	// Frame size in luma samples, less the cropping window. The crop
	// offsets are in units that depend on the chroma subsampling and on
	// whether the picture is coded as frames or fields (H.264 eq. 7-19..22).
	heightMbs := heightMapUnits * (2 - frameMbsOnly)
	cropUnitX, cropUnitY := uint(1), 2-frameMbsOnly
	switch s.chromaFormatIDC {
	case 1: // 4:2:0
		cropUnitX, cropUnitY = 2, 2*(2-frameMbsOnly)
	case 2: // 4:2:2
		cropUnitX, cropUnitY = 2, 1*(2-frameMbsOnly)
	}
	s.width = int(widthMbs*16 - (cropL+cropR)*cropUnitX)
	s.height = int(heightMbs*16 - (cropT+cropB)*cropUnitY)
	if s.width <= 0 || s.height <= 0 {
		return nil, errors.New("SPS gives an invalid frame size")
	}
	return s, nil
}

// skipScalingList reads past one scaling list (H.264 section 7.3.2.1.1.1).
func skipScalingList(r *bitReader, size int) {
	last, next := 8, 8
	for j := 0; j < size && !r.failed; j++ {
		if next != 0 {
			delta := r.se()
			next = (last + delta + 256) % 256
		}
		if next != 0 {
			last = next
		}
	}
}

// unescapeRBSP removes "emulation prevention" bytes. Inside a NAL unit, the
// encoder inserts 0x03 after any two zero bytes so that the payload can never
// contain a start code; the decoder must remove them before reading fields.
func unescapeRBSP(b []byte) []byte {
	out := make([]byte, 0, len(b))
	zeros := 0
	for _, c := range b {
		if zeros >= 2 && c == 3 {
			zeros = 0
			continue
		}
		out = append(out, c)
		if c == 0 {
			zeros++
		} else {
			zeros = 0
		}
	}
	return out
}

// bitReader reads big-endian bit fields and Exp-Golomb codes. Reading past
// the end sets failed instead of panicking; values read then are zero.
type bitReader struct {
	data   []byte
	pos    int // bit position
	failed bool
}

func (r *bitReader) bit() uint {
	if r.pos >= len(r.data)*8 {
		r.failed = true
		return 0
	}
	b := r.data[r.pos/8] >> (7 - r.pos%8) & 1
	r.pos++
	return uint(b)
}

// ue reads an unsigned Exp-Golomb code: N leading zero bits, a one bit, then
// N more bits; the value is 2^N - 1 + (those N bits).
func (r *bitReader) ue() uint {
	zeros := 0
	for r.bit() == 0 {
		if r.failed || zeros > 31 {
			r.failed = true
			return 0
		}
		zeros++
	}
	v := uint(0)
	for i := 0; i < zeros; i++ {
		v = v<<1 | r.bit()
	}
	return (1<<zeros - 1) + v
}

// se reads a signed Exp-Golomb code: 0, 1, -1, 2, -2, ... in that order.
func (r *bitReader) se() int {
	k := r.ue()
	if k%2 == 1 {
		return int(k+1) / 2
	}
	return -int(k / 2)
}

// avcDecoderConfig builds the payload of the MP4 "avcC" box
// (AVCDecoderConfigurationRecord, ISO/IEC 14496-15 section 5.3.3.1).
func avcDecoderConfig(sps *spsInfo, spsNAL []byte, ppsNALs [][]byte) []byte {
	b := []byte{
		1,                   // configurationVersion
		sps.profileIDC,      // AVCProfileIndication
		sps.constraintFlags, // profile_compatibility
		sps.levelIDC,        // AVCLevelIndication
		0xFC | 3,            // 6 reserved bits, lengthSizeMinusOne = 3 (4-byte lengths)
		0xE0 | 1,            // 3 reserved bits, numOfSequenceParameterSets = 1
	}
	b = binary.BigEndian.AppendUint16(b, uint16(len(spsNAL)))
	b = append(b, spsNAL...)
	b = append(b, byte(len(ppsNALs))) // numOfPictureParameterSets
	for _, pps := range ppsNALs {
		b = binary.BigEndian.AppendUint16(b, uint16(len(pps)))
		b = append(b, pps...)
	}
	if highProfile(sps.profileIDC) {
		// Extra fields required for High profiles.
		b = append(b,
			0xFC|byte(sps.chromaFormatIDC&3),
			0xF8|byte(sps.bitDepthLumaMinus8&7),
			0xF8|byte(sps.bitDepthChromaM8&7),
			0, // numOfSequenceParameterSetExt
		)
	}
	return b
}
