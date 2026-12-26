package main

import (
	"io"
	"sync"
	"time"
)

const (
	tsPacketSize = 188
	tsSyncByte   = 0x47
	tsMaxPID     = 0x1FFF
	tsNullPID    = 0x1FFF

	tsTimestampBits = 33
	tsTimestampMask = (uint64(1) << tsTimestampBits) - 1
	tsClockHz       = 90000

	// Stream types from ISO/IEC 13818-1 Table 2-34.
	streamTypeMPEG2Video = 0x02
	streamTypeMPEG1Audio = 0x03
	streamTypeMPEG2Audio = 0x04
	streamTypeADTSAAC    = 0x0F
	streamTypeLATMAAC    = 0x11
	streamTypeH264       = 0x1B
	streamTypeH265       = 0x24

	// ISO/IEC 13818-1 max PAT/PMT section size: 3-byte header + 1021-byte section_length.
	maxPSISectionSize = 1024
	maxPSIPackets     = (maxPSISectionSize / (tsPacketSize - 4)) + 2

	// Resync & timing safety limits.
	defaultMaxKeyframeWait    = 5 * time.Second
	defaultSilenceTrigger     = 120 * time.Millisecond
	defaultMaxSilenceDuration = 5 * time.Second
	maxRebaseElapsed          = 10 * time.Second
	minRebaseElapsed          = 1 * time.Millisecond
	tsBackwardJumpThreshold   = -2 * tsClockHz // -2s
	tsForwardJumpSlack        = 5 * tsClockHz  // +5s beyond wall-clock elapsed
	maxSilenceFramesPerTick   = 4

	audioClockResetThreshold = 3
	maxClockResetStep90k     = 2 * tsClockHz // 2s max step between consecutive audio PES
	videoClockActiveWindow   = 2 * time.Second
)

type streamKind uint8

const (
	streamUnknown streamKind = iota
	streamVideo
	streamAudio
)

type pidInfo struct {
	kind       streamKind
	streamType byte
}

// tsShaper shapes an incoming MPEG-TS stream (without decoding) so that
// downstream players such as OBS's standard Media Source survive packet loss,
// bitrate drops, and SRT reconnects without audio corruption or runaway drift.
//
// Low-latency design note: video PES packets are forwarded incrementally rather
// than buffered to completion. If a video frame is truncated mid-PES by packet
// loss, bytes already sent before the gap cannot be retracted, but all trailing
// fragments are dropped until the next clean keyframe. Audio PES packets (which
// carry explicit PES_packet_length) are buffered until complete so truncated
// audio frames are never forwarded.
//
// Non-MPEG-TS payloads are passed through untouched.
// All exported methods are safe for concurrent use.
type tsShaper struct {
	mu sync.Mutex

	// Configuration (overridable in tests).
	maxKeyframeWait    time.Duration
	silenceTrigger     time.Duration
	maxSilenceDuration time.Duration

	// Program table state.
	pmtPID           uint16
	pcrPID           uint16
	streams          map[uint16]pidInfo
	pat              psiCollector
	pmt              psiCollector
	needTables       bool // emit cached PAT/PMT before next resumed video packet
	pendingResyncAll bool // resync newly discovered video PIDs after reconnect

	// Input Continuity Counter and duplicate packet tracking per PID.
	inCC      map[uint16]byte
	hasInCC   map[uint16]bool
	lastInPkt map[uint16][tsPacketSize]byte

	// Output Continuity Counter renumbering per PID (preserved across reconnects).
	outCC    map[uint16]byte
	hasOutCC map[uint16]bool

	// Per-PID resync state after packet loss or reconnect.
	waitVideoKeyframe map[uint16]bool
	videoWaitSince    map[uint16]time.Time
	waitAudioSync     map[uint16]bool
	audioBuf          map[uint16]*audioPESBuf
	unboundedAudio    map[uint16]bool

	// Common 90kHz timeline rebase state (shared by Video, Audio, and PCR
	// so A/V sync is preserved across reconnects and timestamp jumps).
	hasRef             bool
	lastOutTS          uint64
	lastOutWall        time.Time
	lastVideoOrPCRWall time.Time // last video PTS or PCR observed
	tsOffset           uint64
	needRebase         bool

	audioClocks map[uint16]*audioClock

	// Audio silence-fill & stale-audio state (strictly bound to adtsAudioPID).
	sessionActive         bool
	adtsAudioPID          uint16
	adts                  adtsParams
	audioCoveredUntilWall time.Time // wall-clock time covered by emitted real audio
	silenceBasePTS        uint64    // 90kHz PTS of first silent frame to emit
	silenceFramesEmitted  uint64    // exact frame count emitted since silenceBasePTS
}

