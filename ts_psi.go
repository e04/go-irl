package main

// psiCollector reassembles single- or multi-packet PSI sections (PAT/PMT)
// bounded by section_length, validates their MPEG-2 CRC32 before accepting,
// and retains the last valid packet sequence for re-emission.
type psiCollector struct {
	pkts     [][tsPacketSize]byte
	sec      []byte
	expected int
	complete [][tsPacketSize]byte
}

// abort discards any in-progress partial PSI section while preserving the last
// valid complete cache.
func (c *psiCollector) abort() {
	c.pkts = c.pkts[:0]
	c.sec = c.sec[:0]
	c.expected = 0
}

func (c *psiCollector) reset() {
	c.abort()
	c.complete = nil
}

func (c *psiCollector) push(pkt [tsPacketSize]byte, payload []byte, pusi bool) ([]byte, bool) {
	if pusi {
		c.abort()
		if len(payload) < 1 {
			return nil, false
		}
		ptr := int(payload[0])
		start := 1 + ptr
		if start+3 > len(payload) {
			return nil, false
		}
		secStart := payload[start:]
		secLen := int(secStart[1]&0x0F)<<8 | int(secStart[2])
		total := 3 + secLen
		if total < 8 || total > maxPSISectionSize {
			return nil, false
		}
		c.expected = total
		c.pkts = append(c.pkts, pkt)
		c.sec = append(c.sec, secStart...)
	} else {
		if c.expected == 0 {
			return nil, false
		}
		if len(c.pkts) >= maxPSIPackets {
			c.abort()
			return nil, false
		}
		c.pkts = append(c.pkts, pkt)
		c.sec = append(c.sec, payload...)
	}

	if len(c.sec) >= c.expected {
		candidate := c.sec[:c.expected]
		if !validMPEG2CRC32(candidate) {
			c.abort()
			return nil, false
		}
		out := append([]byte(nil), candidate...)
		c.complete = append(c.complete[:0], c.pkts...)
		c.abort()
		return out, true
	}
	return nil, false
}

// mpeg2CRC32 computes the ISO/IEC 13818-1 CRC-32/MPEG-2 checksum
// (polynomial 0x04C11DB7, initial value 0xFFFFFFFF, no reflection or final XOR).
func mpeg2CRC32(data []byte) uint32 {
	crc := uint32(0xFFFFFFFF)
	for _, b := range data {
		crc ^= uint32(b) << 24
		for i := 0; i < 8; i++ {
			if crc&0x80000000 != 0 {
				crc = (crc << 1) ^ 0x04C11DB7
			} else {
				crc <<= 1
			}
		}
	}
	return crc
}

func validMPEG2CRC32(sec []byte) bool {
	return len(sec) >= 4 && mpeg2CRC32(sec) == 0
}

func (s *tsShaper) emitCachedTablesLocked(out []byte) []byte {
	for i := range s.pat.complete {
		p := s.pat.complete[i]
		s.renumberCCLocked(&p, 0x0000, true)
		out = append(out, p[:]...)
	}
	if s.pmtPID != 0 {
		for i := range s.pmt.complete {
			p := s.pmt.complete[i]
			s.renumberCCLocked(&p, s.pmtPID, true)
			out = append(out, p[:]...)
		}
	}
	return out
}

func patProgramPID(sec []byte) uint16 {
	if len(sec) < 8 || sec[0] != 0x00 {
		return 0
	}
	secLen := int(sec[1]&0x0F)<<8 | int(sec[2])
	end := 3 + secLen - 4 // exclude 4-byte CRC32
	if end > len(sec) || end < 8 {
		return 0
	}
	for i := 8; i+4 <= end; i += 4 {
		progNum := uint16(sec[i])<<8 | uint16(sec[i+1])
		pid := (uint16(sec[i+2]&0x1F) << 8) | uint16(sec[i+3])
		if progNum != 0 && pid != 0 {
			return pid
		}
	}
	return 0
}

func (s *tsShaper) parsePATSectionLocked(sec []byte) {
	if pid := patProgramPID(sec); pid != 0 && s.pmtPID != pid {
		s.pmtPID = pid
		s.pmt.reset()
	}
}

func pmtStreams(sec []byte) (uint16, map[uint16]pidInfo) {
	if len(sec) < 12 || sec[0] != 0x02 {
		return 0, nil
	}
	secLen := int(sec[1]&0x0F)<<8 | int(sec[2])
	end := 3 + secLen - 4 // exclude 4-byte CRC32
	if end > len(sec) || end < 12 {
		return 0, nil
	}
	pcrPID := (uint16(sec[8]&0x1F) << 8) | uint16(sec[9])
	progInfoLen := int(sec[10]&0x0F)<<8 | int(sec[11])
	pos := 12 + progInfoLen
	if pos > end {
		return 0, nil
	}

	newStreams := make(map[uint16]pidInfo)
	for pos+5 <= end {
		streamType := sec[pos]
		esPID := (uint16(sec[pos+1]&0x1F) << 8) | uint16(sec[pos+2])
		esInfoLen := int(sec[pos+3]&0x0F)<<8 | int(sec[pos+4])
		pos += 5 + esInfoLen
		if pos > end {
			return 0, nil
		}
		kind := classifyStreamType(streamType)
		if kind != streamUnknown {
			newStreams[esPID] = pidInfo{kind: kind, streamType: streamType}
		}
	}

	return pcrPID, newStreams
}

func (s *tsShaper) parsePMTSectionLocked(sec []byte) {
	pcrPID, newStreams := pmtStreams(sec)
	if newStreams == nil {
		return
	}
	s.pcrPID = pcrPID
	// Purge state for PIDs removed or whose codec/kind changed.
	for oldPID, oldInfo := range s.streams {
		newInfo, exists := newStreams[oldPID]
		if !exists || newInfo != oldInfo {
			delete(s.audioBuf, oldPID)
			delete(s.audioClocks, oldPID)
			delete(s.unboundedAudio, oldPID)
			delete(s.waitAudioSync, oldPID)
			delete(s.waitVideoKeyframe, oldPID)
			delete(s.videoWaitSince, oldPID)
			delete(s.inCC, oldPID)
			delete(s.hasInCC, oldPID)
			delete(s.lastInPkt, oldPID)
		}
	}

	// If the tracked ADTS audio PID disappeared or changed codec, stop silence fill.
	if s.adtsAudioPID != 0 {
		info, ok := newStreams[s.adtsAudioPID]
		if !ok || info.kind != streamAudio || info.streamType != streamTypeADTSAAC {
			s.resetSilenceLocked()
		}
	}

	// Ensure newly discovered video PIDs after a reconnect wait for a keyframe.
	if s.pendingResyncAll {
		for pid, info := range newStreams {
			if info.kind == streamVideo {
				s.waitVideoKeyframe[pid] = true
				s.needTables = true
			}
		}
	}

	s.streams = newStreams
}

func classifyStreamType(st byte) streamKind {
	switch st {
	case streamTypeH264, streamTypeH265, streamTypeMPEG2Video:
		return streamVideo
	case streamTypeADTSAAC, streamTypeLATMAAC, streamTypeMPEG1Audio, streamTypeMPEG2Audio:
		return streamAudio
	default:
		return streamUnknown
	}
}
