package main

import (
	"bytes"
	"os/exec"
	"sync"
	"testing"
	"time"
)

func writeMPEG2CRC32(sec []byte) {
	crc := mpeg2CRC32(sec[:len(sec)-4])
	n := len(sec)
	sec[n-4] = byte(crc >> 24)
	sec[n-3] = byte(crc >> 16)
	sec[n-2] = byte(crc >> 8)
	sec[n-1] = byte(crc)
}

// makePAT builds a minimal 188-byte PAT pointing program 1 to pmtPID.
func makePAT(pmtPID uint16, cc byte) []byte {
	pkt := make([]byte, tsPacketSize)
	for i := range pkt {
		pkt[i] = 0xFF
	}
	pkt[0] = tsSyncByte
	pkt[1] = 0x40 // PUSI=1, PID=0
	pkt[2] = 0x00
	pkt[3] = 0x10 | (cc & 0x0F)
	pkt[4] = 0x00 // pointer_field
	secLen := 9 + 4
	sec := pkt[5 : 5+3+secLen]
	sec[0] = 0x00 // table_id
	sec[1] = 0xB0 | byte((secLen>>8)&0x0F)
	sec[2] = byte(secLen)
	sec[3], sec[4] = 0x00, 0x01
	sec[5] = 0xC1
	sec[6], sec[7] = 0x00, 0x00
	sec[8], sec[9] = 0x00, 0x01
	sec[10] = 0xE0 | byte((pmtPID>>8)&0x1F)
	sec[11] = byte(pmtPID)
	writeMPEG2CRC32(sec)
	return pkt
}

// makePMT builds a minimal 188-byte PMT with one video ES and optional audio ES (audioPID == 0 omits audio).
func makePMT(pmtPID, pcrPID, videoPID uint16, videoType byte, audioPID uint16, audioType byte, cc byte) []byte {
	pkt := make([]byte, tsPacketSize)
	for i := range pkt {
		pkt[i] = 0xFF
	}
	pkt[0] = tsSyncByte
	pkt[1] = 0x40 | byte((pmtPID>>8)&0x1F)
	pkt[2] = byte(pmtPID)
	pkt[3] = 0x10 | (cc & 0x0F)
	pkt[4] = 0x00 // pointer_field

	esBytes := 5
	if audioPID != 0 {
		esBytes += 5
	}
	secLen := 9 + esBytes + 4
	sec := pkt[5 : 5+3+secLen]
	sec[0] = 0x02 // table_id PMT
	sec[1] = 0xB0 | byte((secLen>>8)&0x0F)
	sec[2] = byte(secLen)
	sec[3], sec[4] = 0x00, 0x01
	sec[5] = 0xC1
	sec[6], sec[7] = 0x00, 0x00
	sec[8] = 0xE0 | byte((pcrPID>>8)&0x1F)
	sec[9] = byte(pcrPID)
	sec[10], sec[11] = 0xF0, 0x00

	// Video ES
	sec[12] = videoType
	sec[13] = 0xE0 | byte((videoPID>>8)&0x1F)
	sec[14] = byte(videoPID)
	sec[15], sec[16] = 0xF0, 0x00
	if audioPID != 0 {
		sec[17] = audioType
		sec[18] = 0xE0 | byte((audioPID>>8)&0x1F)
		sec[19] = byte(audioPID)
		sec[20], sec[21] = 0xF0, 0x00
	}
	writeMPEG2CRC32(sec)
	return pkt
}

// makeVideoPacket builds a 188-byte video TS packet with optional PUSI, PTS, DTS, PCR, RAI, and ES payload.
func makeVideoPacket(pid uint16, cc byte, pusi bool, rai bool, hasPCR bool, pcrBase uint64, pts uint64, es []byte) []byte {
	return makeVideoPacketWithDTS(pid, cc, pusi, rai, hasPCR, pcrBase, pts, 0, false, es)
}

func makeVideoPacketWithDTS(pid uint16, cc byte, pusi bool, rai bool, hasPCR bool, pcrBase uint64, pts, dts uint64, hasDTS bool, es []byte) []byte {
	pkt := make([]byte, tsPacketSize)
	pkt[0] = tsSyncByte
	pkt[1] = byte((pid >> 8) & 0x1F)
	if pusi {
		pkt[1] |= 0x40
	}
	pkt[2] = byte(pid)

	var payload []byte
	if pusi {
		hdrLen := 14
		if hasDTS {
			hdrLen = 19
		}
		pes := make([]byte, hdrLen+len(es))
		pes[0], pes[1], pes[2], pes[3] = 0x00, 0x00, 0x01, 0xE0
		pes[6] = 0x80
		if hasDTS {
			pes[7] = 0xC0 // PTS + DTS
			pes[8] = 0x0A
			pes[9] = 0x31
			writePESTimeStamp(pes[9:14], pts)
			pes[14] = 0x11
			writePESTimeStamp(pes[14:19], dts)
		} else {
			pes[7] = 0x80 // PTS only
			pes[8] = 0x05
			pes[9] = 0x21
			writePESTimeStamp(pes[9:14], pts)
		}
		copy(pes[hdrLen:], es)
		payload = pes
	} else {
		payload = es
	}

	if hasPCR || rai {
		pkt[3] = 0x30 | (cc & 0x0F)
		afLen := 1
		if hasPCR {
			afLen = 7
		}
		pkt[4] = byte(afLen)
		var flags byte
		if rai {
			flags |= 0x40
		}
		if hasPCR {
			flags |= 0x10
		}
		pkt[5] = flags
		if hasPCR {
			writePCRBase(pkt[6:12], pcrBase)
		}
		copy(pkt[5+afLen:], payload)
	} else {
		pkt[3] = 0x10 | (cc & 0x0F)
		copy(pkt[4:], payload)
	}
	return pkt
}

// makeADTSFrame builds one valid ADTS AAC-LC silent frame (11 bytes mono / 13 bytes stereo).
func makeADTSFrame(srIdx, chCfg byte) []byte {
	raw := aacLCSilenceStereo
	if chCfg == 1 {
		raw = aacLCSilenceMono
	}
	frameLen := 7 + len(raw)
	frame := make([]byte, frameLen)
	frame[0] = 0xFF
	frame[1] = 0xF1
	frame[2] = (1 << 6) | (srIdx << 2) | ((chCfg >> 2) & 0x01)
	frame[3] = ((chCfg & 0x03) << 6) | byte((frameLen>>11)&0x03)
	frame[4] = byte((frameLen >> 3) & 0xFF)
	frame[5] = byte(((frameLen & 0x07) << 5) | 0x1F)
	frame[6] = 0xFC
	copy(frame[7:], raw)
	return frame
}

// makeADTSAudioPES packs frameCount ADTS frames into a properly length-prefixed
// audio PES and packetizes it into one or more 188-byte TS packets starting at cc.
func makeADTSAudioPES(pid uint16, startCC byte, pts uint64, srIdx, chCfg byte, frameCount int) []byte {
	var es []byte
	for i := 0; i < frameCount; i++ {
		es = append(es, makeADTSFrame(srIdx, chCfg)...)
	}
	pesPayloadLen := 8 + len(es) // 3 bytes PES flags+len + 5 bytes PTS + ES
	pes := make([]byte, 14+len(es))
	pes[0], pes[1], pes[2], pes[3] = 0x00, 0x00, 0x01, 0xC0
	pes[4] = byte(pesPayloadLen >> 8)
	pes[5] = byte(pesPayloadLen)
	pes[6] = 0x80
	pes[7] = 0x80
	pes[8] = 0x05
	pes[9] = 0x21
	writePESTimeStamp(pes[9:14], pts)
	copy(pes[14:], es)

	var out []byte
	cc := startCC
	for off := 0; off < len(pes); {
		pkt := make([]byte, tsPacketSize)
		pkt[0] = tsSyncByte
		pkt[1] = byte((pid >> 8) & 0x1F)
		if off == 0 {
			pkt[1] |= 0x40 // PUSI=1
		}
		pkt[2] = byte(pid)
		rem := len(pes) - off
		if rem >= tsPacketSize-4 {
			pkt[3] = 0x10 | (cc & 0x0F)
			copy(pkt[4:], pes[off:off+tsPacketSize-4])
			off += tsPacketSize - 4
		} else {
			// Stuffing in adaptation field so PES ends cleanly on packet boundary.
			pkt[3] = 0x30 | (cc & 0x0F)
			stuffing := tsPacketSize - 4 - rem
			afLen := stuffing - 1
			pkt[4] = byte(afLen)
			if afLen > 0 {
				pkt[5] = 0x00
				for i := 6; i < 5+afLen; i++ {
					pkt[i] = 0xFF
				}
			}
			copy(pkt[5+afLen:], pes[off:])
			off += rem
		}
		cc = (cc + 1) & 0x0F
		out = append(out, pkt...)
	}
	return out
}