func newTSShaper() *tsShaper {
	return &tsShaper{
		audioClocks:        make(map[uint16]*audioClock),
		maxKeyframeWait:    defaultMaxKeyframeWait,
		silenceTrigger:     defaultSilenceTrigger,
		maxSilenceDuration: defaultMaxSilenceDuration,
		streams:            make(map[uint16]pidInfo),
		inCC:               make(map[uint16]byte),
		hasInCC:            make(map[uint16]bool),
		lastInPkt:          make(map[uint16][tsPacketSize]byte),
		outCC:              make(map[uint16]byte),
		hasOutCC:           make(map[uint16]bool),
		waitVideoKeyframe:  make(map[uint16]bool),
		videoWaitSince:     make(map[uint16]time.Time),
		waitAudioSync:      make(map[uint16]bool),
		audioBuf:           make(map[uint16]*audioPESBuf),
		unboundedAudio:     make(map[uint16]bool),
	}
}

// StartSession marks a new SRT connection as active. Output Continuity Counters,
// the continuous 90kHz timeline, and per-track audio end timestamps are preserved, while
// input-format-dependent state and per-session wait timers are reset.
func (s *tsShaper) StartSession() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.sessionActive = true
	clear(s.inCC)
	clear(s.hasInCC)
	clear(s.lastInPkt)
	clear(s.audioBuf)
	clear(s.unboundedAudio)
	clear(s.videoWaitSince)
	s.pat.abort()
	s.pmt.abort()

	s.resetSilenceLocked()
	s.lastVideoOrPCRWall = time.Time{}
	if s.hasRef {
		s.needRebase = true
		s.pendingResyncAll = true
		s.markAllResyncLocked(time.Time{})
	}
}

// EndSession marks the current SRT connection as disconnected so silence fill
// stops once the peer is gone.
func (s *tsShaper) EndSession() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.sessionActive = false
}

// Process shapes one SRT payload. Non-MPEG-TS data is returned unchanged.
// gap is the number of SRT packets skipped immediately before this payload.
// The returned slice may be nil if all packets in data were dropped while
// waiting for a clean keyframe or audio boundary.
func (s *tsShaper) Process(data []byte, gap uint64, now time.Time) []byte {
	if !isMPEGTS(data) {
		return data
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	return s.processLocked(data, gap, now)
}

// ProcessAndWrite shapes one SRT payload and writes it to w under the shaper's
// lock, guaranteeing that Process and Tick outputs reach w in exact CC/PTS
// order. For non-MPEG-TS payloads, w.Write completes before ProcessAndWrite
// returns, so callers may safely recycle data afterward.
func (s *tsShaper) ProcessAndWrite(w io.Writer, data []byte, gap uint64, now time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var shaped []byte
	if !isMPEGTS(data) {
		shaped = data
	} else {
		shaped = s.processLocked(data, gap, now)
	}
	if len(shaped) == 0 {
		return false, nil
	}
	return true, writeUDPChunks(w, shaped)
}

func (s *tsShaper) processLocked(data []byte, gap uint64, now time.Time) []byte {
	s.sessionActive = true
	if gap > 0 {
		s.markAllResyncLocked(now)
	}

	var out []byte
	for off := 0; off < len(data); off += tsPacketSize {
		var pkt [tsPacketSize]byte
		copy(pkt[:], data[off:off+tsPacketSize])
		out = s.processPacketLocked(&pkt, now, out)
	}
	return out
}

// Tick emits silent ADTS AAC-LC TS packets when real audio has stalled beyond
// the duration already covered by emitted real audio, preventing OBS Media
// Source's audio buffer from starving.
func (s *tsShaper) Tick(now time.Time) []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tickLocked(now)
}

// TickAndWrite runs Tick and writes any generated silence packets to w under
// the same lock as ProcessAndWrite so CC and PTS ordering is strictly preserved.
func (s *tsShaper) TickAndWrite(w io.Writer, now time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	silence := s.tickLocked(now)
	if len(silence) == 0 {
		return false, nil
	}
	return true, writeUDPChunks(w, silence)
}

func (s *tsShaper) markAllResyncLocked(now time.Time) {
	s.pat.abort()
	s.pmt.abort()
	for pid, info := range s.streams {
		switch info.kind {
		case streamVideo:
			s.waitVideoKeyframe[pid] = true
			if !now.IsZero() && s.videoWaitSince[pid].IsZero() {
				s.videoWaitSince[pid] = now
			}
			s.needTables = true
		case streamAudio:
			s.waitAudioSync[pid] = true
			delete(s.audioBuf, pid)
			delete(s.unboundedAudio, pid)
		}
	}
}

