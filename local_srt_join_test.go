package main

import (
	"bytes"
	"testing"
)

func TestLocalSRTJoinAtDecodablePES(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		codec                 byte
		headers, slice, delta []byte
	}{
		{"H264", streamTypeH264, []byte{0, 0, 1, 0x67, 1, 0, 0, 1, 0x68, 2}, []byte{0, 0, 1, 0x65, 3}, []byte{0, 0, 1, 0x41, 4}},
		{"HEVC", streamTypeH265, []byte{0, 0, 1, 64, 1, 0, 0, 1, 66, 1, 0, 0, 1, 68, 1}, []byte{0, 0, 1, 38, 1}, []byte{0, 0, 1, 2, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tables := append(makePAT(4096, 7), makePMT(4096, 256, 256, tc.codec, 257, streamTypeADTSAAC, 11)...)
			s := &localSRTServer{subs: make(map[*localSRTSubscriber]struct{})}
			s.Write(tables)
			existing := &localSRTSubscriber{ch: make(chan []byte, 1)}
			joining := &localSRTSubscriber{ch: make(chan []byte, 1), joining: true}
			s.subs[existing] = struct{}{}
			s.subs[joining] = struct{}{}
			push := func(b []byte) {
				t.Helper()
				s.Write(b)
				if len(existing.ch) != 1 || !bytes.Equal(<-existing.ch, b) {
					t.Fatal("existing subscription changed")
				}
			}
			// Neither RAI without decoder headers nor a parameter set with a P slice suffices.
			push(makeVideoPacket(256, 1, true, true, false, 0, 90000, tc.slice))
			push(makeVideoPacket(256, 2, true, false, false, 0, 93000, append(tc.headers, tc.delta...)))
			first := makeVideoPacket(256, 3, true, true, false, 0, 96000, tc.headers)
			// Split the slice's Annex B start code over the TS packet boundary.
			first[186], first[187] = 0, 0
			push(first)
			if len(joining.ch) != 0 {
				t.Fatal("forwarded undecodable prefix")
			}
			last := makeVideoPacket(256, 4, false, false, false, 0, 0, tc.slice[2:])
			batch := append(last, makeADTSAudioPES(257, 0, 96000, 3, 2, 1)...)
			push(batch)
			want := bytes.Join([][]byte{tables, first, batch}, nil)
			if len(joining.ch) != 1 || !bytes.Equal(<-joining.ch, want) {
				t.Fatal("incorrect bootstrap or missing chunk tail")
			}
			next := makeVideoPacket(256, 5, true, false, false, 0, 99000, tc.delta)
			push(next)
			if len(joining.ch) != 1 || !bytes.Equal(<-joining.ch, next) {
				t.Fatal("not following live stream")
			}
		})
	}
}

func TestLocalSRTJoinClearsTablesOnDisconnect(t *testing.T) {
	s := &localSRTServer{}
	s.Write(append(makePAT(4096, 0), makePMT(4096, 256, 256, streamTypeH264, 257, streamTypeADTSAAC, 0)...))
	s.DisconnectClients()
	if s.join.ready || len(s.join.pat.complete) > 0 || len(s.join.pmt.complete) > 0 {
		t.Fatal("tables survived upstream disconnect")
	}
}

func TestLocalSRTJoinAudioOnly(t *testing.T) {
	j := srtJoin{}
	tables := append(makePAT(4096, 0), makePMT(4096, 257, 256, 0x06, 257, streamTypeADTSAAC, 0)...)
	j.observe(tables, false)
	audio := makeADTSAudioPES(257, 0, 90000, 3, 2, 1)
	if got := j.observe(audio, true); !bytes.Equal(got, append(tables, audio...)) {
		t.Fatal("audio-only stream blocked waiting for video")
	}
}