// makeADTSAudioPacket builds a single-frame 188-byte audio TS packet with valid PES_packet_length.
func makeADTSAudioPacket(pid uint16, cc byte, pusi bool, pts uint64, srIdx byte, chCfg byte) []byte {
	if !pusi {
		pkt := make([]byte, tsPacketSize)
		pkt[0] = tsSyncByte
		pkt[1] = byte((pid >> 8) & 0x1F)
		pkt[2] = byte(pid)
		pkt[3] = 0x10 | (cc & 0x0F)
		return pkt
	}
	return makeADTSAudioPES(pid, cc, pts, srIdx, chCfg, 1)
}

func extractPacketPTS(pkt []byte) (uint64, bool) {
	if pkt[1]&0x40 == 0 {
		return 0, false
	}
	afc := (pkt[3] >> 4) & 0x03
	off := 4
	if afc == 3 {
		off = 5 + int(pkt[4])
	} else if afc != 1 {
		return 0, false
	}
	if off >= len(pkt) || !hasPESHeader(pkt[off:]) {
		return 0, false
	}
	pts, hasPTS, _, _ := readPESTimeStamps(pkt[off:])
	return pts, hasPTS
}

func extractPacketDTS(pkt []byte) (uint64, bool) {
	if pkt[1]&0x40 == 0 {
		return 0, false
	}
	afc := (pkt[3] >> 4) & 0x03
	off := 4
	if afc == 3 {
		off = 5 + int(pkt[4])
	} else if afc != 1 {
		return 0, false
	}
	if off >= len(pkt) || !hasPESHeader(pkt[off:]) {
		return 0, false
	}
	_, _, dts, hasDTS := readPESTimeStamps(pkt[off:])
	return dts, hasDTS
}

func extractPacketPCR(pkt []byte) (uint64, bool) {
	afc := (pkt[3] >> 4) & 0x03
	if afc != 2 && afc != 3 {
		return 0, false
	}
	if pkt[4] < 7 || pkt[5]&0x10 == 0 {
		return 0, false
	}
	return readPCRBase(pkt[6:12]), true
}

func TestTSShaperPassthroughNonMPEGTS(t *testing.T) {
	s := newTSShaper()
	raw := []byte("not mpeg-ts data at all")
	got := s.Process(raw, 2, time.Now())
	if !bytes.Equal(got, raw) {
		t.Fatalf("non-MPEG-TS data was modified: got %q, want %q", got, raw)
	}

	buf := make([]byte, tsPacketSize)
	buf[0] = 0x00
	got = s.Process(buf, 0, time.Now())
	if !bytes.Equal(got, buf) {
		t.Fatal("188-byte non-TS payload was modified")
	}
}

// P0: A normal multi-frame ADTS PES (e.g., 17 frames = ~363ms at 48kHz) must
// never trigger spurious silence while real audio still covers the wall clock,
// and when real audio actually stalls afterward, silence must start at the
// exact next frame PTS after the last real frame.
func TestTSShaperMultiFrameADTSPESNoSpuriousSilence(t *testing.T) {
	const (
		pmtPID   = 0x1000
		videoPID = 0x0100
		audioPID = 0x0101
	)
	s := newTSShaper()
	t0 := time.Unix(1000, 0)
	s.StartSession()

	const (
		startPTS   = uint64(126000)
		frameCount = 17 // 17 * 1024 / 48000 = 362.67ms, 17 * 1920 = 32640 ticks
	)
	initData := append(makePAT(pmtPID, 0), makePMT(pmtPID, videoPID, videoPID, streamTypeH264, audioPID, streamTypeADTSAAC, 0)...)
	initData = append(initData, makeADTSAudioPES(audioPID, 0, startPTS, 3, 2, frameCount)...)

	out := s.Process(initData, 0, t0)
	if len(out) <= 2*tsPacketSize {
		t.Fatalf("expected PAT + PMT + multi-packet audio PES, got %d bytes", len(out))
	}

	// Tick every 20ms for 460ms (362.67ms covered + 120ms trigger = 482.67ms).
	// No silence must be emitted during this entire window.
	for ms := 20; ms <= 460; ms += 20 {
		if sil := s.Tick(t0.Add(time.Duration(ms) * time.Millisecond)); len(sil) != 0 {
			t.Fatalf("spurious silence emitted at +%dms (%d bytes) while 17-frame PES still covers playback", ms, len(sil))
		}
	}

	// After 520ms (362.67ms covered + ~157ms stall > 120ms trigger), silence should begin
	// at exact next-frame PTS = 126000 + 17 * 1920 = 158640.
	sil := s.Tick(t0.Add(520 * time.Millisecond))
	if len(sil) == 0 {
		t.Fatal("expected silence after stall beyond covered duration + trigger")
	}
	firstSilPTS, ok := extractPacketPTS(sil[:tsPacketSize])
	wantPTS := startPTS + frameCount*1920
	if !ok || firstSilPTS != wantPTS {
		t.Fatalf("first silence PTS = %d (ok=%v), want %d", firstSilPTS, ok, wantPTS)
	}
}

// P0: After 3 seconds of silence fill, a late audio packet from 3 seconds ago
// must be dropped without rebasing the shared tsOffset or shifting video PTS.
func TestTSShaperStaleAudioAfterLongSilenceDoesNotRebaseTimeline(t *testing.T) {
	const (
		pmtPID   = 0x1000
		videoPID = 0x0100
		audioPID = 0x0101
	)
	s := newTSShaper()
	t0 := time.Unix(2000, 0)
	s.StartSession()

	initData := append(makePAT(pmtPID, 0), makePMT(pmtPID, videoPID, videoPID, streamTypeH264, audioPID, streamTypeADTSAAC, 0)...)
	initData = append(initData, makeVideoPacket(videoPID, 0, true, true, true, 900000, 900000, []byte{0x00, 0x00, 0x01, 0x65})...)
	initData = append(initData, makeADTSAudioPacket(audioPID, 0, true, 900000, 3, 2)...)
	s.Process(initData, 0, t0)

	// Stall audio for 3 seconds, driving Tick every 20ms so silence advances ~3s.
	cur := t0
	var emittedSilence int
	for i := 0; i < 150; i++ {
		cur = cur.Add(20 * time.Millisecond)
		if sil := s.Tick(cur); len(sil) > 0 {
			emittedSilence += len(sil) / tsPacketSize
		}
	}
	if emittedSilence < 100 {
		t.Fatalf("expected ~3s of silence frames, got %d", emittedSilence)
	}

	// Now a stale audio packet from 3 seconds ago (PTS = 900000 + 1920) arrives.
	// Diff vs lastOutTS is < -2s, which MUST NOT trigger a rebase.
	staleAudio := makeADTSAudioPacket(audioPID, 1, true, 901920, 3, 2)
	if got := s.Process(staleAudio, 0, cur); len(got) != 0 {
		t.Fatalf("stale 3s-old audio packet was not dropped (%d bytes)", len(got))
	}

	// Verify the next normal video packet (at 900000 + 3s = 1170000) still has
	// tsOffset == 0 (its PTS is unchanged).
	vid := makeVideoPacket(videoPID, 1, true, true, true, 1170000, 1170000, []byte{0x00, 0x00, 0x01, 0x65})
	out := s.Process(vid, 0, cur)
	if len(out) != tsPacketSize {
		t.Fatalf("video output = %d bytes, want %d", len(out), tsPacketSize)
	}
	gotPTS, ok := extractPacketPTS(out)
	if !ok || gotPTS != 1170000 {
		t.Fatalf("video PTS shifted to %d (ok=%v), want unchanged 1170000", gotPTS, ok)
	}
}

