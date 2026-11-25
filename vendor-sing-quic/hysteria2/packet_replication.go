package hysteria2

import (
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"

	"github.com/sagernet/sing/common/buf"
	"github.com/sagernet/sing/common/bufio"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

type PacketReplicationConfig struct {
	Enabled bool
	Copies  int
}

func (c PacketReplicationConfig) resolvedCopies() (int, error) {
	if !c.Enabled {
		return 1, nil
	}
	if c.Copies == 0 {
		return 2, nil
	}
	if c.Copies != 1 && c.Copies != 2 {
		return 0, errors.New("packet replication copies must be 1 or 2")
	}
	return c.Copies, nil
}

type PacketReplicationSnapshot struct {
	PrimaryWriteSuccessTotal           uint64 `json:"primary_write_success_total"`
	SecondaryWriteAttemptsTotal        uint64 `json:"secondary_write_attempts_total"`
	SecondaryWriteSuccessTotal         uint64 `json:"secondary_write_success_total"`
	SecondaryWriteFailuresTotal        uint64 `json:"secondary_write_failures_total"`
	PrimaryFailedSecondarySuccessTotal uint64 `json:"primary_failed_secondary_success_total"`
	BothWritesFailedTotal              uint64 `json:"both_writes_failed_total"`
	AuthenticatedPeers                 int    `json:"authenticated_peers"`
}

type packetReplicationCounters struct {
	primarySuccess         atomic.Uint64
	secondaryAttempts      atomic.Uint64
	secondarySuccess       atomic.Uint64
	secondaryFailures      atomic.Uint64
	primaryFailedSecondary atomic.Uint64
	bothFailed             atomic.Uint64
}

func (c *packetReplicationCounters) snapshot(authenticatedPeers int) PacketReplicationSnapshot {
	return PacketReplicationSnapshot{
		PrimaryWriteSuccessTotal:           c.primarySuccess.Load(),
		SecondaryWriteAttemptsTotal:        c.secondaryAttempts.Load(),
		SecondaryWriteSuccessTotal:         c.secondarySuccess.Load(),
		SecondaryWriteFailuresTotal:        c.secondaryFailures.Load(),
		PrimaryFailedSecondarySuccessTotal: c.primaryFailedSecondary.Load(),
		BothWritesFailedTotal:              c.bothFailed.Load(),
		AuthenticatedPeers:                 authenticatedPeers,
	}
}

func normalizePacketWrite(length, expected int, err error) error {
	if err != nil {
		return err
	}
	if length != expected {
		return io.ErrShortWrite
	}
	return nil
}

func replicationWriteResult(expected int, primaryErr, secondaryErr error, counters *packetReplicationCounters) (int, error) {
	if primaryErr == nil {
		counters.primarySuccess.Add(1)
	}
	if secondaryErr == nil {
		counters.secondarySuccess.Add(1)
	} else {
		counters.secondaryFailures.Add(1)
	}
	if primaryErr == nil || secondaryErr == nil {
		if primaryErr != nil {
			counters.primaryFailedSecondary.Add(1)
		}
		return expected, nil
	}
	counters.bothFailed.Add(1)
	return 0, errors.Join(primaryErr, secondaryErr)
}

type ConnectedPacketReplicationConn struct {
	net.Conn
	copies       int
	counters     packetReplicationCounters
	vectorWriter N.VectorisedWriter
}

func NewConnectedPacketReplicationConn(conn net.Conn, config PacketReplicationConfig) (*ConnectedPacketReplicationConn, error) {
	if conn == nil {
		return nil, net.ErrClosed
	}
	copies, err := config.resolvedCopies()
	if err != nil {
		return nil, err
	}
	wrapped := &ConnectedPacketReplicationConn{Conn: conn, copies: copies}
	wrapped.vectorWriter, _ = bufio.CreateVectorisedWriter(conn)
	return wrapped, nil
}

func (c *ConnectedPacketReplicationConn) Upstream() any { return c.Conn }

func (c *ConnectedPacketReplicationConn) Write(payload []byte) (int, error) {
	primaryLength, primaryErr := c.Conn.Write(payload)
	primaryErr = normalizePacketWrite(primaryLength, len(payload), primaryErr)
	if c.copies == 1 {
		if primaryErr == nil {
			c.counters.primarySuccess.Add(1)
			return len(payload), nil
		}
		return primaryLength, primaryErr
	}
	c.counters.secondaryAttempts.Add(1)
	secondaryLength, secondaryErr := c.Conn.Write(payload)
	secondaryErr = normalizePacketWrite(secondaryLength, len(payload), secondaryErr)
	return replicationWriteResult(len(payload), primaryErr, secondaryErr, &c.counters)
}

func (c *ConnectedPacketReplicationConn) Snapshot() PacketReplicationSnapshot {
	return c.counters.snapshot(0)
}

func replicationVectorWrite(write func() error, copies int, counters *packetReplicationCounters) error {
	primaryErr := write()
	if copies == 1 {
		if primaryErr == nil {
			counters.primarySuccess.Add(1)
		}
		return primaryErr
	}
	counters.secondaryAttempts.Add(1)
	secondaryErr := write()
	_, err := replicationWriteResult(0, primaryErr, secondaryErr, counters)
	return err
}

func (c *ConnectedPacketReplicationConn) WriteVectorised(buffers []*buf.Buffer) error {
	if c.vectorWriter == nil {
		return errors.New("packet replication vector writer is unavailable")
	}
	return replicationVectorWrite(func() error { return c.vectorWriter.WriteVectorised(buffers) }, c.copies, &c.counters)
}

type ServerPacketReplicationConn struct {
	net.PacketConn
	copies       int
	counters     packetReplicationCounters
	peerLock     sync.RWMutex
	peers        map[string]int
	vectorWriter N.VectorisedPacketWriter
}

type ClientPacketReplicationConn struct {
	net.PacketConn
	copies       int
	counters     packetReplicationCounters
	vectorWriter N.VectorisedPacketWriter
}

func NewClientPacketReplicationConn(conn net.PacketConn, config PacketReplicationConfig) (*ClientPacketReplicationConn, error) {
	if conn == nil {
		return nil, net.ErrClosed
	}
	copies, err := config.resolvedCopies()
	if err != nil {
		return nil, err
	}
	wrapped := &ClientPacketReplicationConn{PacketConn: conn, copies: copies}
	wrapped.vectorWriter, _ = bufio.CreateVectorisedPacketWriter(conn)
	return wrapped, nil
}

func (c *ClientPacketReplicationConn) Upstream() any { return c.PacketConn }

func (c *ClientPacketReplicationConn) WriteTo(payload []byte, destination net.Addr) (int, error) {
	primaryLength, primaryErr := c.PacketConn.WriteTo(payload, destination)
	primaryErr = normalizePacketWrite(primaryLength, len(payload), primaryErr)
	if c.copies == 1 {
		if primaryErr == nil {
			c.counters.primarySuccess.Add(1)
			return len(payload), nil
		}
		return primaryLength, primaryErr
	}
	c.counters.secondaryAttempts.Add(1)
	secondaryLength, secondaryErr := c.PacketConn.WriteTo(payload, destination)
	secondaryErr = normalizePacketWrite(secondaryLength, len(payload), secondaryErr)
	return replicationWriteResult(len(payload), primaryErr, secondaryErr, &c.counters)
}

func (c *ClientPacketReplicationConn) Snapshot() PacketReplicationSnapshot {
	return c.counters.snapshot(0)
}

func (c *ClientPacketReplicationConn) WriteVectorisedPacket(buffers []*buf.Buffer, destination M.Socksaddr) error {
	if c.vectorWriter == nil {
		return errors.New("packet replication vector packet writer is unavailable")
	}
	return replicationVectorWrite(func() error { return c.vectorWriter.WriteVectorisedPacket(buffers, destination) }, c.copies, &c.counters)
}

func NewServerPacketReplicationConn(conn net.PacketConn, config PacketReplicationConfig) (*ServerPacketReplicationConn, error) {
	if conn == nil {
		return nil, net.ErrClosed
	}
	copies, err := config.resolvedCopies()
	if err != nil {
		return nil, err
	}
	wrapped := &ServerPacketReplicationConn{PacketConn: conn, copies: copies, peers: make(map[string]int)}
	wrapped.vectorWriter, _ = bufio.CreateVectorisedPacketWriter(conn)
	return wrapped, nil
}

func (c *ServerPacketReplicationConn) Upstream() any { return c.PacketConn }

func packetReplicationPeerKey(peer net.Addr) string {
	if peer == nil {
		return ""
	}
	return peer.Network() + "\x00" + peer.String()
}

func (c *ServerPacketReplicationConn) EnablePeer(peer net.Addr) func() {
	key := packetReplicationPeerKey(peer)
	if c == nil || c.copies != 2 || key == "" {
		return func() {}
	}
	c.peerLock.Lock()
	c.peers[key]++
	c.peerLock.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			c.peerLock.Lock()
			if c.peers[key] <= 1 {
				delete(c.peers, key)
			} else {
				c.peers[key]--
			}
			c.peerLock.Unlock()
		})
	}
}

