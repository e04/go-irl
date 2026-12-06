package main

import (
	"sync"

	srt "github.com/datarhei/gosrt"
	"github.com/datarhei/gosrt/circular"
	"github.com/datarhei/gosrt/packet"
)

// deliveryCounts are accumulated over one SRT connection.
type deliveryCounts struct {
	// Packets gosrt handed to the application.
	Delivered uint64 `json:"delivered"`
	// Packets gosrt gave up on: never received before their play time,
	// dropped by the sender, or dropped from a full read queue. gosrt counts
	// none of these in its statistics; they show up only as gaps in the
	// sequence numbers it delivers.
	Skipped uint64 `json:"skipped"`
}

// deliveryConn counts what ReadPacket delivers. Read on it is not counted, so
// read through ReadPacket only.
type deliveryConn struct {
	srt.Conn

	mu      sync.Mutex
	counts  deliveryCounts
	next    circular.Number
	started bool
}

func newDeliveryConn(conn srt.Conn) *deliveryConn {
	return &deliveryConn{Conn: conn}
}

func (c *deliveryConn) ReadPacket() (packet.Packet, error) {
	p, err := c.Conn.ReadPacket()
	if err == nil {
		c.observe(p.Header().PacketSequenceNumber)
	}
	return p, err
}

func (c *deliveryConn) observe(seq circular.Number) {
	c.mu.Lock()
	defer c.mu.Unlock()
	// gosrt's ReadPacket fails instead of returning an older sequence number,
	// so seq is never behind next.
	if c.started && seq.Gt(c.next) {
		c.counts.Skipped += uint64(c.next.Distance(seq))
	}
	c.counts.Delivered++
	c.next = seq.Inc()
	c.started = true
}

func (c *deliveryConn) deliveryCounts() *deliveryCounts {
	c.mu.Lock()
	defer c.mu.Unlock()
	counts := c.counts
	return &counts
}
