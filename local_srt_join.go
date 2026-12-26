package main

// srtJoin observes already shaped TS packets. Keep the original output CCs
// when replaying the latest tables so the next live table follows in sequence.
type srtJoin struct {
	pat, pmt         psiCollector
	pmtPID, videoPID uint16
	codec            byte
	ready            bool
	probe            joinProbe
}

// A PES header, codec headers and the first slice can span several TS
// packets. Bound memory even if the sender never supplies a slice.
type joinProbe struct {
	packets       []byte
	zeros         int
	header        bool
	vps, sps, pps bool
}

const maxJoinProbeBytes = 256 * tsPacketSize

// scan consumes Annex B bytes once, including start codes split across packets.
// Stop at the first VCL NAL. RAI alone does not supply decoder parameters.
func (p *joinProbe) scan(codec byte, es []byte) (done, ok bool) {
	for _, b := range es {
		if p.header {
			p.header = false
			if codec == streamTypeH264 {
				switch b & 31 {
				case 7:
					p.sps = true
				case 8:
					p.pps = true
				case 5:
					return true, p.sps && p.pps
				case 1, 2, 3, 4:
					return true, false
				}
			} else {
				typ := (b >> 1) & 63
				switch typ {
				case 32:
					p.vps = true
				case 33:
					p.sps = true
				case 34:
					p.pps = true
				default:
					if typ < 32 {
						return true, typ >= 16 && typ <= 21 && p.vps && p.sps && p.pps
					}
				}
			}
			continue
		}
		if b == 0 {
			p.zeros++
			continue
		}
		p.header = p.zeros >= 2 && b == 1
		p.zeros = 0
	}
	return false, false
}

func (j *srtJoin) table(pkt [tsPacketSize]byte, pid uint16, payload []byte, pusi bool) {
	if pid == 0 {
		if sec, ok := j.pat.push(pkt, payload, pusi); ok {
			if id := patProgramPID(sec); id != j.pmtPID {
				j.pmtPID = id
				j.pmt.reset()
				j.ready = false
				j.probe = joinProbe{}
			}
		}
		return
	}
	sec, ok := j.pmt.push(pkt, payload, pusi)
	if !ok {
		return
	}
	_, streams := pmtStreams(sec)
	if streams == nil {
		return
	}
	var video uint16
	for id, info := range streams {
		if info.kind == streamVideo && (video == 0 || id < video) {
			video = id
		}
	}
	codec := streams[video].streamType
	if video != j.videoPID || codec != j.codec {
		j.probe = joinProbe{}
	}
	j.videoPID, j.codec, j.ready = video, codec, true
}

// observe returns an owned bootstrap batch for pending subscribers only.
// Existing subscribers continue receiving the original writes without delay.
func (j *srtJoin) observe(data []byte, waiting bool) []byte {
	if !waiting {
		j.probe = joinProbe{}
	}
	if !isMPEGTS(data) {
		return nil
	}
	var start []byte
	for len(data) > 0 {
		raw := data[:tsPacketSize]
		data = data[tsPacketSize:]
		pkt := (*[tsPacketSize]byte)(raw)
		pid := packetPID(pkt)
		pusi := pkt[1]&0x40 != 0
		off := 4
		if pkt[3]&0x20 != 0 {
			off = 5 + int(pkt[4])
		}
		if pkt[3]&0x10 == 0 || off >= tsPacketSize {
			if len(j.probe.packets) > 0 {
				j.buffer(raw)
			}
			continue
		}
		payload := raw[off:]
		if pid == 0 || pid == j.pmtPID {
			j.table(*pkt, pid, payload, pusi)
			// The latest valid tables will be prepended when the probe completes.
			continue
		}
		if !waiting || !j.ready || start != nil {
			continue
		}
		if j.videoPID == 0 {
			// Audio-only or unrecognized codecs: don't require a video keyframe.
			if !pusi {
				continue
			}
		} else {
			if pid != j.videoPID {
				if len(j.probe.packets) > 0 {
					j.buffer(raw)
				}
				continue
			}
			if pusi {
				j.probe = joinProbe{}
				if !hasPESHeader(payload) {
					continue
				}
				n := 9 + int(payload[8])
				if n > len(payload) {
					continue
				}
				payload = payload[n:]
			} else if len(j.probe.packets) == 0 {
				continue
			}
			if j.codec == streamTypeH264 || j.codec == streamTypeH265 {
				if !j.buffer(raw) {
					continue
				}
				done, ok := j.probe.scan(j.codec, payload)
				if !done {
					continue
				}
				if !ok {
					j.probe = joinProbe{}
					continue
				}
			} else if !pusi || off <= 5 || pkt[5]&0x40 == 0 {
				continue
			}
		}
		for _, table := range [][][tsPacketSize]byte{j.pat.complete, j.pmt.complete} {
			for i := range table {
				start = append(start, table[i][:]...)
			}
		}
		if len(j.probe.packets) > 0 {
			start = append(start, j.probe.packets...)
		} else {
			start = append(start, raw...)
		}
		j.probe = joinProbe{}
		start = append(start, data...)
	}
	return start
}

func (j *srtJoin) buffer(raw []byte) bool {
	if len(j.probe.packets) >= maxJoinProbeBytes {
		j.probe = joinProbe{}
		return false
	}
	j.probe.packets = append(j.probe.packets, raw...)
	return true
}