func (c *ServerPacketReplicationConn) peerEnabled(peer net.Addr) bool {
	if c == nil || c.copies != 2 {
		return false
	}
	key := packetReplicationPeerKey(peer)
	c.peerLock.RLock()
	enabled := c.peers[key] > 0
	c.peerLock.RUnlock()
	return enabled
}

func (c *ServerPacketReplicationConn) WriteTo(payload []byte, destination net.Addr) (int, error) {
	primaryLength, primaryErr := c.PacketConn.WriteTo(payload, destination)
	primaryErr = normalizePacketWrite(primaryLength, len(payload), primaryErr)
	if !c.peerEnabled(destination) {
		if primaryErr == nil {
			c.counters.primarySuccess.Add(1)
			return len(payload), nil
		}
		return primaryLength, primaryErr
	}
	c.counters.secondaryAttempts.Add(1)
	secondaryLength, secondaryErr := c.PacketConn.WriteTo(payload, destination)
	secondaryErr = normalizePacketWrite(secondaryLength, len(payload), secondaryErr)
	return replicationWriteResult(len(payload), primaryErr, secondaryErr, &c.counters)
}

func (c *ServerPacketReplicationConn) Snapshot() PacketReplicationSnapshot {
	c.peerLock.RLock()
	peers := len(c.peers)
	c.peerLock.RUnlock()
	return c.counters.snapshot(peers)
}

func (c *ServerPacketReplicationConn) WriteVectorisedPacket(buffers []*buf.Buffer, destination M.Socksaddr) error {
	if c.vectorWriter == nil {
		return errors.New("packet replication vector packet writer is unavailable")
	}
	copies := 1
	if c.peerEnabled(destination.UDPAddr()) {
		copies = c.copies
	}
	return replicationVectorWrite(func() error { return c.vectorWriter.WriteVectorisedPacket(buffers, destination) }, copies, &c.counters)
}