// P0: Concurrent ProcessAndWrite and TickAndWrite calls must serialize output
// so packets written to the downstream sink always have strictly consecutive CCs.
func TestTSShaperConcurrentProcessAndTickPreservesCCOrder(t *testing.T) {
	const (
		pmtPID   = 0x1000
		videoPID = 0x0100
		audioPID = 0x0101
	)
	s := newTSShaper()
	s.silenceTrigger = 20 * time.Millisecond
	s.StartSession()

	var sinkMu sync.Mutex
	var recorded [][]byte
	sink := funcWriter(func(p []byte) (int, error) {
		cp := append([]byte(nil), p...)
		sinkMu.Lock()
		recorded = append(recorded, cp)
		sinkMu.Unlock()
		return len(p), nil
	})

	base := time.Unix(3000, 0)
	initData := append(makePAT(pmtPID, 0), makePMT(pmtPID, videoPID, videoPID, streamTypeH264, audioPID, streamTypeADTSAAC, 0)...)
	initData = append(initData, makeADTSAudioPacket(audioPID, 0, true, 90000, 3, 2)...)
	if _, err := s.ProcessAndWrite(sink, initData, 0, base); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	wg.Add(2)

	// Goroutine 1: periodic ticks advancing time so silence frames are emitted.
	go func() {
		defer wg.Done()
		for i := 1; i <= 80; i++ {
			now := base.Add(time.Duration(i*15) * time.Millisecond)
			_, _ = s.TickAndWrite(sink, now)
		}
	}()

	// Goroutine 2: periodic real audio packets arriving concurrently.
	go func() {
		defer wg.Done()
		cc := byte(1)
		for i := 1; i <= 40; i++ {
			now := base.Add(time.Duration(i*30) * time.Millisecond)
			pts := uint64(90000 + i*30*90)
			pkt := makeADTSAudioPacket(audioPID, cc, true, pts, 3, 2)
			cc = (cc + 1) & 0x0F
			_, _ = s.ProcessAndWrite(sink, pkt, 0, now)
		}
	}()

	wg.Wait()

	// Verify that every audio packet written to sink has strictly consecutive CC.
	hasPrev := false
	var prevCC byte
	audioCount := 0
	for _, chunk := range recorded {
		for off := 0; off+tsPacketSize <= len(chunk); off += tsPacketSize {
			pkt := chunk[off : off+tsPacketSize]
			pid := (uint16(pkt[1]&0x1F) << 8) | uint16(pkt[2])
			if pid != audioPID {
				continue
			}
			cc := pkt[3] & 0x0F
			if hasPrev && cc != (prevCC+1)&0x0F {
				t.Fatalf("audio CC out of order at packet %d: got %d after %d", audioCount, cc, prevCC)
			}
			prevCC = cc
			hasPrev = true
			audioCount++
		}
	}
	if audioCount < 10 {
		t.Fatalf("expected many audio packets written, got %d", audioCount)
	}
}

// P1: A multi-packet audio PES truncated mid-PES by packet loss must be
// completely discarded without forwarding partial packets.
func TestTSShaperMultiPacketAudioPESTruncatedByLoss(t *testing.T) {
	const (
		pmtPID   = 0x1000
		videoPID = 0x0100
		audioPID = 0x0101
	)
	s := newTSShaper()
	now := time.Unix(4000, 0)
	s.StartSession()

	initData := append(makePAT(pmtPID, 0), makePMT(pmtPID, videoPID, videoPID, streamTypeH264, audioPID, streamTypeADTSAAC, 0)...)
	s.Process(initData, 0, now)

	// Build a 20-frame ADTS PES (20 * 13 = 260 bytes + 14B PES hdr = 274B -> 2 TS packets).
	multiPES := makeADTSAudioPES(audioPID, 0, 90000, 3, 2, 20)
	if len(multiPES) != 2*tsPacketSize {
		t.Fatalf("expected 2-packet audio PES, got %d packets", len(multiPES)/tsPacketSize)
	}

	// Send only the first TS packet (incomplete PES) -> must buffer and emit nothing.
	if out := s.Process(multiPES[:tsPacketSize], 0, now); len(out) != 0 {
		t.Fatalf("incomplete multi-packet audio PES emitted %d bytes", len(out))
	}

	// Second packet is lost (gap=1), followed by a fresh complete audio PES.
	nextPES := makeADTSAudioPES(audioPID, 3, 128400, 3, 2, 1)
	out := s.Process(nextPES, 1, now.Add(50*time.Millisecond))
	if len(out) != tsPacketSize {
		t.Fatalf("expected only the clean replacement audio PES (1 packet), got %d bytes", len(out))
	}
	pts, ok := extractPacketPTS(out)
	if !ok || pts != 128400 {
		t.Fatalf("recovered audio PTS = %d (ok=%v), want 128400", pts, ok)
	}
}

// P1: While waiting for a video keyframe after loss, PCR carried on the video
// PID must still be emitted as adaptation-only packets so clock continuity holds.
func TestTSShaperPreservesPCRDuringKeyframeWait(t *testing.T) {
	const (
		pmtPID   = 0x1000
		videoPID = 0x0100
		audioPID = 0x0101
	)
	s := newTSShaper()
	now := time.Unix(5000, 0)
	s.StartSession()

	initData := append(makePAT(pmtPID, 0), makePMT(pmtPID, videoPID, videoPID, streamTypeH264, audioPID, streamTypeADTSAAC, 0)...)
	initData = append(initData, makeVideoPacket(videoPID, 0, true, true, true, 90000, 90000, []byte{0x00, 0x00, 0x01, 0x65})...)
	s.Process(initData, 0, now)

	// Simulate loss, then a non-keyframe video packet that carries PCR=94500.
	nonKFWithPCR := makeVideoPacket(videoPID, 5, true, false, true, 94500, 94500, []byte{0x00, 0x00, 0x01, 0x41, 0x9A})
	out := s.Process(nonKFWithPCR, 2, now.Add(50*time.Millisecond))
	if len(out) != tsPacketSize {
		t.Fatalf("expected 1 adaptation-only PCR packet during keyframe wait, got %d bytes", len(out))
	}
	if afc := (out[3] >> 4) & 0x03; afc != 2 {
		t.Fatalf("PCR-only packet AFC = %d, want 2 (adaptation only)", afc)
	}
	if pcr, ok := extractPacketPCR(out); !ok || pcr != 94500 {
		t.Fatalf("emitted PCR = %d (ok=%v), want 94500", pcr, ok)
	}
	// Adaptation-only packet must not increment output CC (previous video CC was 0).
	if cc := out[3] & 0x0F; cc != 0 {
		t.Fatalf("adaptation-only PCR packet CC = %d, want 0", cc)
	}
}

// P1: Reconnecting with a changed video PID and no audio (or LATM audio) must
// clear stale AAC state (no stale silence) and wait for a keyframe on the new video PID.
func TestTSShaperReconnectWithPIDAndCodecChange(t *testing.T) {
	const (
		pmtPID      = 0x1000
		oldVideoPID = 0x0100
		oldAudioPID = 0x0101
		newVideoPID = 0x0200
	)
	s := newTSShaper()
	t0 := time.Unix(6000, 0)

	// Session 1: H.264 on 0x0100 + ADTS AAC on 0x0101.
	s.StartSession()
	s1 := append(makePAT(pmtPID, 0), makePMT(pmtPID, oldVideoPID, oldVideoPID, streamTypeH264, oldAudioPID, streamTypeADTSAAC, 0)...)
	s1 = append(s1, makeVideoPacket(oldVideoPID, 0, true, true, true, 90000, 90000, []byte{0x00, 0x00, 0x01, 0x65})...)
	s1 = append(s1, makeADTSAudioPacket(oldAudioPID, 0, true, 90000, 3, 2)...)
	s.Process(s1, 0, t0)
	s.EndSession()

	// Session 2: Video-only on new PID 0x0200 (no audio).
	t1 := t0.Add(time.Second)
	s.StartSession()
	s2 := append(makePAT(pmtPID, 0), makePMT(pmtPID, newVideoPID, newVideoPID, streamTypeH264, 0, 0, 0)...)
	// First video packet on new PID is a non-keyframe -> must be dropped.
	s2 = append(s2, makeVideoPacket(newVideoPID, 0, true, false, false, 0, 1000, []byte{0x00, 0x00, 0x01, 0x41})...)
	out := s.Process(s2, 0, t1)
	if len(out) != 2*tsPacketSize { // only PAT + PMT
		t.Fatalf("expected non-keyframe on new video PID to be dropped, got %d packets", len(out)/tsPacketSize)
	}

	// Tick must not emit stale AAC silence for the old audio PID.
	if sil := s.Tick(t1.Add(500 * time.Millisecond)); len(sil) != 0 {
		t.Fatalf("stale AAC silence emitted after video-only reconnect (%d bytes)", len(sil))
	}

	// Keyframe on new video PID resumes output.
	kf := makeVideoPacket(newVideoPID, 1, true, false, true, 4000, 4000, []byte{0x00, 0x00, 0x01, 0x65})
	out = s.Process(kf, 0, t1.Add(33*time.Millisecond))
	// Cached PAT + PMT + Video keyframe = 3 packets.
	if len(out) != 3*tsPacketSize {
		t.Fatalf("expected PAT+PMT+keyframe on new video PID (3 packets), got %d", len(out)/tsPacketSize)
	}
}