func (s *tsShaper) processPacketLocked(pkt *[tsPacketSize]byte, now time.Time, out []byte) []byte {
	// Drop packets flagged with Transport Error Indicator.
	if pkt[1]&0x80 != 0 {
		pid := packetPID(pkt)
		s.markPIDResyncLocked(pid, now)
		return out
	}

	pusi := pkt[1]&0x40 != 0
	pid := packetPID(pkt)
	afc := (pkt[3] >> 4) & 0x03
	cc := pkt[3] & 0x0F

	if pid == tsNullPID {
		return out
	}

	hasAF := afc == 2 || afc == 3
	hasPayload := afc == 1 || afc == 3

	payloadOff := 4
	var afLen int
	var afFlags byte
	if hasAF {
		afLen = int(pkt[4])
		if 5+afLen > tsPacketSize {
			return out
		}
		if afLen > 0 {
			afFlags = pkt[5]
		}
		payloadOff = 5 + afLen
	}
	if hasPayload && payloadOff >= tsPacketSize {
		return out
	}

	hasPCR := hasAF && afLen >= 7 && (afFlags&0x10 != 0)

	// Detect MPEG-TS level Continuity Counter gaps and duplicate packets.
	if hasPayload {
		if s.hasInCC[pid] {
			if cc == s.inCC[pid] {
				if *pkt == s.lastInPkt[pid] {
					// Exact duplicate packet (allowed by ISO 13818-1): drop so
					// we do not renumber it as a new packet.
					return out
				}
				// Same CC with different payload indicates a discontinuity (e.g. 16 lost packets).
				s.markPIDResyncLocked(pid, now)
			} else if cc != (s.inCC[pid]+1)&0x0F {
				s.markPIDResyncLocked(pid, now)
			}
		}
		s.inCC[pid] = cc
		s.hasInCC[pid] = true
		s.lastInPkt[pid] = *pkt
	}

	// Reassemble, CRC-validate, parse, and cache PAT / PMT (supports multi-packet sections).
	if pid == 0x0000 && hasPayload {
		if sec, ready := s.pat.push(*pkt, pkt[payloadOff:], pusi); ready {
			s.parsePATSectionLocked(sec)
		}
		s.renumberCCLocked(pkt, pid, true)
		return append(out, pkt[:]...)
	}
	if s.pmtPID != 0 && pid == s.pmtPID && hasPayload {
		if sec, ready := s.pmt.push(*pkt, pkt[payloadOff:], pusi); ready {
			s.parsePMTSectionLocked(sec)
		}
		s.renumberCCLocked(pkt, pid, true)
		return append(out, pkt[:]...)
	}

	info := s.streams[pid]

	// Handle video keyframe resynchronization after loss/reconnect.
	if info.kind == streamVideo && s.waitVideoKeyframe[pid] {
		rai := hasAF && afLen > 0 && (afFlags&0x40 != 0)
		isKF := rai
		if !isKF && pusi && hasPayload {
			isKF = isVideoKeyframeStart(info.streamType, pkt[payloadOff:])
		}
		timedOut := false
		if !isKF && pusi && hasPayload {
			waitSince := s.videoWaitSince[pid]
			if waitSince.IsZero() {
				s.videoWaitSince[pid] = now
			} else if now.Sub(waitSince) >= s.maxKeyframeWait {
				timedOut = true
			}
		}
		if !isKF && !timedOut {
			// Preserve PCR clock continuity as an adaptation-only packet even
			// while dropping damaged/non-keyframe video payload.
			if hasPCR {
				pcrPkt := s.buildPCROnlyPacketLocked(pid, pkt[6:12], now)
				out = append(out, pcrPkt[:]...)
			}
			return out
		}
		s.waitVideoKeyframe[pid] = false
		delete(s.videoWaitSince, pid)
		s.pendingResyncAll = false
		if s.needTables {
			out = s.emitCachedTablesLocked(out)
			s.needTables = false
		}
	}

	// Handle audio PES assembly and boundary resynchronization so truncated
	// audio PES packets are never forwarded to the downstream decoder.
	if info.kind == streamAudio {
		if !hasPayload {
			if hasPCR {
				pcrPkt := s.buildPCROnlyPacketLocked(pid, pkt[6:12], now)
				out = append(out, pcrPkt[:]...)
			}
			return out
		}
		return s.processAudioPacketLocked(pkt, pid, info, pusi, payloadOff, now, out)
	}

	if hasPCR {
		s.rewritePCRLocked(pkt, now)
	}

	// Rebase PES PTS/DTS if present (video and other non-audio streams).
	if pusi && hasPayload {
		payload := pkt[payloadOff:]
		if hasPESHeader(payload) {
			pts, hasPTS, dts, hasDTS := readPESTimeStamps(payload)
			if hasPTS {
				outPTS := s.rebaseTimestampLocked(pts, now)
				if info.kind == streamVideo {
					s.lastVideoOrPCRWall = now
				}
				writePESTimeStamp(payload[9:14], outPTS)
			}
			if hasDTS {
				outDTS := s.rebaseTimestampLocked(dts, now)
				writePESTimeStamp(payload[14:19], outDTS)
			}
		}
	}

	s.renumberCCLocked(pkt, pid, hasPayload)
	return append(out, pkt[:]...)
}

