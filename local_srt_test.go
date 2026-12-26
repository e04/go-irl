package main

import (
	"bytes"
	"errors"
	"io"
	"net"
	"strconv"
	"testing"
	"time"

	srt "github.com/datarhei/gosrt"
)

func TestLocalSRTServerBroadcastsToMultipleSubscribers(t *testing.T) {
	port, err := getFreePort()
	if err != nil {
		t.Fatalf("get free port: %v", err)
	}
	srv, err := startLocalSRTServer(port)
	if err != nil {
		t.Fatalf("startLocalSRTServer: %v", err)
	}
	defer srv.Close()
	srv.Write([]byte("upstream ready"))

	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	dial := func() srt.Conn {
		t.Helper()
		c, err := srt.Dial("srt", addr, newSRTConfig())
		if err != nil {
			t.Fatalf("dial local SRT: %v", err)
		}
		return c
	}

	c1 := dial()
	defer c1.Close()
	c2 := dial()
	defer c2.Close()

	// Wait until both subscribers are registered.
	deadline := time.Now().Add(2 * time.Second)
	for srv.SubscriberCount() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := srv.SubscriberCount(); got != 2 {
		t.Fatalf("SubscriberCount = %d, want 2", got)
	}

	payload := bytes.Repeat([]byte{0x47}, 7*tsPacketSize)
	if _, err := srv.Write(payload); err != nil {
		t.Fatalf("Write: %v", err)
	}

	for i, c := range []srt.Conn{c1, c2} {
		if err := c.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
			t.Fatalf("client %d set deadline: %v", i+1, err)
		}
		got := make([]byte, len(payload))
		if _, err := io.ReadFull(c, got); err != nil {
			t.Fatalf("client %d read: %v", i+1, err)
		}
		if !bytes.Equal(got, payload) {
			t.Fatalf("client %d received mismatched payload", i+1)
		}
	}
}

func TestLocalSRTServerDisconnectsClientsOnUpstreamDrop(t *testing.T) {
	port, err := getFreePort()
	if err != nil {
		t.Fatalf("get free port: %v", err)
	}
	srv, err := startLocalSRTServer(port)
	if err != nil {
		t.Fatalf("startLocalSRTServer: %v", err)
	}
	defer srv.Close()
	srv.Write([]byte("upstream ready"))

	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	c, err := srt.Dial("srt", addr, newSRTConfig())
	if err != nil {
		t.Fatalf("dial local SRT: %v", err)
	}
	defer c.Close()

	deadline := time.Now().Add(2 * time.Second)
	for srv.SubscriberCount() < 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}

	srv.DisconnectClients()
	if got := srv.SubscriberCount(); got != 0 {
		t.Fatalf("SubscriberCount after disconnect = %d, want 0", got)
	}

	if err := c.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatalf("set deadline: %v", err)
	}
	buf := make([]byte, 1316)
	if _, err := c.Read(buf); err == nil {
		t.Fatal("expected client Read to fail after DisconnectClients")
	}
}

func TestFanoutWriterMirrorsToSecondary(t *testing.T) {
	var primaryBuf, secondaryBuf bytes.Buffer
	fw := fanoutWriter{primary: &primaryBuf, secondary: &secondaryBuf}
	msg := []byte("hello-stream")
	if _, err := fw.Write(msg); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if !bytes.Equal(primaryBuf.Bytes(), msg) || !bytes.Equal(secondaryBuf.Bytes(), msg) {
		t.Fatalf("fanout mismatch: primary=%q secondary=%q", primaryBuf.String(), secondaryBuf.String())
	}

	// Primary error is propagated while secondary still receives the chunk.
	wantErr := errors.New("connection refused")
	secondaryBuf.Reset()
	fwErr := fanoutWriter{
		primary:   funcWriter(func([]byte) (int, error) { return 0, wantErr }),
		secondary: &secondaryBuf,
	}
	if _, err := fwErr.Write(msg); !errors.Is(err, wantErr) {
		t.Fatalf("Write error = %v, want %v", err, wantErr)
	}
	if !bytes.Equal(secondaryBuf.Bytes(), msg) {
		t.Fatalf("secondary did not receive data when primary failed: %q", secondaryBuf.String())
	}
}

func waitForSubscribers(t *testing.T, srv *localSRTServer, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if srv.SubscriberCount() == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("subscribers=%d want %d", srv.SubscriberCount(), want)
}

func TestLocalSRTAdmissionAndIdlePeerCleanup(t *testing.T) {
	port, err := getFreePort()
	if err != nil {
		t.Fatal(err)
	}
	var out downstreamStats
	udp, srv, err := openDownstreams("", port, &out)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	if udp != nil {
		t.Fatal("unexpected UDP output")
	}
	w := fanoutWriter{secondary: srv}
	dial := func(accept bool) srt.Conn {
		t.Helper()
		c, err := srt.Dial("srt", srv.addr, newSRTConfig())
		if !accept {
			if err == nil {
				c.Close()
				t.Fatal("accepted without upstream data")
			}
			return nil
		}
		if err != nil {
			t.Fatal(err)
		}
		waitForSubscribers(t, srv, 1)
		return c
	}
	dial(false)
	w.Write([]byte("started"))
	for i := 0; i < 3; i++ {
		c := dial(true)
		c.Close()
		waitForSubscribers(t, srv, 0)
	}
	srv.DisconnectClients()
	dial(false)
	w.Write([]byte("restarted"))
	c := dial(true)
	defer c.Close()
	if snap := out.snapshot().SRT; !snap.Active || snap.Subscribers != 1 {
		t.Fatalf("snapshot: %+v", snap)
	}
}

func TestLocalSRTSlowSubscriberIsolated(t *testing.T) {
	slow := &localSRTSubscriber{ch: make(chan []byte, 1)}
	fast := &localSRTSubscriber{ch: make(chan []byte, 1)}
	s := &localSRTServer{subs: map[*localSRTSubscriber]struct{}{slow: {}, fast: {}}}
	for i := 0; i < 5; i++ {
		b := []byte{byte(i)}
		s.Write(b)
		b[0] = 99
		if got := (<-fast.ch)[0]; got != byte(i) {
			t.Fatalf("fast client got %d", got)
		}
	}
	if slow.drops != 4 || fast.drops != 0 || s.snapshot().Dropped != 4 {
		t.Fatalf("queue drops: slow=%d fast=%d total=%d", slow.drops, fast.drops, s.snapshot().Dropped)
	}
}

func TestLocalSRTBusyPort(t *testing.T) {
	busy, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	port := busy.LocalAddr().(*net.UDPAddr).Port
	var out downstreamStats
	udp, srv, err := openDownstreams("udp://127.0.0.1:5002", port, &out)
	if err != nil {
		t.Fatal(err)
	}
	defer udp.Close()
	defer srv.Close()
	if srv != nil || !out.snapshot().SRT.Unavailable {
		t.Fatal("expected UDP-only fallback")
	}
	if _, s, err := openDownstreams("", port, nil); err == nil {
		s.Close()
		t.Fatal("SRT-only startup succeeded with busy port")
	}
}
