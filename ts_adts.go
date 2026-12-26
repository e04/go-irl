package main

import "time"

// adtsSampleRates maps the 4-bit ADTS sampling_frequency_index to Hz.
var adtsSampleRates = [16]int{
	96000, 88200, 64000, 48000, 44100, 32000, 24000, 22050,
	16000, 12000, 11025, 8000, 7350, 0, 0, 0,
}

// Minimal valid AAC-LC silent raw_data_blocks (verified with ffmpeg).
var (
	aacLCSilenceMono   = []byte{0x01, 0x18, 0x20, 0x07}
	aacLCSilenceStereo = []byte{0x21, 0x10, 0x04, 0x60, 0x8C, 0x1C}
)

type adtsParams struct {
	valid         bool
	profile       byte // 2-bit audioObjectType - 1 (1 = AAC-LC)
	sampleRateIdx byte // 4-bit index into adtsSampleRates
	channelCfg    byte // 3-bit channel configuration (1 = mono, 2 = stereo)
	sampleRate    int
}

func (s *tsShaper) resetSilenceLocked() {
	s.adtsAudioPID = 0
	s.adts = adtsParams{}
	s.audioCoveredUntilWall = time.Time{}
	s.silenceFramesEmitted = 0
}

func (s *tsShaper) tickLocked(now time.Time) []byte {
	if !s.sessionActive || !s.adts.valid || s.adtsAudioPID == 0 {
		return nil
	}
	if s.adts.profile != 1 || (s.adts.channelCfg != 1 && s.adts.channelCfg != 2) {
		return nil
	}
	if s.audioCoveredUntilWall.IsZero() {
		return nil
	}

	sinceCovered := now.Sub(s.audioCoveredUntilWall)
	if sinceCovered < s.silenceTrigger || sinceCovered > s.maxSilenceDuration {
		return nil
	}

	sr := uint64(s.adts.sampleRate)
	targetFrames := uint64(sinceCovered.Nanoseconds()) * sr / (1024 * uint64(time.Second))
	if targetFrames <= s.silenceFramesEmitted {
		return nil
	}

	toEmit := int(targetFrames - s.silenceFramesEmitted)
	if toEmit > maxSilenceFramesPerTick {
		toEmit = maxSilenceFramesPerTick
	}

	clock := s.audioClocks[s.adtsAudioPID]
	var out []byte
	for i := 0; i < toEmit; i++ {
		// Compute each frame's PTS from silenceBasePTS + exact rational offset
		// so sample rates like 44.1kHz never accumulate rounding drift.
		pts := (s.silenceBasePTS + (s.silenceFramesEmitted*1024*tsClockHz)/sr) & tsTimestampMask
		pkt := s.buildSilenceAudioPacketLocked(pts)
		out = append(out, pkt[:]...)
		s.silenceFramesEmitted++
		endPTS := (s.silenceBasePTS + (s.silenceFramesEmitted*1024*tsClockHz)/sr) & tsTimestampMask

		clock.advanceEnd(endPTS)
		clock.guard = true
		if s.hasRef && tsDiff(pts, s.lastOutTS) > 0 {
			s.lastOutTS = pts
			s.lastOutWall = now
		}
	}
	return out
}

