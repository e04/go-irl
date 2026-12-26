package main

import (
	"fmt"
	"io"
	"log"
	"net"
	"strconv"
	"sync"

	srt "github.com/datarhei/gosrt"
)

const localSRTSubscriberQueue = 128

type localSRTSubscriber struct {
	conn    srt.Conn
	ch      chan []byte
	done    chan struct{}
	joining bool
	drops   uint64 // protected by localSRTServer.mu
}

// localSRTServer exposes a loopback-only SRT listener for local consumers such
// as obs-irl-source (or secondary recorders). Multiple subscribers may connect
// concurrently without blocking one another or the UDP output.
type localSRTServer struct {
	addr     string
	listener srt.Listener

	mu              sync.Mutex
	subs            map[*localSRTSubscriber]struct{}
	closed          bool
	active          bool
	generation      uint64
	dropped         uint64
	join            srtJoin
	transportStream bool
}

func startLocalSRTServer(port int) (*localSRTServer, error) {
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	s := &localSRTServer{
		addr: addr,
		subs: make(map[*localSRTSubscriber]struct{}),
	}

	ln, err := srt.Listen("srt", addr, newSRTConfig())
	if err != nil {
		return nil, fmt.Errorf("listen for local SRT output on %s: %w", addr, err)
	}
	s.listener = ln
	go s.serve()
	log.Printf("Local SRT output address: srt://%s?mode=caller", addr)
	return s, nil
}

func (s *localSRTServer) serve() {
	for {
		req, err := s.listener.Accept2()
		if err != nil {
			if err != srt.ErrListenerClosed {
				log.Printf("Local SRT listener stopped: %v", err)
				s.Close()
			}
			return
		}
		s.mu.Lock()
		active, gen := s.active && !s.closed, s.generation
		s.mu.Unlock()
		if !active || !isLoopbackAddr(req.RemoteAddr()) {
			req.Reject(srt.REJ_PEER)
			continue
		}
		conn, err := req.Accept()
		if err == nil {
			go s.handleSubscribe(conn, gen)
		}
	}
}

// A handshake may span both a disconnect and the start of a new stream.
func (s *localSRTServer) handleSubscribe(conn srt.Conn, generation uint64) {
	sub := &localSRTSubscriber{
		conn: conn,
		ch:   make(chan []byte, localSRTSubscriberQueue),
		done: make(chan struct{}),
	}

	s.mu.Lock()
	if s.closed || !s.active || s.generation != generation {
		s.mu.Unlock()
		_ = conn.Close()
		return
	}
	sub.joining = s.transportStream
	s.subs[sub] = struct{}{}
	count := len(s.subs)
	s.mu.Unlock()

	log.Printf("Local SRT client connected from %s (clients: %d)", conn.RemoteAddr(), count)
	defer func() {
		s.removeSubscriber(sub)
		_ = conn.Close()
		log.Printf("Local SRT client disconnected from %s (queue drops: %d)", conn.RemoteAddr(), sub.drops)
	}()

	// Detect peer shutdown even while no packets are being written.
	// This is a subscribe-only socket. Unexpected inbound data ends it too.
	go func() {
		if pkt, err := conn.ReadPacket(); err == nil {
			pkt.Decommission()
		}
		s.removeSubscriber(sub)
	}()
	for {
		select {
		case <-sub.done:
			return
		case pkt := <-sub.ch:
			if err := writeUDPChunks(conn, pkt); err != nil {
				return
			}
		}
	}
}

func (s *localSRTServer) removeSubscriber(sub *localSRTSubscriber) {
	s.mu.Lock()
	if _, ok := s.subs[sub]; ok {
		delete(s.subs, sub)
		close(sub.done)
	}
	s.mu.Unlock()
}

// Write broadcasts data to all connected local SRT subscribers without
// blocking. Slow subscribers drop packets rather than stalling the pipeline.
func (s *localSRTServer) Write(data []byte) (int, error) {
	if s == nil || len(data) == 0 {
		return len(data), nil
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return 0, io.ErrClosedPipe
	}
	// The first nonempty media write opens admission, even with no subscribers.
	if !s.active {
		s.transportStream = isMPEGTS(data)
	}
	s.active = true
	var start []byte
	if s.transportStream {
		waiting := false
		for sub := range s.subs {
			if sub.joining {
				waiting = true
				break
			}
		}
		start = s.join.observe(data, waiting)
	}
	var buf []byte
	for sub := range s.subs {
		var chunk []byte
		if sub.joining {
			if len(start) == 0 {
				continue
			}
			chunk = start
		} else {
			if buf == nil {
				buf = append([]byte(nil), data...)
			}
			chunk = buf
		}
		select {
		case sub.ch <- chunk:
			sub.joining = false
		default:
			sub.drops++
			s.dropped++
		}
	}
	s.mu.Unlock()
	return len(data), nil
}

// DisconnectClients closes all active local SRT subscriber connections so
// players like obs-irl-source receive an explicit connection-level disconnect
// event when the upstream SRT stream drops.
func (s *localSRTServer) DisconnectClients() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.active = false
	s.join = srtJoin{}
	s.generation++
	subs := make([]*localSRTSubscriber, 0, len(s.subs))
	for sub := range s.subs {
		delete(s.subs, sub)
		close(sub.done)
		subs = append(subs, sub)
	}
	s.mu.Unlock()

	for _, sub := range subs {
		_ = sub.conn.Close()
	}
}

type localSRTSnapshot struct {
	Active      bool
	Unavailable bool
	Subscribers int
	Dropped     uint64 // total chunks discarded across all subscriber queues
}

func (s *localSRTServer) snapshot() localSRTSnapshot {
	if s == nil {
		return localSRTSnapshot{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return localSRTSnapshot{Active: s.active, Unavailable: s.closed, Subscribers: len(s.subs), Dropped: s.dropped}
}

func (s *localSRTServer) SubscriberCount() int {
	return s.snapshot().Subscribers
}

func (s *localSRTServer) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.mu.Unlock()

	s.DisconnectClients()
	if s.listener != nil {
		s.listener.Close()
	}
	return nil
}

// fanoutWriter writes each chunk to primary (UDP, whose errors are reported to
// the caller/TUI) and mirrors it to an optional secondary writer (local SRT).
type fanoutWriter struct {
	primary   io.Writer
	secondary io.Writer
}

func (f fanoutWriter) Write(p []byte) (int, error) {
	if f.primary == nil {
		return f.secondary.Write(p)
	}
	n, err := f.primary.Write(p)
	if f.secondary != nil {
		_, _ = f.secondary.Write(p)
	}
	return n, err
}
