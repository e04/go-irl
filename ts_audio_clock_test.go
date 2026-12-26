package main

import (
	"testing"
	"time"
)

func newAudioClockTestStream() (*tsShaper, time.Time) {
	s := newTSShaper()
	now := time.Unix(20000, 0)
	s.StartSession()
	s.Process(append(makePAT(4096, 0), makePMT(4096, 256, 256, streamTypeH264, 257, streamTypeADTSAAC, 0)...), 0, now)
	return s, now
}

func TestTSShaperIndependentAudioReset(t *testing.T) {
	for _, tc := range []struct {
		name          string
		pause         int
		discontinuity bool
	}{
		{"before_silence", 0, false},
		{"after_silence", 20, false},
		{"explicit_after_silence", 20, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, start := newAudioClockTestStream()
			const base = 9000000
			s.Process(makeVideoPacket(256, 0, true, true, true, base, base, nil), 0, start)
			s.Process(makeADTSAudioPES(257, 0, base, 3, 2, 1), 0, start)
			prev := uint64(base)
			recovered := 0
			for i := 1; i <= tc.pause+500; i++ {
				now := start.Add(time.Duration(i) * 1024 * time.Second / 48000)
				want := uint64(base + i*1920)
				video := s.Process(makeVideoPacket(256, byte(i), true, false, true, want, want, nil), 0, now)
				pts, ok := extractPacketPTS(video)
				pcr, hasPCR := extractPacketPCR(video)
				if !ok || !hasPCR || pts != want || pcr != want {
					t.Fatalf("frame %d: video PTS %d PCR %d, want %d", i, pts, pcr, want)
				}
				if sil := s.Tick(now); len(sil) > 0 {
					prev, _ = extractPacketPTS(sil[len(sil)-tsPacketSize:])
				}
				j := i - tc.pause
				if j <= 0 {
					continue
				}
				pkt := makeADTSAudioPES(257, byte(j), uint64(j-1)*1920, 3, 2, 1)
				if j == 1 && tc.discontinuity {
					pkt[5] |= 0x80
				}
				out := s.Process(pkt, 0, now)
				if s.tsOffset != 0 {
					t.Fatalf("audio frame %d changed shared offset to %d", j, s.tsOffset)
				}
				if len(out) == 0 {
					if tc.discontinuity || j >= audioClockResetThreshold {
						t.Fatalf("audio not recovered at frame %d", j)
					}
					continue
				}
				got, ok := extractPacketPTS(out)
				if !ok || tsDiff(got, prev) < 1920 || got != want {
					t.Fatalf("audio %d PTS %d after %d, want %d", j, got, prev, want)
				}
				prev = got
				recovered++
			}
			if recovered < 498 {
				t.Fatalf("only %d frames recovered", recovered)
			}
		})
	}
}

func TestTSShaperReconnectGuardsEachAudioPID(t *testing.T) {
	s, n := newAudioClockTestStream()
	s.streams[258] = pidInfo{kind: streamAudio, streamType: streamTypeADTSAAC}
	s.Process(makeADTSAudioPES(257, 0, 126000, 3, 2, 17), 0, n)
	s.EndSession()
	s.StartSession()
	n = n.Add(100 * time.Millisecond)
	s.Process(makeVideoPacket(256, 0, true, true, false, 0, 3840, nil), 0, n)
	if len(s.Process(makeADTSAudioPES(258, 0, 3840, 3, 2, 1), 0, n)) == 0 {
		t.Fatal("second track dropped")
	}
	for i := 0; i < 3; i++ {
		out := s.Process(makeADTSAudioPES(257, byte(i), uint64(i)*1920, 3, 2, 1), 0, n)
		if i < 2 {
			if len(out) > 0 {
				t.Fatalf("PID 257 overlap accepted at frame %d", i)
			}
		} else if len(out) == 0 {
			t.Fatal("PID 257 did not resume at its own end PTS")
		}
	}
}

func TestTSShaperAudioCorrectionIsLocalToTrackAndSession(t *testing.T) {
	s, n := newAudioClockTestStream()
	s.streams[258] = pidInfo{kind: streamAudio, streamType: streamTypeADTSAAC}
	const base = 9000000
	s.Process(makeVideoPacket(256, 0, true, true, true, base, base, nil), 0, n)
	for _, pid := range []uint16{257, 258} {
		s.Process(makeADTSAudioPES(pid, 0, base, 3, 2, 1), 0, n)
	}
	check := func(pid uint16, cc byte, input, want uint64, flag bool) {
		t.Helper()
		pkt := makeADTSAudioPES(pid, cc, input, 3, 2, 1)
		if flag {
			pkt[5] |= 0x80
		}
		out := s.Process(pkt, 0, n)
		if len(out) == 0 {
			t.Fatalf("PID %d dropped at %d", pid, input)
		}
		if got, ok := extractPacketPTS(out); !ok || got != want {
			t.Fatalf("PID %d: got PTS %d want %d", pid, got, want)
		}
	}
	n = n.Add(21 * time.Millisecond)
	check(257, 1, 0, base+1920, true)
	check(258, 1, base+1920, base+1920, false)
	check(257, 2, 1920, base+3840, false)
	s.EndSession()
	s.StartSession()
	n = n.Add(time.Second)
	video := s.Process(makeVideoPacket(256, 0, true, true, true, 0, 0, nil), 0, n)
	if len(video) < tsPacketSize {
		t.Fatal("missing video after reconnect")
	}
	origin, ok := extractPacketPTS(video[len(video)-tsPacketSize:])
	if !ok {
		t.Fatal("missing video PTS")
	}
	check(257, 0, 1920, origin+1920, false)
	check(258, 0, 1920, origin+1920, false)
}