func (s *tsShaper) markPIDResyncLocked(pid uint16, now time.Time) {
	if pid == 0x0000 {
		s.pat.abort()
		return
	}
	if s.pmtPID != 0 && pid == s.pmtPID {
		s.pmt.abort()
		return
	}
	info, ok := s.streams[pid]
	if !ok {
		return
	}
	switch info.kind {
	case streamVideo:
		s.waitVideoKeyframe[pid] = true
		// Keep the original wait start time within a session so repeated
		// losses cannot reset the maxKeyframeWait failsafe indefinitely.
		if !now.IsZero() && s.videoWaitSince[pid].IsZero() {
			s.videoWaitSince[pid] = now
		}
		s.needTables = true
	case streamAudio:
		s.waitAudioSync[pid] = true
		delete(s.audioBuf, pid)
		delete(s.unboundedAudio, pid)
	}
}

func (s *tsShaper) renumberCCLocked(pkt *[tsPacketSize]byte, pid uint16, hasPayload bool) {
	if hasPayload {
		var next byte
		if s.hasOutCC[pid] {
			next = (s.outCC[pid] + 1) & 0x0F
		}
		s.outCC[pid] = next
		s.hasOutCC[pid] = true
		pkt[3] = (pkt[3] & 0xF0) | next
		return
	}
	if s.hasOutCC[pid] {
		pkt[3] = (pkt[3] & 0xF0) | s.outCC[pid]
	}
}

func isMPEGTS(data []byte) bool {
	if len(data) == 0 || len(data)%tsPacketSize != 0 {
		return false
	}
	for off := 0; off < len(data); off += tsPacketSize {
		if data[off] != tsSyncByte {
			return false
		}
	}
	return true
}

func packetPID(pkt *[tsPacketSize]byte) uint16 {
	return (uint16(pkt[1]&0x1F) << 8) | uint16(pkt[2])
}

// isVideoKeyframeStart inspects the PES payload of a PUSI=1 video packet for
// an H.264 or H.265 random-access keyframe start.
//
// Low-latency heuristic note: only the first TS packet of the PES is inspected.
// Parameter sets alone (SPS/VPS) are accepted when no non-random-access slice
// appears in that same packet, so a stream that places SPS in the first TS
// packet and a non-IDR slice in the next TS packet may still be treated as a
// keyframe start.
func isVideoKeyframeStart(streamType byte, pesPayload []byte) bool {
	if !hasPESHeader(pesPayload) {
		return false
	}
	esOff := 9 + int(pesPayload[8])
	if esOff >= len(pesPayload) {
		return false
	}
	es := pesPayload[esOff:]

	hasParamSet := false
	hasNonKeyframeSlice := false

	for i := 0; i+3 < len(es); i++ {
		var nalOff int
		if es[i] == 0x00 && es[i+1] == 0x00 && es[i+2] == 0x01 {
			nalOff = i + 3
		} else if i+4 < len(es) && es[i] == 0x00 && es[i+1] == 0x00 && es[i+2] == 0x00 && es[i+3] == 0x01 {
			nalOff = i + 4
		} else {
			continue
		}
		if nalOff >= len(es) {
			break
		}
		switch streamType {
		case streamTypeH264:
			nalType := es[nalOff] & 0x1F
			switch nalType {
			case 5: // IDR slice
				return true
			case 7: // SPS
				hasParamSet = true
			case 1: // non-IDR slice
				hasNonKeyframeSlice = true
			}
		case streamTypeH265:
			nalType := (es[nalOff] >> 1) & 0x3F
			switch {
			case nalType == 19 || nalType == 20 || nalType == 21: // IDR_W_RADL / IDR_N_LP / CRA
				return true
			case nalType == 32 || nalType == 33: // VPS / SPS
				hasParamSet = true
			case nalType <= 15: // non-IRAP VCL slice
				hasNonKeyframeSlice = true
			}
		}
		i = nalOff
	}
	return hasParamSet && !hasNonKeyframeSlice
}
