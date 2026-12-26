package main

import "time"

func (s *tsShaper) videoClockActiveLocked(now time.Time) bool {
	return !s.lastVideoOrPCRWall.IsZero() && now.Sub(s.lastVideoOrPCRWall) < videoClockActiveWindow
}

func (s *tsShaper) buildPCROnlyPacketLocked(pid uint16, pcrBytes []byte, now time.Time) [tsPacketSize]byte {
	var pkt [tsPacketSize]byte
	pkt[0] = tsSyncByte
	pkt[1] = byte((pid >> 8) & 0x1F)
	pkt[2] = byte(pid)
	pkt[3] = 0x20 // adaptation field only; CC preserved below
	pkt[4] = tsPacketSize - 5
	pkt[5] = 0x10 // PCR_flag = 1
	copy(pkt[6:12], pcrBytes)
	s.rewritePCRLocked(&pkt, now)
	for i := 12; i < tsPacketSize; i++ {
		pkt[i] = 0xFF
	}
	s.renumberCCLocked(&pkt, pid, false)
	return pkt
}

// rebaseTimestampLocked maps an input 33-bit 90kHz timestamp onto the
// continuous output timeline.
func (s *tsShaper) rebaseTimestampLocked(inTS uint64, now time.Time) uint64 {
	inTS &= tsTimestampMask
	if !s.hasRef {
		s.hasRef = true
		s.tsOffset = 0
		s.lastOutTS = inTS
		s.lastOutWall = now
		s.needRebase = false
		return inTS
	}

	candidate := (inTS + s.tsOffset) & tsTimestampMask
	diff := tsDiff(candidate, s.lastOutTS)
	elapsed := now.Sub(s.lastOutWall)
	if elapsed < 0 {
		elapsed = 0
	}
	elapsed90k := int64(durationTo90k(elapsed))

	if s.needRebase || diff < tsBackwardJumpThreshold || diff > elapsed90k+tsForwardJumpSlack {
		step := elapsed
		if step < minRebaseElapsed {
			step = minRebaseElapsed
		}
		if step > maxRebaseElapsed {
			step = maxRebaseElapsed
		}
		target := (s.lastOutTS + durationTo90k(step)) & tsTimestampMask

		// Choose one shared origin, but keep each track's overlap check independent.
		for _, clock := range s.audioClocks {
			if clock.hasEnd && tsDiff(clock.endPTS, target) > 0 {
				target = clock.endPTS
			}
			clock.resetInput()
		}
		s.tsOffset = (target - inTS) & tsTimestampMask
		candidate = target
		s.needRebase = false
	}

	if tsDiff(candidate, s.lastOutTS) > 0 {
		s.lastOutTS = candidate
		s.lastOutWall = now
	}
	return candidate
}

func hasPESHeader(payload []byte) bool {
	return len(payload) >= 9 && payload[0] == 0x00 && payload[1] == 0x00 && payload[2] == 0x01
}

func readPESTimeStamps(payload []byte) (pts uint64, hasPTS bool, dts uint64, hasDTS bool) {
	if len(payload) < 9 {
		return 0, false, 0, false
	}
	flags := (payload[7] >> 6) & 0x03
	hdrDataLen := int(payload[8])
	if 9+hdrDataLen > len(payload) {
		return 0, false, 0, false
	}
	if flags == 0x02 && hdrDataLen >= 5 && len(payload) >= 14 {
		return decode33BitTS(payload[9:14]), true, 0, false
	}
	if flags == 0x03 && hdrDataLen >= 10 && len(payload) >= 19 {
		return decode33BitTS(payload[9:14]), true, decode33BitTS(payload[14:19]), true
	}
	return 0, false, 0, false
}

func decode33BitTS(b []byte) uint64 {
	return (uint64(b[0]&0x0E) << 29) |
		(uint64(b[1]) << 22) |
		(uint64(b[2]&0xFE) << 14) |
		(uint64(b[3]) << 7) |
		(uint64(b[4]) >> 1)
}

func writePESTimeStamp(b []byte, ts uint64) {
	prefix := b[0] & 0xF0 // preserve '0010', '0011', or '0001' prefix
	b[0] = prefix | byte((ts>>29)&0x0E) | 0x01
	b[1] = byte(ts >> 22)
	b[2] = byte((ts>>14)&0xFE) | 0x01
	b[3] = byte(ts >> 7)
	b[4] = byte((ts<<1)&0xFE) | 0x01
}

func readPCRBase(b []byte) uint64 {
	return (uint64(b[0]) << 25) |
		(uint64(b[1]) << 17) |
		(uint64(b[2]) << 9) |
		(uint64(b[3]) << 1) |
		(uint64(b[4]) >> 7)
}

func writePCRBase(b []byte, base uint64) {
	b[0] = byte(base >> 25)
	b[1] = byte(base >> 17)
	b[2] = byte(base >> 9)
	b[3] = byte(base >> 1)
	b[4] = (byte(base&0x01) << 7) | (b[4] & 0x7F)
}

// tsDiff returns the signed 33-bit difference (a - b) in [-2^32, 2^32-1].
func tsDiff(a, b uint64) int64 {
	d := (a - b) & tsTimestampMask
	if d >= (uint64(1) << (tsTimestampBits - 1)) {
		return int64(d) - int64(uint64(1)<<tsTimestampBits)
	}
	return int64(d)
}

func durationTo90k(d time.Duration) uint64 {
	if d <= 0 {
		return 0
	}
	return uint64(d.Nanoseconds()) * tsClockHz / uint64(time.Second)
}

func (s *tsShaper) rewritePCRLocked(pkt *[tsPacketSize]byte, now time.Time) {
	out := s.rebaseTimestampLocked(readPCRBase(pkt[6:12]), now)
	s.lastVideoOrPCRWall = now
	writePCRBase(pkt[6:12], out)
}