// P1: Exact duplicate CC packets must be dropped rather than renumbered;
// same-CC packets with different payloads must be treated as a discontinuity.
func TestTSShaperDuplicateCCPacketHandling(t *testing.T) {
	const (
		pmtPID   = 0x1000
		videoPID = 0x0100
		audioPID = 0x0101
	)
	s := newTSShaper()
	now := time.Unix(7000, 0)
	s.StartSession()

	initData := append(makePAT(pmtPID, 0), makePMT(pmtPID, videoPID, videoPID, streamTypeH264, audioPID, streamTypeADTSAAC, 0)...)
	v0 := makeVideoPacket(videoPID, 0, true, true, true, 90000, 90000, []byte{0x00, 0x00, 0x01, 0x65})
	initData = append(initData, v0...)
	s.Process(initData, 0, now)

	// Exact duplicate of v0 (same CC=0, identical bytes) -> must be silently dropped.
	if out := s.Process(v0, 0, now.Add(5*time.Millisecond)); len(out) != 0 {
		t.Fatalf("exact duplicate CC packet was forwarded (%d bytes)", len(out))
	}

	// Different packet with same CC=0 -> discontinuity (video enters keyframe wait, non-KF dropped).
	diffNonKF := makeVideoPacket(videoPID, 0, true, false, false, 0, 93000, []byte{0x00, 0x00, 0x01, 0x41})
	if out := s.Process(diffNonKF, 0, now.Add(33*time.Millisecond)); len(out) != 0 {
		t.Fatalf("different payload with duplicate CC did not trigger resync (%d bytes)", len(out))
	}
}

// P1: 33-bit timestamp wraparound and B-frame video (PTS > DTS) must pass
// smoothly without spurious rebasing.
func TestTSShaperWraparoundAndBFrames(t *testing.T) {
	const (
		pmtPID   = 0x1000
		videoPID = 0x0100
	)
	s := newTSShaper()
	now := time.Unix(8000, 0)
	s.StartSession()

	initData := append(makePAT(pmtPID, 0), makePMT(pmtPID, videoPID, videoPID, streamTypeH264, 0, 0, 0)...)
	s.Process(initData, 0, now)

	// Frame 1 just before 33-bit wrap: DTS = MAX - 1000, PTS = (DTS + 6000) & mask (wrapped!).
	dts1 := tsTimestampMask - 1000
	pts1 := (dts1 + 6000) & tsTimestampMask
	p1 := makeVideoPacketWithDTS(videoPID, 0, true, true, true, dts1, pts1, dts1, true, []byte{0x00, 0x00, 0x01, 0x65})
	out1 := s.Process(p1, 0, now)

	// Frame 2 after wrap: DTS = (dts1 + 3000) & mask, PTS = (dts1 + 3000) & mask.
	dts2 := (dts1 + 3000) & tsTimestampMask
	pts2 := dts2
	p2 := makeVideoPacketWithDTS(videoPID, 1, true, false, false, 0, pts2, dts2, true, []byte{0x00, 0x00, 0x01, 0x41})
	out2 := s.Process(p2, 0, now.Add(33*time.Millisecond))

	gotPTS1, _ := extractPacketPTS(out1)
	gotDTS1, _ := extractPacketDTS(out1)
	gotPTS2, _ := extractPacketPTS(out2)
	gotDTS2, _ := extractPacketDTS(out2)

	if gotPTS1 != pts1 || gotDTS1 != dts1 || gotPTS2 != pts2 || gotDTS2 != dts2 {
		t.Fatalf("unexpected rebase across wraparound/B-frames: got (%d/%d, %d/%d), want (%d/%d, %d/%d)",
			gotPTS1, gotDTS1, gotPTS2, gotDTS2, pts1, dts1, pts2, dts2)
	}
}

// P1: Repeated losses while waiting for a keyframe must not reset the
// maxKeyframeWait failsafe timer.
func TestTSShaperRepeatedLossDoesNotResetKeyframeTimeout(t *testing.T) {
	const (
		pmtPID   = 0x1000
		videoPID = 0x0100
	)
	s := newTSShaper()
	s.maxKeyframeWait = 200 * time.Millisecond
	t0 := time.Unix(9000, 0)
	s.StartSession()

	initData := append(makePAT(pmtPID, 0), makePMT(pmtPID, videoPID, videoPID, streamTypeH264, 0, 0, 0)...)
	initData = append(initData, makeVideoPacket(videoPID, 0, true, true, true, 90000, 90000, []byte{0x00, 0x00, 0x01, 0x65})...)
	s.Process(initData, 0, t0)

	// Repeated non-keyframes with gap=1 every 80ms; at +240ms (> 200ms) the failsafe must trigger.
	var resumed bool
	for step := 1; step <= 4; step++ {
		now := t0.Add(time.Duration(step*80) * time.Millisecond)
		nonKF := makeVideoPacket(videoPID, byte(step*3), true, false, false, 0, uint64(90000+step*7200), []byte{0x00, 0x00, 0x01, 0x41})
		out := s.Process(nonKF, 1, now)
		if len(out) > 0 {
			resumed = true
			break
		}
	}
	if !resumed {
		t.Fatal("maxKeyframeWait failsafe never triggered under repeated packet loss")
	}
}

// Regression 1: Short reconnect (100ms) after a 17-frame (363ms) ADTS PES must
// rebase at or past the end of the emitted real audio (158640), never backwards.
func TestTSShaperShortReconnectAfterMultiFrameADTSNoAudioPTSReversal(t *testing.T) {
	const (
		pmtPID   = 0x1000
		videoPID = 0x0100
		audioPID = 0x0101
	)
	s := newTSShaper()
	t0 := time.Unix(10000, 0)

	s.StartSession()
	s1 := append(makePAT(pmtPID, 0), makePMT(pmtPID, videoPID, videoPID, streamTypeH264, audioPID, streamTypeADTSAAC, 0)...)
	// 17 ADTS frames at 48kHz stereo: start=126000, last=156720, next=158640.
	s1 = append(s1, makeADTSAudioPES(audioPID, 0, 126000, 3, 2, 17)...)
	s.Process(s1, 0, t0)
	s.EndSession()

	// Reconnect just 100ms later with sender timestamps reset to 0.
	t1 := t0.Add(100 * time.Millisecond)
	s.StartSession()
	s2 := makeVideoPacket(videoPID, 0, true, true, true, 0, 0, []byte{0x00, 0x00, 0x01, 0x65})
	s2 = append(s2, makeADTSAudioPES(audioPID, 0, 1800, 3, 2, 1)...)
	out := s.Process(s2, 0, t1)

	var gotVideoPTS, gotAudioPTS uint64
	var hasV, hasA bool
	for off := 0; off+tsPacketSize <= len(out); off += tsPacketSize {
		pkt := out[off : off+tsPacketSize]
		pid := (uint16(pkt[1]&0x1F) << 8) | uint16(pkt[2])
		if pid == videoPID {
			gotVideoPTS, hasV = extractPacketPTS(pkt)
		} else if pid == audioPID {
			gotAudioPTS, hasA = extractPacketPTS(pkt)
		}
	}
	if !hasV || !hasA {
		t.Fatalf("missing rebased PTS: hasV=%v hasA=%v", hasV, hasA)
	}
	const wantMinAudioPTS = uint64(126000 + 17*1920) // 158640
	if tsDiff(gotAudioPTS, wantMinAudioPTS) < 0 {
		t.Fatalf("rebased audio PTS %d went backwards before previous audio end %d", gotAudioPTS, wantMinAudioPTS)
	}
	if avDiff := tsDiff(gotAudioPTS, gotVideoPTS); avDiff != 1800 {
		t.Fatalf("A/V PTS delta after short reconnect = %d, want 1800", avDiff)
	}
}

