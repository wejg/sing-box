package hysteria2

import (
	"errors"
	"net"
	"syscall"
	"testing"
	"time"

	N "github.com/sagernet/sing/common/network"
)

type scriptedConn struct {
	writes  int
	errors  []error
	payload [][]byte
}

type allocationFreeConn struct{ writes int }

func (c *allocationFreeConn) Read([]byte) (int, error)         { return 0, net.ErrClosed }
func (c *allocationFreeConn) Close() error                     { return nil }
func (c *allocationFreeConn) LocalAddr() net.Addr              { return testPacketAddr("local") }
func (c *allocationFreeConn) RemoteAddr() net.Addr             { return testPacketAddr("remote") }
func (c *allocationFreeConn) SetDeadline(time.Time) error      { return nil }
func (c *allocationFreeConn) SetReadDeadline(time.Time) error  { return nil }
func (c *allocationFreeConn) SetWriteDeadline(time.Time) error { return nil }
func (c *allocationFreeConn) Write(payload []byte) (int, error) {
	c.writes++
	return len(payload), nil
}

func (c *scriptedConn) Read([]byte) (int, error)         { return 0, net.ErrClosed }
func (c *scriptedConn) Close() error                     { return nil }
func (c *scriptedConn) LocalAddr() net.Addr              { return testPacketAddr("local") }
func (c *scriptedConn) RemoteAddr() net.Addr             { return testPacketAddr("remote") }
func (c *scriptedConn) SetDeadline(time.Time) error      { return nil }
func (c *scriptedConn) SetReadDeadline(time.Time) error  { return nil }
func (c *scriptedConn) SetWriteDeadline(time.Time) error { return nil }
func (c *scriptedConn) Write(payload []byte) (int, error) {
	index := c.writes
	c.writes++
	c.payload = append(c.payload, payload)
	if index < len(c.errors) && c.errors[index] != nil {
		return 0, c.errors[index]
	}
	return len(payload), nil
}

type testPacketAddr string

func (a testPacketAddr) Network() string { return "udp" }
func (a testPacketAddr) String() string  { return string(a) }

type scriptedPacketConn struct {
	scriptedConn
	addresses []net.Addr
}

func (c *scriptedPacketConn) ReadFrom([]byte) (int, net.Addr, error) {
	return 0, nil, net.ErrClosed
}

func (c *scriptedPacketConn) WriteTo(payload []byte, destination net.Addr) (int, error) {
	c.addresses = append(c.addresses, destination)
	return c.Write(payload)
}

func TestPacketReplicationConnectedWriteSucceedsWhenSecondaryOverflows(t *testing.T) {
	base := &scriptedConn{errors: []error{nil, syscall.ENOBUFS}}
	conn, err := NewConnectedPacketReplicationConn(base, PacketReplicationConfig{Enabled: true, Copies: 2})
	if err != nil {
		t.Fatal(err)
	}
	if conn.Upstream() != base {
		t.Fatal("connected replication did not expose the UDP socket upstream")
	}
	if _, ok := any(conn).(N.VectorisedWriter); !ok {
		t.Fatal("connected replication lost vectorised writer capability")
	}
	payload := []byte("media")
	if n, err := conn.Write(payload); err != nil || n != len(payload) {
		t.Fatalf("write n=%d err=%v", n, err)
	}
	if base.writes != 2 || len(base.payload) != 2 || &base.payload[0][0] != &payload[0] || &base.payload[1][0] != &payload[0] {
		t.Fatalf("writes=%d payload references were copied", base.writes)
	}
	snapshot := conn.Snapshot()
	if snapshot.PrimaryWriteSuccessTotal != 1 || snapshot.SecondaryWriteAttemptsTotal != 1 || snapshot.SecondaryWriteFailuresTotal != 1 || snapshot.BothWritesFailedTotal != 0 {
		t.Fatalf("snapshot=%+v", snapshot)
	}
}

