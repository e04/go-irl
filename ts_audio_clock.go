package main

import "time"

// Each track has an independent input clock and output boundary. A shared
// rebase discards input corrections but preserves already delivered samples.
type audioClock struct {
	endPTS     uint64
	hasEnd     bool
	guard      bool
	offset     uint64
	lastInput  uint64
	hasInput   bool
	resetCount int
	resetPTS   uint64
}

func (s *tsShaper) audioClockLocked(pid uint16) *audioClock {
	c := s.audioClocks[pid]
	if c == nil {
		c = &audioClock{}
		s.audioClocks[pid] = c
	}
	return c
}

func (c *audioClock) resetInput() {
	*c = audioClock{endPTS: c.endPTS, hasEnd: c.hasEnd, guard: c.hasEnd}
}

func (c *audioClock) advanceEnd(end uint64) {
	end &= tsTimestampMask
	if !c.hasEnd || tsDiff(end, c.endPTS) > 0 {
		c.endPTS = end
		c.hasEnd = true
	}
}

func (c *audioClock) confirmReset(pts uint64) bool {
	delta := tsDiff(pts, c.resetPTS)
	if delta <= 0 || delta > maxClockResetStep90k {
		c.resetCount = 0
	}
	c.resetPTS = pts
	c.resetCount++
	return c.resetCount >= audioClockResetThreshold
}

// Map the audio PTS without letting an isolated late PES move video or PCR.
// Silence advances the output boundary, never the last real input timestamp.
func (s *tsShaper) mapAudioPTSLocked(c *audioClock, pts uint64, discontinuity bool, now time.Time) (uint64, bool) {
	if !s.hasRef || s.needRebase {
		s.rebaseTimestampLocked(pts, now)
	}
	shared := (pts + s.tsOffset) & tsTimestampMask
	out := (shared + c.offset) & tsTimestampMask
	diff := tsDiff(out, s.lastOutTS)
	overlap := c.guard && tsDiff(out, c.endPTS) < 0
	jump := diff < tsBackwardJumpThreshold || diff > int64(durationTo90k(now.Sub(s.lastOutWall)))+tsForwardJumpSlack
	// A delayed burst still advances from the previous real input. Require
	// evidence of a new input epoch before replacing a healthy video clock's mapping.
	backwards := c.hasInput && tsDiff(pts, c.lastInput) < 0
	// The first PES after a shared rebase has no input history. Its
	// discontinuity flag cannot override the previous session's output boundary.
	if overlap && !c.hasInput {
		return 0, false
	}
	if jump || overlap || backwards {
		if !discontinuity {
			if !backwards && (overlap || diff < 0) {
				c.resetCount = 0
				return 0, false
			}
			if !c.confirmReset(pts) {
				return 0, false
			}
		}
		if s.videoClockActiveLocked(now) || len(s.audioClocks) > 1 {
			out = s.lastOutTS
			if c.hasEnd && tsDiff(c.endPTS, out) > 0 {
				out = c.endPTS
			}
			c.offset = (out - shared) & tsTimestampMask
		} else {
			s.needRebase = true
			out = s.rebaseTimestampLocked(pts, now)
		}
	}
	c.resetCount = 0
	c.guard = false
	c.lastInput = pts
	c.hasInput = true
	if tsDiff(out, s.lastOutTS) > 0 {
		s.lastOutTS = out
		s.lastOutWall = now
	}
	return out, true
}