// Regression 2: If upstream resets its audio clock to 0 while keeping the SRT
// connection open after silence fill, consecutive advancing audio PES packets
// must be recognized as a clock reset and recover instead of dropping forever.
func TestTSShaperAudioClockResetAfterSilenceRecovers(t *testing.T) {
	const (
		pmtPID   = 0x1000
		videoPID = 0x0100
		audioPID = 0x0101
	)
	s := newTSShaper()
	t0 := time.Unix(11000, 0)
	s.StartSession()

	const initialPTS = uint64(100 * tsClockHz) // 100s
	initData := append(makePAT(pmtPID, 0), makePMT(pmtPID, videoPID, videoPID, streamTypeH264, audioPID, streamTypeADTSAAC, 0)...)
	initData = append(initData, makeADTSAudioPacket(audioPID, 0, true, initialPTS, 3, 2)...)
	s.Process(initData, 0, t0)

	// Stall 200ms and emit silence.
	cur := t0.Add(200 * time.Millisecond)
	sil := s.Tick(cur)
	if len(sil) == 0 {
		t.Fatal("expected silence emission after 200ms stall")
	}
	lastSilPTS, _ := extractPacketPTS(sil[len(sil)-tsPacketSize:])

	// Sender clock resets to 0 on the same SRT connection and sends 500 normal frames.
	recovered := 0
	prevOutPTS := lastSilPTS
	cc := byte(1)
	for i := 0; i < 500; i++ {
		cur = cur.Add(21 * time.Millisecond)
		inPTS := uint64(i) * 1920
		pkt := makeADTSAudioPacket(audioPID, cc, true, inPTS, 3, 2)
		cc = (cc + 1) & 0x0F
		out := s.Process(pkt, 0, cur)
		if len(out) > 0 {
			pts, ok := extractPacketPTS(out[:tsPacketSize])
			if !ok {
				t.Fatalf("recovered audio packet %d missing PTS", i)
			}
			if tsDiff(pts, prevOutPTS) <= 0 {
				t.Fatalf("recovered audio PTS %d went backwards vs %d at frame %d", pts, prevOutPTS, i)
			}
			prevOutPTS = pts
			recovered++
		}
	}
	if recovered < 490 {
		t.Fatalf("recovered only %d / 500 audio frames after clock reset", recovered)
	}
}

// Regression 3: A keyframe wait started before disconnect must NOT carry its
// old videoWaitSince timestamp across reconnect and immediately time out.
func TestTSShaperReconnectResetsKeyframeWaitTimer(t *testing.T) {
	const (
		pmtPID   = 0x1000
		videoPID = 0x0100
		audioPID = 0x0101
	)
	s := newTSShaper()
	t0 := time.Unix(12000, 0)

	s.StartSession()
	s1 := append(makePAT(pmtPID, 0), makePMT(pmtPID, videoPID, videoPID, streamTypeH264, audioPID, streamTypeADTSAAC, 0)...)
	s1 = append(s1, makeVideoPacket(videoPID, 0, true, true, true, 90000, 90000, []byte{0x00, 0x00, 0x01, 0x65})...)
	s.Process(s1, 0, t0)

	// Trigger keyframe wait due to loss, then disconnect before any keyframe arrives.
	nonKF := makeVideoPacket(videoPID, 4, true, false, false, 0, 93000, []byte{0x00, 0x00, 0x01, 0x41})
	if out := s.Process(nonKF, 2, t0.Add(33*time.Millisecond)); len(out) != 0 {
		t.Fatalf("expected non-keyframe after loss to be dropped, got %d bytes", len(out))
	}
	s.EndSession()

	// Reconnect 6 seconds later (> 5s maxKeyframeWait) and receive a non-IDR frame first.
	t1 := t0.Add(6 * time.Second)
	s.StartSession()
	nonKF2 := makeVideoPacket(videoPID, 0, true, false, false, 0, 1000, []byte{0x00, 0x00, 0x01, 0x41})
	if out := s.Process(nonKF2, 0, t1); len(out) != 0 {
		t.Fatalf("first non-IDR after reconnect leaked due to stale wait timer (%d bytes)", len(out))
	}
}

// Regression 4: A PMT spanning multiple TS packets must be reassembled, parsed
// once section_length is reached, and re-emitted in full on keyframe resync.
func TestTSShaperMultiPacketPMTParsingAndCache(t *testing.T) {
	const (
		pmtPID   = 0x1000
		videoPID = 0x0100
		audioPID = 0x0101
	)

	// Build a PMT section with a 200-byte program descriptor so the ES entries
	// land in the second TS packet.
	const progDescLen = 200
	secLen := 9 + progDescLen + 5 + 5 + 4
	sec := make([]byte, 3+secLen)
	sec[0] = 0x02 // PMT
	sec[1] = 0xB0 | byte((secLen>>8)&0x0F)
	sec[2] = byte(secLen)
	sec[3], sec[4] = 0x00, 0x01
	sec[5] = 0xC1
	sec[8] = 0xE0 | byte((videoPID>>8)&0x1F)
	sec[9] = byte(videoPID & 0xFF)
	sec[10] = 0xF0 | byte((progDescLen>>8)&0x0F)
	sec[11] = byte(progDescLen & 0xFF)
	esPos := 12 + progDescLen
	sec[esPos] = streamTypeH264
	sec[esPos+1] = 0xE0 | byte((videoPID>>8)&0x1F)
	sec[esPos+2] = byte(videoPID & 0xFF)
	sec[esPos+3], sec[esPos+4] = 0xF0, 0x00
	sec[esPos+5] = streamTypeADTSAAC
	sec[esPos+6] = 0xE0 | byte((audioPID>>8)&0x1F)
	sec[esPos+7] = byte(audioPID & 0xFF)
	sec[esPos+8], sec[esPos+9] = 0xF0, 0x00
	writeMPEG2CRC32(sec)

	// Packetize PMT into 2 TS packets.
	pmtPkt1 := make([]byte, tsPacketSize)
	pmtPkt1[0] = tsSyncByte
	pmtPkt1[1] = 0x40 | byte((pmtPID>>8)&0x1F) // PUSI=1
	pmtPkt1[2] = byte(pmtPID & 0xFF)
	pmtPkt1[3] = 0x10
	pmtPkt1[4] = 0x00 // pointer_field
	firstChunk := tsPacketSize - 5
	copy(pmtPkt1[5:], sec[:firstChunk])

	pmtPkt2 := make([]byte, tsPacketSize)
	for i := range pmtPkt2 {
		pmtPkt2[i] = 0xFF
	}
	pmtPkt2[0] = tsSyncByte
	pmtPkt2[1] = byte((pmtPID >> 8) & 0x1F) // PUSI=0
	pmtPkt2[2] = byte(pmtPID & 0xFF)
	pmtPkt2[3] = 0x11
	copy(pmtPkt2[4:], sec[firstChunk:])

	s := newTSShaper()
	now := time.Unix(13000, 0)
	s.StartSession()

	initData := append(makePAT(pmtPID, 0), pmtPkt1...)
	initData = append(initData, pmtPkt2...)
	s.Process(initData, 0, now)

	if len(s.streams) != 2 {
		t.Fatalf("multi-packet PMT recognized %d streams, want 2", len(s.streams))
	}
	if len(s.pmt.complete) != 2 {
		t.Fatalf("cached PMT packets = %d, want 2", len(s.pmt.complete))
	}

	// Verify keyframe resync re-emits PAT (1) + PMT (2) + Video keyframe (1) = 4 packets.
	s.Process(makeVideoPacket(videoPID, 0, true, true, true, 90000, 90000, []byte{0x00, 0x00, 0x01, 0x65}), 0, now)
	if out := s.Process(makeVideoPacket(videoPID, 3, true, false, false, 0, 93000, []byte{0x00, 0x00, 0x01, 0x41}), 2, now.Add(33*time.Millisecond)); len(out) != 0 {
		t.Fatalf("expected non-KF dropped after loss, got %d bytes", len(out))
	}
	resumed := s.Process(makeVideoPacket(videoPID, 4, true, true, true, 96000, 96000, []byte{0x00, 0x00, 0x01, 0x65}), 0, now.Add(66*time.Millisecond))
	if len(resumed) != 4*tsPacketSize {
		t.Fatalf("resumed output = %d packets, want 4 (1 PAT + 2 PMT + 1 KF)", len(resumed)/tsPacketSize)
	}
}