func TestPacketReplicationConnectedWriteUsesSecondaryAfterPrimaryFailure(t *testing.T) {
	base := &scriptedConn{errors: []error{syscall.ENOBUFS, nil}}
	conn, err := NewConnectedPacketReplicationConn(base, PacketReplicationConfig{Enabled: true, Copies: 2})
	if err != nil {
		t.Fatal(err)
	}
	if n, err := conn.Write([]byte("media")); err != nil || n != len("media") {
		t.Fatalf("write n=%d err=%v", n, err)
	}
	if conn.Snapshot().PrimaryFailedSecondarySuccessTotal != 1 {
		t.Fatalf("snapshot=%+v", conn.Snapshot())
	}
}

func TestPacketReplicationConnectedWriteFailsWhenBothWritesFail(t *testing.T) {
	base := &scriptedConn{errors: []error{syscall.ENOBUFS, syscall.ENOBUFS}}
	conn, err := NewConnectedPacketReplicationConn(base, PacketReplicationConfig{Enabled: true, Copies: 2})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = conn.Write([]byte("media")); !errors.Is(err, syscall.ENOBUFS) {
		t.Fatalf("error=%v", err)
	}
	if conn.Snapshot().BothWritesFailedTotal != 1 {
		t.Fatalf("snapshot=%+v", conn.Snapshot())
	}
}

func TestPacketReplicationServerEnablesOnlyAuthenticatedPeer(t *testing.T) {
	base := &scriptedPacketConn{}
	conn, err := NewServerPacketReplicationConn(base, PacketReplicationConfig{Enabled: true, Copies: 2})
	if err != nil {
		t.Fatal(err)
	}
	peer := testPacketAddr("peer")
	other := testPacketAddr("other")
	if _, err = conn.WriteTo([]byte("before"), peer); err != nil {
		t.Fatal(err)
	}
	release := conn.EnablePeer(peer)
	if _, err = conn.WriteTo([]byte("during"), peer); err != nil {
		t.Fatal(err)
	}
	if _, err = conn.WriteTo([]byte("other"), other); err != nil {
		t.Fatal(err)
	}
	release()
	if _, err = conn.WriteTo([]byte("after"), peer); err != nil {
		t.Fatal(err)
	}
	if base.writes != 5 {
		t.Fatalf("writes=%d, want 5", base.writes)
	}
	if conn.Snapshot().AuthenticatedPeers != 0 {
		t.Fatalf("snapshot=%+v", conn.Snapshot())
	}
}

func TestPacketReplicationClientPacketConnAlwaysDuplicates(t *testing.T) {
	base := &scriptedPacketConn{scriptedConn: scriptedConn{errors: []error{nil, syscall.ENOBUFS}}}
	conn, err := NewClientPacketReplicationConn(base, PacketReplicationConfig{Enabled: true, Copies: 2})
	if err != nil {
		t.Fatal(err)
	}
	if conn.Upstream() != base {
		t.Fatal("packet replication did not expose the UDP socket upstream")
	}
	if _, ok := any(conn).(N.VectorisedPacketWriter); !ok {
		t.Fatal("packet replication lost vectorised packet writer capability")
	}
	peer := testPacketAddr("peer")
	if n, err := conn.WriteTo([]byte("media"), peer); err != nil || n != len("media") {
		t.Fatalf("write n=%d err=%v", n, err)
	}
	if base.writes != 2 || conn.Snapshot().SecondaryWriteFailuresTotal != 1 {
		t.Fatalf("writes=%d snapshot=%+v", base.writes, conn.Snapshot())
	}
}

func TestPacketReplicationRejectsUnsupportedCopies(t *testing.T) {
	if _, err := NewConnectedPacketReplicationConn(&scriptedConn{}, PacketReplicationConfig{Enabled: true, Copies: 3}); err == nil {
		t.Fatal("copies=3 was accepted")
	}
}

func TestPacketReplicationConnectedWriteAllocatesNoPerPacketMemory(t *testing.T) {
	base := &allocationFreeConn{}
	conn, err := NewConnectedPacketReplicationConn(base, PacketReplicationConfig{Enabled: true, Copies: 2})
	if err != nil {
		t.Fatal(err)
	}
	payload := make([]byte, 1400)
	allocations := testing.AllocsPerRun(1000, func() {
		if _, writeErr := conn.Write(payload); writeErr != nil {
			t.Fatal(writeErr)
		}
	})
	if allocations != 0 {
		t.Fatalf("allocations per replicated packet=%f, want 0", allocations)
	}
}
