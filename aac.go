package main

// This file handles the AAC audio side of the remux.
//
// In an MPEG transport stream, AAC is framed with ADTS (Audio Data Transport
// Stream) headers: every compressed frame of 1024 audio samples starts with
// a 7-byte (or 9-byte, with CRC) header giving the profile, sample rate,
// channel layout and frame length. MP4 stores bare AAC frames instead, and
// describes the format once, in an "AudioSpecificConfig" inside the "esds"
// box. So remuxing AAC means stripping the ADTS headers and building that
// 2-byte config from the first header.

import (
	"errors"
	"fmt"
)

// adtsSampleRates maps the 4-bit sampling_frequency_index to a rate in Hz.
var adtsSampleRates = [...]int{
	96000, 88200, 64000, 48000, 44100, 32000, 24000, 22050,
	16000, 12000, 11025, 8000, 7350,
}

// aacConfig is the stream format described by an ADTS header.
type aacConfig struct {
	objectType int // MPEG-4 audio object type: profile + 1 (2 = AAC LC)
	rateIndex  int // sampling_frequency_index
	sampleRate int // in Hz
	channels   int // channel_configuration (1 = mono, 2 = stereo, ...)
}

// audioSpecificConfig returns the 2-byte MPEG-4 AudioSpecificConfig
// (ISO/IEC 14496-3 section 1.6.2.1):
//
//	5 bits audioObjectType, 4 bits samplingFrequencyIndex,
//	4 bits channelConfiguration, 3 bits of GASpecificConfig (all zero).
func (c aacConfig) audioSpecificConfig() []byte {
	v := uint16(c.objectType)<<11 | uint16(c.rateIndex)<<7 | uint16(c.channels)<<3
	return []byte{byte(v >> 8), byte(v)}
}

// parseADTS splits a buffer of back-to-back ADTS frames into raw AAC frames
// and returns the format from the first header.
func parseADTS(b []byte) (cfg aacConfig, frames [][]byte, err error) {
	for len(b) > 0 {
		if len(b) < 7 || b[0] != 0xFF || b[1]&0xF0 != 0xF0 {
			return cfg, frames, errors.New("bad ADTS sync word in AAC audio")
		}
		protectionAbsent := b[1]&0x01 != 0
		profile := int(b[2] >> 6)                                    // 2 bits
		rateIndex := int(b[2] >> 2 & 0x0F)                           // 4 bits
		channels := int(b[2]&0x01)<<2 | int(b[3]>>6)                 // 3 bits
		frameLen := int(b[3]&0x03)<<11 | int(b[4])<<3 | int(b[5]>>5) // 13 bits, header included
		rawBlocks := int(b[6] & 0x03)                                // frames in this ADTS frame, minus 1

		hdrLen := 7
		if !protectionAbsent {
			hdrLen = 9 // a 2-byte CRC follows the header
		}
		if frameLen < hdrLen || frameLen > len(b) {
			return cfg, frames, errors.New("truncated ADTS frame in AAC audio")
		}
		if rateIndex >= len(adtsSampleRates) {
			return cfg, frames, fmt.Errorf("unsupported AAC sample rate index %d", rateIndex)
		}
		if rawBlocks != 0 {
			// Several raw frames in one ADTS frame is legal but very rare,
			// and splitting them needs a full AAC bitstream parser.
			return cfg, frames, errors.New("ADTS frames with multiple raw blocks are not supported")
		}
		if channels == 0 {
			// Channel layout given in-band by a program_config_element:
			// that would need a richer AudioSpecificConfig.
			return cfg, frames, errors.New("AAC channel configuration 0 is not supported")
		}
		c := aacConfig{objectType: profile + 1, rateIndex: rateIndex, sampleRate: adtsSampleRates[rateIndex], channels: channels}
		if len(frames) == 0 {
			cfg = c
		} else if c != cfg {
			return cfg, frames, errors.New("AAC audio format changes mid-stream")
		}
		frames = append(frames, b[hdrLen:frameLen])
		b = b[frameLen:]
	}
	return cfg, frames, nil
}