// Verify that when ADTS AAC and LATM AAC coexist, silence fill stays strictly
// bound to the ADTS AAC PID and never writes ADTS frames to the LATM PID.
func TestTSShaperMixedAudioCodecsKeepSilenceOnADTSPID(t *testing.T) {
	const (
		pmtPID   = 0x1000
		videoPID = 0x0100
		adtsPID  = 0x0101
		latmPID  = 0x0102
	)
	// Build PMT with H.264 + ADTS AAC + LATM AAC.
	pmt := make([]byte, tsPacketSize)
	for i := range pmt {
		pmt[i] = 0xFF
	}
	pmt[0] = tsSyncByte
	pmt[1] = 0x40 | byte((pmtPID>>8)&0x1F)
	pmt[2] = byte(pmtPID & 0xFF)
	pmt[3] = 0x10
	pmt[4] = 0x00
	secLen := 9 + 5*3 + 4
	sec := pmt[5 : 5+3+secLen]
	sec[0] = 0x02
	sec[1] = 0xB0 | byte((secLen>>8)&0x0F)
	sec[2] = byte(secLen)
	sec[3], sec[4] = 0x00, 0x01
	sec[5] = 0xC1
	sec[8] = 0xE0 | byte((videoPID>>8)&0x1F)
	sec[9] = byte(videoPID & 0xFF)
	sec[10], sec[11] = 0xF0, 0x00
	// Video
	sec[12] = streamTypeH264
	sec[13], sec[14] = 0xE0|byte((videoPID>>8)&0x1F), byte(videoPID&0xFF)
	sec[15], sec[16] = 0xF0, 0x00
	// ADTS AAC
	sec[17] = streamTypeADTSAAC
	sec[18], sec[19] = 0xE0|byte((adtsPID>>8)&0x1F), byte(adtsPID&0xFF)
	sec[20], sec[21] = 0xF0, 0x00
	// LATM AAC
	sec[22] = streamTypeLATMAAC
	sec[23], sec[24] = 0xE0|byte((latmPID>>8)&0x1F), byte(latmPID&0xFF)
	sec[25], sec[26] = 0xF0, 0x00
	writeMPEG2CRC32(sec)

	s := newTSShaper()
	t0 := time.Unix(14000, 0)
	s.StartSession()

	initData := append(makePAT(pmtPID, 0), pmt...)
	initData = append(initData, makeADTSAudioPacket(adtsPID, 0, true, 90000, 3, 2)...)
	// Also receive a packet on the LATM PID afterward.
	initData = append(initData, makeADTSAudioPacket(latmPID, 0, true, 90000, 3, 2)...)
	s.Process(initData, 0, t0)

	sil := s.Tick(t0.Add(250 * time.Millisecond))
	if len(sil) == 0 {
		t.Fatal("expected ADTS silence emission")
	}
	for off := 0; off+tsPacketSize <= len(sil); off += tsPacketSize {
		pid := (uint16(sil[off+1]&0x1F) << 8) | uint16(sil[off+2])
		if pid != adtsPID {
			t.Fatalf("silence emitted on PID 0x%04x, want ADTS PID 0x%04x", pid, adtsPID)
		}
	}
}

// Regression (round 3) #1: When video/PCR is advancing normally and only audio
// stalls for 500ms, a burst of 3 consecutive delayed audio PES packets must be
// dropped without altering the shared tsOffset or shifting video PTS.
func TestTSShaperDelayedAudioBurstDoesNotShiftHealthyVideoClock(t *testing.T) {
	const (
		pmtPID   = 0x1000
		videoPID = 0x0100
		audioPID = 0x0101
	)
	s := newTSShaper()
	t0 := time.Unix(15000, 0)
	s.StartSession()

	initData := append(makePAT(pmtPID, 0), makePMT(pmtPID, videoPID, videoPID, streamTypeH264, audioPID, streamTypeADTSAAC, 0)...)
	initData = append(initData, makeVideoPacket(videoPID, 0, true, true, true, 90000, 90000, []byte{0x00, 0x00, 0x01, 0x65})...)
	initData = append(initData, makeADTSAudioPacket(audioPID, 0, true, 90000, 3, 2)...)
	s.Process(initData, 0, t0)

	// Advance video+PCR normally every 33ms for 500ms while audio is silent.
	cur := t0
	vCC := byte(1)
	var vPTS uint64 = 90000
	for i := 1; i <= 15; i++ {
		cur = cur.Add(33 * time.Millisecond)
		vPTS += 3000
		s.Process(makeVideoPacket(videoPID, vCC, true, false, true, vPTS, vPTS, []byte{0x00, 0x00, 0x01, 0x41}), 0, cur)
		vCC = (vCC + 1) & 0x0F
		s.Tick(cur)
	}

	// Burst of 3 consecutive delayed audio PES packets arrives (91920, 93840, 95760).
	for i := 1; i <= 3; i++ {
		delayed := makeADTSAudioPacket(audioPID, byte(i), true, uint64(90000+i*1920), 3, 2)
		if out := s.Process(delayed, 0, cur); len(out) != 0 {
			t.Fatalf("delayed audio #%d was not dropped (%d bytes)", i, len(out))
		}
	}

	// Next normal video packet must keep its exact unshifted PTS.
	nextVPTS := vPTS + 3000
	out := s.Process(makeVideoPacket(videoPID, vCC, true, false, true, nextVPTS, nextVPTS, []byte{0x00, 0x00, 0x01, 0x41}), 0, cur.Add(33*time.Millisecond))
	gotVPTS, ok := extractPacketPTS(out)
	if !ok || gotVPTS != nextVPTS {
		t.Fatalf("healthy video PTS shifted to %d (ok=%v), want %d", gotVPTS, ok, nextVPTS)
	}
}

// Regression (round 3) #2: When reconnecting with a negative A/V offset
// (video PTS=3840 arrives before audio PTS=0), overlapping initial audio must
// be dropped so output audio PTS never reverses below previous audioEndPTS.
func TestTSShaperNegativeAVOffsetReconnectDoesNotReverseAudioPTS(t *testing.T) {
	const (
		pmtPID   = 0x1000
		videoPID = 0x0100
		audioPID = 0x0101
	)
	s := newTSShaper()
	t0 := time.Unix(16000, 0)

	s.StartSession()
	s1 := append(makePAT(pmtPID, 0), makePMT(pmtPID, videoPID, videoPID, streamTypeH264, audioPID, streamTypeADTSAAC, 0)...)
	// 17 ADTS frames: start=126000, last=156720, audioEndPTS=158640.
	s1 = append(s1, makeADTSAudioPES(audioPID, 0, 126000, 3, 2, 17)...)
	s.Process(s1, 0, t0)
	s.EndSession()

	// Reconnect 100ms later: video arrives first with PTS=3840 (no PCR), then audio with PTS=0, 1920, 3840.
	t1 := t0.Add(100 * time.Millisecond)
	s.StartSession()
	vOut := s.Process(makeVideoPacket(videoPID, 0, true, true, false, 0, 3840, []byte{0x00, 0x00, 0x01, 0x65}), 0, t1)
	if len(vOut) == 0 {
		t.Fatal("expected video keyframe output after reconnect")
	}

	const wantMinAudioPTS = uint64(126000 + 17*1920) // 158640
	// Audio at input PTS=0 (maps to 154800) and 1920 (maps to 156720) must be dropped.
	if out := s.Process(makeADTSAudioPacket(audioPID, 0, true, 0, 3, 2), 0, t1); len(out) != 0 {
		t.Fatalf("overlapping audio at input PTS=0 leaked (%d bytes)", len(out))
	}
	if out := s.Process(makeADTSAudioPacket(audioPID, 1, true, 1920, 3, 2), 0, t1.Add(21*time.Millisecond)); len(out) != 0 {
		t.Fatalf("overlapping audio at input PTS=1920 leaked (%d bytes)", len(out))
	}
	// Audio at input PTS=3840 (maps to 158640 == audioEndPTS) must pass cleanly.
	out := s.Process(makeADTSAudioPacket(audioPID, 2, true, 3840, 3, 2), 0, t1.Add(42*time.Millisecond))
	if len(out) != tsPacketSize {
		t.Fatalf("expected non-overlapping audio at input PTS=3840 to pass, got %d bytes", len(out))
	}
	gotAPTS, ok := extractPacketPTS(out)
	if !ok || tsDiff(gotAPTS, wantMinAudioPTS) < 0 {
		t.Fatalf("output audio PTS = %d (ok=%v), want >= %d", gotAPTS, ok, wantMinAudioPTS)
	}
}