// scanADTSFrames reassembles the PES payload across pkts, learns ADTS
// parameters from the first frame, and returns the exact number of ADTS frames.
func scanADTSFrames(pkts [][tsPacketSize]byte, params *adtsParams) int {
	var pes []byte
	for i := range pkts {
		p := &pkts[i]
		afc := (p[3] >> 4) & 0x03
		off := 4
		if afc == 3 {
			off = 5 + int(p[4])
		} else if afc != 1 {
			continue
		}
		if off < tsPacketSize {
			pes = append(pes, p[off:]...)
		}
	}
	if len(pes) < 9 || !hasPESHeader(pes) {
		return 0
	}
	pesLen := int(pes[4])<<8 | int(pes[5])
	if pesLen != 0 && pesLen < 3 {
		return 0
	}
	if pesLen > 0 && 6+pesLen < len(pes) {
		pes = pes[:6+pesLen]
	}
	esOff := 9 + int(pes[8])
	if esOff >= len(pes) {
		return 0
	}
	es := pes[esOff:]

	count := 0
	pos := 0
	for pos+7 <= len(es) {
		if es[pos] != 0xFF || (es[pos+1]&0xF0) != 0xF0 {
			break
		}
		frameLen := (int(es[pos+3]&0x03) << 11) | (int(es[pos+4]) << 3) | (int(es[pos+5]) >> 5)
		if frameLen < 7 || pos+frameLen > len(es) {
			break
		}
		if count == 0 {
			profile := (es[pos+2] >> 6) & 0x03
			srIdx := (es[pos+2] >> 2) & 0x0F
			chCfg := ((es[pos+2] & 0x01) << 2) | ((es[pos+3] >> 6) & 0x03)
			sr := adtsSampleRates[srIdx]
			if sr > 0 && chCfg > 0 {
				*params = adtsParams{
					valid:         true,
					profile:       profile,
					sampleRateIdx: srIdx,
					channelCfg:    chCfg,
					sampleRate:    sr,
				}
			}
		}
		count++
		pos += frameLen
	}
	return count
}

func (s *tsShaper) buildSilenceAudioPacketLocked(pts uint64) [tsPacketSize]byte {
	var raw []byte
	if s.adts.channelCfg == 1 {
		raw = aacLCSilenceMono
	} else {
		raw = aacLCSilenceStereo
	}

	frameLen := 7 + len(raw)
	adts := [7]byte{
		0xFF,
		0xF1, // MPEG-4, Layer 0, protection_absent=1
		(s.adts.profile << 6) | (s.adts.sampleRateIdx << 2) | ((s.adts.channelCfg >> 2) & 0x01),
		((s.adts.channelCfg & 0x03) << 6) | byte((frameLen>>11)&0x03),
		byte((frameLen >> 3) & 0xFF),
		byte(((frameLen & 0x07) << 5) | 0x1F),
		0xFC, // buffer fullness 0x7FF, 1 raw data block
	}

	// PES header (14 bytes: 9 base + 5 PTS) + ADTS header (7 bytes) + raw AAC.
	pesPayloadLen := 8 + frameLen // 3 (flags+hdrLen) + 5 (PTS) + ADTS frame
	pes := make([]byte, 0, 14+frameLen)
	pes = append(pes,
		0x00, 0x00, 0x01, // start code
		0xC0, // audio stream_id 0
		byte(pesPayloadLen>>8), byte(pesPayloadLen),
		0x80,                         // marker '10'
		0x80,                         // PTS_DTS_flags = '10' (PTS only)
		0x05,                         // PES_header_data_length = 5
		0x21, 0x00, 0x01, 0x00, 0x01, // PTS placeholder
	)
	writePESTimeStamp(pes[9:14], pts)
	pes = append(pes, adts[:]...)
	pes = append(pes, raw...)

	// Pack into a single 188-byte TS packet using adaptation field stuffing.
	var pkt [tsPacketSize]byte
	pkt[0] = tsSyncByte
	pkt[1] = 0x40 | byte((s.adtsAudioPID>>8)&0x1F) // PUSI=1
	pkt[2] = byte(s.adtsAudioPID)
	pkt[3] = 0x30 // adaptation + payload; CC filled below

	stuffing := tsPacketSize - 4 - len(pes)
	afLen := stuffing - 1
	pkt[4] = byte(afLen)
	if afLen > 0 {
		pkt[5] = 0x00 // adaptation flags
		for i := 6; i < 5+afLen; i++ {
			pkt[i] = 0xFF
		}
	}
	copy(pkt[5+afLen:], pes)

	s.renumberCCLocked(&pkt, s.adtsAudioPID, true)
	return pkt
}
