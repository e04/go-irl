package main

import (
	"encoding/binary"
	"encoding/json"
	"math/rand"
	"net"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	srt "github.com/datarhei/gosrt"
	"github.com/datarhei/gosrt/circular"
	"github.com/datarhei/gosrt/packet"
)

func seq(x uint32) circular.Number {
	return circular.New(x, packet.MAX_SEQUENCENUMBER)
}

func TestDeliveryConnCountsSequenceGaps(t *testing.T) {
	c := &deliveryConn{}
	for _, s := range []uint32{10, 11, 14, 15, 20} {
		c.observe(seq(s))
	}
	if got, want := *c.deliveryCounts(), (deliveryCounts{Delivered: 5, Skipped: 6}); got != want {
		t.Fatalf("counts = %+v, want %+v", got, want)
	}
}

func TestDeliveryConnCountsGapsAcrossWraparound(t *testing.T) {
	c := &deliveryConn{}
	c.observe(seq(packet.MAX_SEQUENCENUMBER - 1))
	c.observe(seq(1))
	if got, want := *c.deliveryCounts(), (deliveryCounts{Delivered: 2, Skipped: 2}); got != want {
		t.Fatalf("counts = %+v, want %+v", got, want)
	}
}

// lossyProxy forwards UDP between an SRT caller and listener, dropping the
// share of caller data packets that drop returns. Control packets pass, so
// SRT keeps requesting retransmissions, which are dropped at the same rate.
func lossyProxy(t *testing.T, upstream string, drop func() float64) string {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("proxy listen: %v", err)
	}
	t.Cleanup(func() { pc.Close() })
	raddr, err := net.ResolveUDPAddr("udp", upstream)
	if err != nil {
		t.Fatalf("resolve upstream: %v", err)
	}
	up, err := net.DialUDP("udp", nil, raddr)
	if err != nil {
		t.Fatalf("dial upstream: %v", err)
	}
	t.Cleanup(func() { up.Close() })

	var caller atomic.Pointer[net.Addr]
	go func() {
		buf := make([]byte, 2048)
		for {
			n, err := up.Read(buf)
			if err != nil {
				return
			}
			if addr := caller.Load(); addr != nil {
				pc.WriteTo(buf[:n], *addr)
			}
		}
	}()
	go func() {
		buf := make([]byte, 2048)
		for {
			n, addr, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			caller.Store(&addr)
			isData := buf[0]&0x80 == 0
			if isData && rand.Float64() < drop() {
				continue
			}
			up.Write(buf[:n])
		}
	}()
	return pc.LocalAddr().String()
}

// Every payload carries its index, so the indices missing from what the
// listener reads are the packets the viewer never got.
func TestDeliveryConnCountsPacketsSRTCouldNotRecover(t *testing.T) {
	port, err := getFreePort()
	if err != nil {
		t.Fatalf("get free port: %v", err)
	}
	listenAddr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	ln, err := srt.Listen("srt", listenAddr, newSRTConfig())
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	var dropRate atomic.Value
	dropRate.Store(0.0)
	proxyAddr := lossyProxy(t, listenAddr, func() float64 { return dropRate.Load().(float64) })

	const sent = 600
	go func() {
		conn, err := srt.Dial("srt", proxyAddr, newSRTConfig())
		if err != nil {
			t.Errorf("dial: %v", err)
			return
		}
		defer conn.Close()
		payload := make([]byte, 1316)
		tick := time.NewTicker(5 * time.Millisecond)
		defer tick.Stop()
		for i := 0; i < sent; i++ {
			<-tick.C
			// Clean start, then heavy enough loss that some packets miss
			// their play time, then clean again.
			switch i {
			case 100:
				dropRate.Store(0.6)
			case 400:
				dropRate.Store(0.0)
			}
			binary.BigEndian.PutUint64(payload, uint64(i))
			if _, err := conn.Write(payload); err != nil {
				t.Errorf("write: %v", err)
				return
			}
		}
		time.Sleep(time.Second)
	}()

	accepted, _, err := ln.Accept(func(srt.ConnRequest) srt.ConnType { return srt.PUBLISH })
	if err != nil {
		t.Fatalf("accept: %v", err)
	}
	conn := newDeliveryConn(accepted)
	defer conn.Close()

	var first, last uint64
	read := 0
	for last < sent-1 {
		if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
			t.Fatalf("set deadline: %v", err)
		}
		p, err := conn.ReadPacket()
		if err != nil {
			t.Fatalf("read after index %d: %v", last, err)
		}
		last = binary.BigEndian.Uint64(p.Data())
		if read == 0 {
			first = last
		}
		read++
		p.Decommission()
	}

	missing := last - first + 1 - uint64(read)
	got := *conn.deliveryCounts()
	if got.Delivered != uint64(read) || got.Skipped != missing {
		t.Fatalf("counts = %+v, want delivered %d and skipped %d", got, read, missing)
	}
	if missing == 0 {
		t.Fatal("60% loss lost nothing; the test no longer exercises skipped packets")
	}
	t.Logf("read %d, skipped %d", read, missing)
}

func TestReaderStatsKeepReportingWhileNoPacketsArrive(t *testing.T) {
	port, err := getFreePort()
	if err != nil {
		t.Fatalf("get free port: %v", err)
	}
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	ln, err := srt.Listen("srt", addr, newSRTConfig())
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	go func() {
		conn, err := srt.Dial("srt", addr, newSRTConfig())
		if err != nil {
			t.Errorf("dial: %v", err)
			return
		}
		defer conn.Close()
		if _, err := conn.Write(make([]byte, 1316)); err != nil {
			t.Errorf("write: %v", err)
		}
		time.Sleep(3 * time.Second)
	}()

	accepted, _, err := ln.Accept(func(srt.ConnRequest) srt.ConnType { return srt.PUBLISH })
	if err != nil {
		t.Fatalf("accept: %v", err)
	}
	conn := newDeliveryConn(accepted)
	defer conn.Close()
	if _, err := conn.ReadPacket(); err != nil {
		t.Fatalf("read: %v", err)
	}

	h := &hub{broadcast: make(chan []byte, 16)}
	stats := &readerStats{}
	stats.setReader(conn)
	go stats.run(h, 100*time.Millisecond)

	var messages []statsMessage
	for len(messages) < 3 {
		select {
		case payload := <-h.broadcast:
			var m statsMessage
			if err := json.Unmarshal(payload, &m); err != nil {
				t.Fatalf("decode: %v", err)
			}
			messages = append(messages, m)
		case <-time.After(2 * time.Second):
			t.Fatalf("got %d statistics messages while the stream was idle, want 3", len(messages))
		}
	}
	first, last := messages[0], messages[len(messages)-1]
	if last.Stats.MsTimeStamp <= first.Stats.MsTimeStamp ||
		last.Stats.Accumulated.PktRecv != first.Stats.Accumulated.PktRecv ||
		last.Delivery.Delivered != 1 {
		t.Fatalf("idle statistics = %+v then %+v, want time to advance with one packet", first, last)
	}

	stats.setReader(nil)
	time.Sleep(150 * time.Millisecond)
	for len(h.broadcast) > 0 {
		<-h.broadcast
	}
	select {
	case <-h.broadcast:
		t.Fatal("statistics were sent without a reader")
	case <-time.After(300 * time.Millisecond):
	}
}