// Regression (round 3) #3: Receiving packets on a secondary LATM audio PID must
// not clear the stale-audio drop state of the primary ADTS audio PID.
func TestTSShaperLATMAudioDoesNotClearADTSDropState(t *testing.T) {
	const (
		pmtPID   = 0x1000
		videoPID = 0x0100
		adtsPID  = 0x0101
		latmPID  = 0x0102
	)
	pmt := make([]byte, tsPacketSize)
	for i := range pmt {
		pmt[i] = 0xFF
	}
	pmt[0] = tsSyncByte
	pmt[1] = 0x40 | byte((pmtPID>>8)&0x1F)
	pmt[2] = byte(pmtPID & 0xFF)
	pmt[3] = 0x10
	pmt[4] = 0x00
	secLen := 9 + 5*3 + 4
	sec := pmt[5 : 5+3+secLen]
	sec[0] = 0x02
	sec[1] = 0xB0 | byte((secLen>>8)&0x0F)
	sec[2] = byte(secLen)
	sec[3], sec[4] = 0x00, 0x01
	sec[5] = 0xC1
	sec[8], sec[9] = 0xE0|byte((videoPID>>8)&0x1F), byte(videoPID&0xFF)
	sec[10], sec[11] = 0xF0, 0x00
	sec[12], sec[13], sec[14], sec[15], sec[16] = streamTypeH264, 0xE0|byte((videoPID>>8)&0x1F), byte(videoPID&0xFF), 0xF0, 0x00
	sec[17], sec[18], sec[19], sec[20], sec[21] = streamTypeADTSAAC, 0xE0|byte((adtsPID>>8)&0x1F), byte(adtsPID&0xFF), 0xF0, 0x00
	sec[22], sec[23], sec[24], sec[25], sec[26] = streamTypeLATMAAC, 0xE0|byte((latmPID>>8)&0x1F), byte(latmPID&0xFF), 0xF0, 0x00
	writeMPEG2CRC32(sec)

	s := newTSShaper()
	t0 := time.Unix(17000, 0)
	s.StartSession()

	initData := append(makePAT(pmtPID, 0), pmt...)
	initData = append(initData, makeADTSAudioPacket(adtsPID, 0, true, 90000, 3, 2)...)
	s.Process(initData, 0, t0)

	// Emit ADTS silence past 91920.
	if sil := s.Tick(t0.Add(250 * time.Millisecond)); len(sil) == 0 {
		t.Fatal("expected ADTS silence")
	}

	// Receive a fresh packet on the LATM PID -> must NOT clear ADTS drop state.
	s.Process(makeADTSAudioPacket(latmPID, 0, true, 110000, 3, 2), 0, t0.Add(260*time.Millisecond))

	// Stale ADTS audio at 91920 must still be dropped.
	if out := s.Process(makeADTSAudioPacket(adtsPID, 1, true, 91920, 3, 2), 0, t0.Add(270*time.Millisecond)); len(out) != 0 {
		t.Fatalf("stale ADTS audio leaked after LATM packet (%d bytes)", len(out))
	}
}

// Regression (round 3) #4: Packet loss mid-PMT must abort the partial PSI
// section and preserve previously recognized streams and valid PMT cache.
func TestTSShaperTruncatedMultiPacketPMTPreservesStreams(t *testing.T) {
	const (
		pmtPID   = 0x1000
		videoPID = 0x0100
		audioPID = 0x0101
	)
	s := newTSShaper()
	now := time.Unix(18000, 0)
	s.StartSession()

	// Establish valid 2-stream PMT first.
	validInit := append(makePAT(pmtPID, 0), makePMT(pmtPID, videoPID, videoPID, streamTypeH264, audioPID, streamTypeADTSAAC, 0)...)
	s.Process(validInit, 0, now)
	if len(s.streams) != 2 || len(s.pmt.complete) != 1 {
		t.Fatalf("initial setup failed: streams=%d cachedPMT=%d", len(s.streams), len(s.pmt.complete))
	}

	// Start a 2-packet PMT, then inject a gap/CC discontinuity and corrupted second packet.
	badPkt1 := make([]byte, tsPacketSize)
	badPkt1[0] = tsSyncByte
	badPkt1[1] = 0x40 | byte((pmtPID>>8)&0x1F)
	badPkt1[2] = byte(pmtPID & 0xFF)
	badPkt1[3] = 0x11
	badPkt1[4] = 0x00
	badPkt1[5] = 0x02
	badPkt1[6] = 0xB0
	badPkt1[7] = 220 // > 1 TS packet

	badPkt2 := make([]byte, tsPacketSize)
	badPkt2[0] = tsSyncByte
	badPkt2[1] = byte((pmtPID >> 8) & 0x1F)
	badPkt2[2] = byte(pmtPID & 0xFF)
	badPkt2[3] = 0x15 // CC jump!

	s.Process(badPkt1, 0, now.Add(10*time.Millisecond))
	s.Process(badPkt2, 1, now.Add(20*time.Millisecond))

	if len(s.streams) != 2 {
		t.Fatalf("streams wiped after truncated PMT: got %d, want 2", len(s.streams))
	}
	if len(s.pmt.complete) != 1 {
		t.Fatalf("valid PMT cache overwritten by corrupted PMT: got %d packets, want 1", len(s.pmt.complete))
	}
}

func TestTSShaperResyncsToKeyframeAfterLossAndRenumbersCC(t *testing.T) {
	const (
		pmtPID   = 0x1000
		videoPID = 0x0100
		audioPID = 0x0101
	)
	s := newTSShaper()
	now := time.Unix(1000, 0)

	initData := append(makePAT(pmtPID, 0), makePMT(pmtPID, videoPID, videoPID, streamTypeH264, audioPID, streamTypeADTSAAC, 0)...)
	initData = append(initData, makeVideoPacket(videoPID, 0, true, false, true, 90000, 90000, []byte{0x00, 0x00, 0x00, 0x01, 0x67, 0x42})...)
	initData = append(initData, makeADTSAudioPacket(audioPID, 0, true, 90000, 3, 2)...)

	out := s.Process(initData, 0, now)
	if len(out) != 4*tsPacketSize {
		t.Fatalf("initial output = %d bytes, want %d", len(out), 4*tsPacketSize)
	}

	now = now.Add(50 * time.Millisecond)
	afterLoss := makeVideoPacket(videoPID, 5, true, false, false, 0, 93000, []byte{0x00, 0x00, 0x01, 0x41, 0x9A})
	afterLoss = append(afterLoss, makeVideoPacket(videoPID, 6, false, false, false, 0, 0, []byte{0x01, 0x02})...)
	afterLoss = append(afterLoss, makeADTSAudioPacket(audioPID, 4, false, 0, 3, 2)...)
	if got := s.Process(afterLoss, 3, now); len(got) != 0 {
		t.Fatalf("expected all damaged/non-keyframe packets to be dropped, got %d bytes", len(got))
	}

	now = now.Add(50 * time.Millisecond)
	recoverData := makeADTSAudioPacket(audioPID, 5, true, 99000, 3, 2)
	recoverData = append(recoverData, makeVideoPacket(videoPID, 7, true, false, true, 99000, 99000,
		[]byte{0x00, 0x00, 0x00, 0x01, 0x09, 0xF0, 0x00, 0x00, 0x00, 0x01, 0x67, 0x42})...)

	got := s.Process(recoverData, 0, now)
	if len(got) != 4*tsPacketSize {
		t.Fatalf("recovered output = %d packets, want 4", len(got)/tsPacketSize)
	}

	videoOut := got[3*tsPacketSize : 4*tsPacketSize]
	if cc := videoOut[3] & 0x0F; cc != 1 {
		t.Fatalf("recovered video CC = %d, want 1", cc)
	}
	audioOut := got[0:tsPacketSize]
	if cc := audioOut[3] & 0x0F; cc != 1 {
		t.Fatalf("recovered audio CC = %d, want 1", cc)
	}
}

func TestTSShaperRebasesTimestampsAcrossReconnectPreservingAVSync(t *testing.T) {
	const (
		pmtPID   = 0x1000
		videoPID = 0x0100
		audioPID = 0x0101
	)
	s := newTSShaper()
	t0 := time.Unix(2000, 0)

	s.StartSession()
	s1 := append(makePAT(pmtPID, 0), makePMT(pmtPID, videoPID, videoPID, streamTypeH264, audioPID, streamTypeADTSAAC, 0)...)
	s1 = append(s1, makeVideoPacket(videoPID, 0, true, true, true, 900000, 900000, []byte{0x00, 0x00, 0x01, 0x65})...)
	s1 = append(s1, makeADTSAudioPacket(audioPID, 0, true, 901800, 3, 2)...)
	s.Process(s1, 0, t0)
	s.EndSession()

	t1 := t0.Add(time.Second)
	s.StartSession()
	s2 := makeVideoPacket(videoPID, 0, true, true, true, 1000, 1000, []byte{0x00, 0x00, 0x01, 0x65})
	s2 = append(s2, makeADTSAudioPacket(audioPID, 0, true, 2800, 3, 2)...)
	got := s.Process(s2, 0, t1)

	if len(got) != 4*tsPacketSize {
		t.Fatalf("session 2 output = %d packets, want 4", len(got)/tsPacketSize)
	}

	vPTS, okV := extractPacketPTS(got[2*tsPacketSize : 3*tsPacketSize])
	aPTS, okA := extractPacketPTS(got[3*tsPacketSize : 4*tsPacketSize])
	if !okV || !okA {
		t.Fatalf("missing PTS in rebased output: okV=%v okA=%v", okV, okA)
	}
	if tsDiff(vPTS, 901800) <= 0 {
		t.Fatalf("rebased video PTS %d did not advance past session 1 (901800)", vPTS)
	}
	if avDiff := tsDiff(aPTS, vPTS); avDiff != 1800 {
		t.Fatalf("rebased A/V PTS delta = %d, want 1800", avDiff)
	}
}

