package main

import "time"

type audioPESBuf struct {
	pkts      [][tsPacketSize]byte
	expected  int // 6 + PES_packet_length
	collected int // payload bytes accumulated so far
}

// processAudioPacketLocked buffers multi-packet audio PES units until complete
// (when PES_packet_length > 0), dropping any truncated PES on loss/reconnect.
func (s *tsShaper) processAudioPacketLocked(pkt *[tsPacketSize]byte, pid uint16, info pidInfo, pusi bool, payloadOff int, now time.Time, out []byte) []byte {
	payload := pkt[payloadOff:]
	if pusi {
		delete(s.audioBuf, pid)
		delete(s.unboundedAudio, pid)
		s.waitAudioSync[pid] = false
		if !hasPESHeader(payload) {
			return out
		}
		pesLen := int(payload[4])<<8 | int(payload[5])
		if pesLen == 0 {
			// Only forward continuations if the PES start survived the clock checks.
			before := len(out)
			out = s.emitCompleteAudioPESLocked([][tsPacketSize]byte{*pkt}, pid, info, now, out)
			s.unboundedAudio[pid] = len(out) > before
			return out
		}
		buf := &audioPESBuf{
			pkts:      [][tsPacketSize]byte{*pkt},
			expected:  6 + pesLen,
			collected: len(payload),
		}
		if buf.collected >= buf.expected {
			return s.emitCompleteAudioPESLocked(buf.pkts, pid, info, now, out)
		}
		s.audioBuf[pid] = buf
		return out
	}

	if s.waitAudioSync[pid] {
		return out
	}
	if s.unboundedAudio[pid] {
		p := *pkt
		afc := (p[3] >> 4) & 0x03
		if afc == 3 && p[4] >= 7 && (p[5]&0x10 != 0) {
			s.rewritePCRLocked(&p, now)
		}
		s.renumberCCLocked(&p, pid, true)
		return append(out, p[:]...)
	}
	buf := s.audioBuf[pid]
	if buf == nil {
		return out
	}
	buf.pkts = append(buf.pkts, *pkt)
	buf.collected += len(payload)
	if buf.collected >= buf.expected {
		delete(s.audioBuf, pid)
		return s.emitCompleteAudioPESLocked(buf.pkts, pid, info, now, out)
	}
	return out
}

func (s *tsShaper) emitCompleteAudioPESLocked(pkts [][tsPacketSize]byte, pid uint16, info pidInfo, now time.Time, out []byte) []byte {
	first := &pkts[0]
	afc := (first[3] >> 4) & 0x03
	payloadOff := 4
	if afc == 3 {
		payloadOff = 5 + int(first[4])
	}
	if payloadOff >= tsPacketSize {
		return out
	}

	payload := first[payloadOff:]

	pts, hasPTS, dts, hasDTS := readPESTimeStamps(payload)
	discont := afc == 3 && first[4] > 0 && first[5]&0x80 != 0
	if afc == 3 && first[4] >= 7 && first[5]&0x10 != 0 {
		s.rewritePCRLocked(first, now)
	}
	if hasPTS {
		clock := s.audioClockLocked(pid)
		outPTS, accept := s.mapAudioPTSLocked(clock, pts, discont, now)
		if !accept {
			return out
		}
		s.recordAudioLocked(clock, pid, info, pkts, outPTS, now)
		writePESTimeStamp(payload[9:14], outPTS)
		if hasDTS {
			// Use exactly the same offset, even when the audio clock is independent.
			writePESTimeStamp(payload[14:19], (dts+outPTS-pts)&tsTimestampMask)
		}
	}
	for i := range pkts {
		if i > 0 {
			p := &pkts[i]
			pAfc := (p[3] >> 4) & 0x03
			if pAfc == 3 && p[4] >= 7 && (p[5]&0x10 != 0) {
				s.rewritePCRLocked(p, now)
			}
		}
		s.renumberCCLocked(&pkts[i], pid, true)
		out = append(out, pkts[i][:]...)
	}
	return out
}

// Count real samples on every ADTS track, even though only one track
// supplies the format and schedule for synthetic silence.
func (s *tsShaper) recordAudioLocked(c *audioClock, pid uint16, info pidInfo, pkts [][tsPacketSize]byte, pts uint64, now time.Time) {
	if info.streamType != streamTypeADTSAAC {
		c.advanceEnd(pts + 1)
		return
	}
	var params adtsParams
	count := scanADTSFrames(pkts, &params)
	if !params.valid || count == 0 {
		c.advanceEnd(pts + 1)
		if s.adtsAudioPID == pid {
			s.resetSilenceLocked()
		}
		return
	}
	samples := uint64(count) * 1024
	rate := uint64(params.sampleRate)
	end := (pts + samples*tsClockHz/rate) & tsTimestampMask
	c.advanceEnd(end)
	if s.adtsAudioPID == 0 || s.adtsAudioPID == pid {
		s.adtsAudioPID = pid
		s.adts = params
		s.silenceBasePTS = end
		s.silenceFramesEmitted = 0
		s.audioCoveredUntilWall = now.Add(time.Duration(samples * uint64(time.Second) / rate))
	}
}