func TestTSShaperSilenceFillAndRecovery(t *testing.T) {
	const (
		pmtPID   = 0x1000
		videoPID = 0x0100
		audioPID = 0x0101
	)
	s := newTSShaper()
	t0 := time.Unix(3000, 0)
	s.StartSession()

	initData := append(makePAT(pmtPID, 0), makePMT(pmtPID, videoPID, videoPID, streamTypeH264, audioPID, streamTypeADTSAAC, 0)...)
	initData = append(initData, makeADTSAudioPacket(audioPID, 0, true, 90000, 3, 2)...) // 48kHz stereo, 1 frame (~21.33ms)
	s.Process(initData, 0, t0)

	// Before covered (21.33ms) + silenceTrigger (120ms), Tick should emit nothing.
	if got := s.Tick(t0.Add(120 * time.Millisecond)); len(got) != 0 {
		t.Fatalf("Tick before trigger emitted %d bytes, want 0", len(got))
	}

	// After 250ms stall, Tick should emit silent AAC frames starting at 90000 + 1920.
	silence := s.Tick(t0.Add(250 * time.Millisecond))
	if len(silence) == 0 || len(silence)%tsPacketSize != 0 {
		t.Fatalf("Tick after stall emitted %d bytes, want non-empty TS packets", len(silence))
	}
	firstSilencePTS, _ := extractPacketPTS(silence[:tsPacketSize])
	if firstSilencePTS != 90000+1920 {
		t.Fatalf("first silence PTS = %d, want %d", firstSilencePTS, 90000+1920)
	}
	lastSilencePTS, ok := extractPacketPTS(silence[len(silence)-tsPacketSize:])
	if !ok || tsDiff(lastSilencePTS, 90000) <= 0 {
		t.Fatalf("silence PTS = %d (ok=%v), want > 90000", lastSilencePTS, ok)
	}

	// A stale real audio packet whose PTS is behind the emitted silence must be dropped.
	stale := makeADTSAudioPacket(audioPID, 1, true, 90000+1920, 3, 2)
	if got := s.Process(stale, 0, t0.Add(270*time.Millisecond)); len(got) != 0 {
		t.Fatalf("stale audio packet behind silence was not dropped (%d bytes)", len(got))
	}

	// A fresh real audio packet ahead of silence must pass through cleanly.
	freshPTS := lastSilencePTS + 1920
	fresh := makeADTSAudioPacket(audioPID, 2, true, freshPTS, 3, 2)
	if got := s.Process(fresh, 0, t0.Add(290*time.Millisecond)); len(got) != tsPacketSize {
		t.Fatalf("fresh audio packet after silence = %d bytes, want %d", len(got), tsPacketSize)
	}

	// After EndSession, Tick must not emit silence.
	s.EndSession()
	if got := s.Tick(t0.Add(500 * time.Millisecond)); len(got) != 0 {
		t.Fatalf("Tick after EndSession emitted %d bytes, want 0", len(got))
	}
}

func TestWriteUDPChunksSplitsLargeMPEGTS(t *testing.T) {
	data := make([]byte, 9*tsPacketSize)
	for i := 0; i < 9; i++ {
		data[i*tsPacketSize] = tsSyncByte
	}

	var sizes []int
	w := funcWriter(func(p []byte) (int, error) {
		sizes = append(sizes, len(p))
		return len(p), nil
	})
	if err := writeUDPChunks(w, data); err != nil {
		t.Fatalf("writeUDPChunks error: %v", err)
	}
	if len(sizes) != 2 || sizes[0] != 7*tsPacketSize || sizes[1] != 2*tsPacketSize {
		t.Fatalf("chunk sizes = %v, want [%d %d]", sizes, 7*tsPacketSize, 2*tsPacketSize)
	}
}

type funcWriter func([]byte) (int, error)

func (f funcWriter) Write(p []byte) (int, error) { return f(p) }

// TestTSShaperWithRealFFmpegStream generates real H.264 + AAC-LC MPEG-TS streams
// via ffmpeg (including multi-frame ADTS audio PES packets), verifies that
// 20ms Tick() during normal playback emits zero spurious silence, injects
// packet loss, audio stall silence fill, and a full session reconnect (PTS reset
// to 0), then verifies ffmpeg decodes the shaped output with zero errors.
func TestTSShaperWithRealFFmpegStream(t *testing.T) {
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}

	genTS := func(channels, sampleRate string) []byte {
		t.Helper()
		cmd := exec.Command(ffmpegPath,
			"-v", "error",
			"-f", "lavfi", "-i", "testsrc=duration=1.5:size=160x120:rate=30",
			"-f", "lavfi", "-i", "sine=frequency=440:sample_rate="+sampleRate+":duration=1.5",
			"-c:v", "libx264", "-preset", "ultrafast", "-g", "15", "-keyint_min", "15", "-bf", "0",
			"-c:a", "aac", "-ac", channels, "-ar", sampleRate, "-b:a", "64k",
			"-f", "mpegts", "pipe:1",
		)
		var out, stderr bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("ffmpeg generate failed: %v (%s)", err, stderr.String())
		}
		return out.Bytes()
	}

	for _, tc := range []struct {
		name       string
		channels   string
		sampleRate string
	}{
		{name: "stereo_48k", channels: "2", sampleRate: "48000"},
		{name: "mono_44.1k", channels: "1", sampleRate: "44100"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream1 := genTS(tc.channels, tc.sampleRate)
			stream2 := genTS(tc.channels, tc.sampleRate)

			shaper := newTSShaper()
			now := time.Unix(5000, 0)
			shaper.StartSession()

			var shaped bytes.Buffer
			chunkSize := 7 * tsPacketSize

			totalChunks := len(stream1) / chunkSize
			dropStart := totalChunks / 3
			dropEnd := dropStart + 10
			chunkInterval := 1500 * time.Millisecond / time.Duration(totalChunks)
			lastTick := now

			var silenceEmitted int
			for i := 0; i < totalChunks; i++ {
				now = now.Add(chunkInterval)
				if i >= dropStart && i < dropEnd {
					continue
				}
				if i == dropEnd {
					// Simulate 600ms stall so silence fill runs beyond any covered audio PES.
					for step := 0; step < 30; step++ {
						now = now.Add(20 * time.Millisecond)
						if sil := shaper.Tick(now); len(sil) > 0 {
							silenceEmitted += len(sil) / tsPacketSize
							shaped.Write(sil)
						}
					}
					lastTick = now
				} else if i < dropStart && now.Sub(lastTick) >= 20*time.Millisecond {
					// Normal playback before loss: 20ms Tick() must never inject spurious silence.
					lastTick = now
					if sil := shaper.Tick(now); len(sil) > 0 {
						t.Fatalf("spurious silence emitted during normal playback at chunk %d (%d bytes)", i, len(sil))
					}
				}
				gap := uint64(0)
				if i == dropEnd {
					gap = uint64(dropEnd - dropStart)
				}
				chunk := stream1[i*chunkSize : (i+1)*chunkSize]
				if out := shaper.Process(chunk, gap, now); len(out) > 0 {
					shaped.Write(out)
				}
			}
			if silenceEmitted == 0 {
				t.Fatal("expected silence packets to be emitted during 600ms stall")
			}

			// Simulate SRT disconnect + reconnect with stream2 (PTS reset to 0).
			shaper.EndSession()
			now = now.Add(500 * time.Millisecond)
			shaper.StartSession()
			lastTick = now

			for off := 0; off+chunkSize <= len(stream2); off += chunkSize {
				now = now.Add(chunkInterval)
				if now.Sub(lastTick) >= 20*time.Millisecond {
					// Normal playback after reconnect: 20ms Tick() must not inject spurious silence.
					lastTick = now
					if sil := shaper.Tick(now); len(sil) > 0 {
						t.Fatalf("spurious silence emitted after reconnect at offset %d (%d bytes)", off, len(sil))
					}
				}
				if out := shaper.Process(stream2[off:off+chunkSize], 0, now); len(out) > 0 {
					shaped.Write(out)
				}
			}

			// Decode the entire shaped stream with ffmpeg and require zero errors.
			dec := exec.Command(ffmpegPath,
				"-v", "error",
				"-f", "mpegts",
				"-i", "pipe:0",
				"-f", "null", "-",
			)
			dec.Stdin = bytes.NewReader(shaped.Bytes())
			var decErr bytes.Buffer
			dec.Stderr = &decErr
			if err := dec.Run(); err != nil {
				t.Fatalf("ffmpeg decode failed: %v\nstderr:\n%s", err, decErr.String())
			}
			if decErr.Len() > 0 {
				t.Fatalf("ffmpeg reported decode errors on shaped stream:\n%s", decErr.String())
			}
		})
	}
}
