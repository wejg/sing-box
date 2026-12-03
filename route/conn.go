package route

import (
	"context"
	"io"
	"net"
	"net/netip"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/common/dialer"
	"github.com/sagernet/sing-box/common/sniff"
	"github.com/sagernet/sing-box/common/tlsfragment"
	"github.com/sagernet/sing-box/common/tlsspoof"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing/common"
	"github.com/sagernet/sing/common/buf"
	"github.com/sagernet/sing/common/bufio"
	"github.com/sagernet/sing/common/canceler"
	E "github.com/sagernet/sing/common/exceptions"
	"github.com/sagernet/sing/common/logger"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/common/x/list"
)

var _ adapter.ConnectionManager = (*ConnectionManager)(nil)

type ConnectionManager struct {
	logger      logger.ContextLogger
	access      sync.Mutex
	connections list.List[io.Closer]
}

func NewConnectionManager(logger logger.ContextLogger) *ConnectionManager {
	return &ConnectionManager{
		logger: logger,
	}
}

func (m *ConnectionManager) Start(stage adapter.StartStage) error {
	return nil
}

func (m *ConnectionManager) Count() int {
	m.access.Lock()
	defer m.access.Unlock()
	return m.connections.Len()
}

func (m *ConnectionManager) CloseAll() {
	m.access.Lock()
	var closers []io.Closer
	for element := m.connections.Front(); element != nil; {
		nextElement := element.Next()
		closers = append(closers, element.Value)
		m.connections.Remove(element)
		element = nextElement
	}
	m.access.Unlock()
	for _, closer := range closers {
		common.Close(closer)
	}
}

func (m *ConnectionManager) Close() error {
	m.CloseAll()
	return nil
}

func (m *ConnectionManager) TrackConn(conn net.Conn) net.Conn {
	m.access.Lock()
	element := m.connections.PushBack(conn)
	m.access.Unlock()
	return &trackedConn{
		Conn:    conn,
		manager: m,
		element: element,
	}
}

func (m *ConnectionManager) TrackPacketConn(conn net.PacketConn) net.PacketConn {
	m.access.Lock()
	element := m.connections.PushBack(conn)
	m.access.Unlock()
	return &trackedPacketConn{
		PacketConn: conn,
		manager:    m,
		element:    element,
	}
}

func (m *ConnectionManager) NewConnection(ctx context.Context, this N.Dialer, conn net.Conn, metadata adapter.InboundContext, onClose N.CloseHandlerFunc) {
	ctx = adapter.WithContext(ctx, &metadata)
	started := time.Now()
	setupStage := "dial"
	var (
		remoteConn net.Conn
		err        error
	)
	defer func() {
		result := "success"
		if err != nil {
			result = "failed"
		}
		m.logger.InfoContext(ctx, "[diag] event=connect_setup_end network=tcp scope=local_setup result=", result,
			" stage=", setupStage, " destination=", metadata.Destination, " elapsed_ms=", time.Since(started).Milliseconds(), " error=", err)
	}()
	if len(metadata.DestinationAddresses) > 0 || metadata.Destination.IsIP() {
		remoteConn, err = dialer.DialSerialNetwork(ctx, this, N.NetworkTCP, metadata.Destination, metadata.DestinationAddresses, metadata.NetworkStrategy, metadata.NetworkType, metadata.FallbackNetworkType, metadata.FallbackDelay)
	} else {
		remoteConn, err = this.DialContext(ctx, N.NetworkTCP, metadata.Destination)
	}
	if err != nil {
		var remoteString string
		if len(metadata.DestinationAddresses) > 0 {
			remoteString = "[" + strings.Join(common.Map(metadata.DestinationAddresses, netip.Addr.String), ",") + "]"
		} else {
			remoteString = metadata.Destination.String()
		}
		var dialerString string
		if outbound, isOutbound := this.(adapter.Outbound); isOutbound {
			dialerString = " using outbound/" + outbound.Type() + "[" + outbound.Tag() + "]"
		}
		err = E.Cause(err, "open connection to ", remoteString, dialerString)
		N.CloseOnHandshakeFailure(conn, onClose, err)
		m.logger.ErrorContext(ctx, "[diag] event=connect_failed stage=dial network=tcp error=", err)
		return
	}
	setupStage = "report_handshake"
	err = N.ReportConnHandshakeSuccess(conn, remoteConn)
	if err != nil {
		err = E.Cause(err, "report handshake success")
		remoteConn.Close()
		N.CloseOnHandshakeFailure(conn, onClose, err)
		m.logger.ErrorContext(ctx, "[diag] event=connect_failed stage=report_handshake network=tcp error=", err)
		return
	}
	if metadata.TLSFragment || metadata.TLSRecordFragment {
		remoteConn = tf.NewConn(remoteConn, ctx, metadata.TLSFragment, metadata.TLSRecordFragment, metadata.TLSFragmentFallbackDelay)
	}
	if metadata.TLSSpoof != "" {
		setupStage = "tls_spoof"
		spoofConn, spoofErr := tlsspoof.NewConn(remoteConn, metadata.TLSSpoofMethod, metadata.TLSSpoof)
		if spoofErr != nil {
			spoofErr = E.Cause(spoofErr, "tls_spoof setup")
			err = spoofErr
			remoteConn.Close()
			N.CloseOnHandshakeFailure(conn, onClose, spoofErr)
			m.logger.ErrorContext(ctx, "[diag] event=connect_failed stage=tls_spoof error=", spoofErr)
			return
		}
		remoteConn = spoofConn
	}
	serverFirst := sniff.Skip(&metadata)
	var done atomic.Bool
	summary := newConnectionSummary(metadata.Destination)
	summary.network = "tcp"
	conn = bufio.NewCounterConn(conn, nil, []N.CountFunc{summary.observeDownload})
	remoteConn = bufio.NewCounterConn(remoteConn, nil, []N.CountFunc{summary.observeUpload})
	setupStage = "upload_handshake"
	if err = m.kickWriteHandshake(ctx, conn, remoteConn, serverFirst, false, &done, onClose, summary); err != nil {
		return
	}
	setupStage = "download_handshake"
	if err = m.kickWriteHandshake(ctx, remoteConn, conn, serverFirst, true, &done, onClose, summary); err != nil {
		return
	}
	setupStage = "complete"
	go summary.monitor(ctx, m.logger)
	go m.connectionCopy(ctx, conn, remoteConn, false, &done, onClose, summary)
	go m.connectionCopy(ctx, remoteConn, conn, true, &done, onClose, summary)
}

func (m *ConnectionManager) NewPacketConnection(ctx context.Context, this N.Dialer, conn N.PacketConn, metadata adapter.InboundContext, onClose N.CloseHandlerFunc) {
	ctx = adapter.WithContext(ctx, &metadata)
	started := time.Now()
	setupStage := "dial"
	var (
		remotePacketConn   net.PacketConn
		remoteConn         net.Conn
		destinationAddress netip.Addr
		err                error
	)
	defer func() {
		result := "success"
		if err != nil {
			result = "failed"
		}
		m.logger.InfoContext(ctx, "[diag] event=connect_setup_end network=udp scope=local_setup result=", result,
			" stage=", setupStage, " destination=", metadata.Destination, " elapsed_ms=", time.Since(started).Milliseconds(), " error=", err)
	}()
	if metadata.UDPConnect {
		parallelDialer, isParallelDialer := this.(dialer.ParallelInterfaceDialer)
		if len(metadata.DestinationAddresses) > 0 {
			if isParallelDialer {
				remoteConn, err = dialer.DialSerialNetwork(ctx, parallelDialer, N.NetworkUDP, metadata.Destination, metadata.DestinationAddresses, metadata.NetworkStrategy, metadata.NetworkType, metadata.FallbackNetworkType, metadata.FallbackDelay)
			} else {
				remoteConn, err = N.DialSerial(ctx, this, N.NetworkUDP, metadata.Destination, metadata.DestinationAddresses)
			}
		} else if metadata.Destination.IsIP() {
			if isParallelDialer {
				remoteConn, err = dialer.DialSerialNetwork(ctx, parallelDialer, N.NetworkUDP, metadata.Destination, metadata.DestinationAddresses, metadata.NetworkStrategy, metadata.NetworkType, metadata.FallbackNetworkType, metadata.FallbackDelay)
			} else {
				remoteConn, err = this.DialContext(ctx, N.NetworkUDP, metadata.Destination)
			}
		} else {
			remoteConn, err = this.DialContext(ctx, N.NetworkUDP, metadata.Destination)
		}
		if err != nil {
			var remoteString string
			if len(metadata.DestinationAddresses) > 0 {
				remoteString = "[" + strings.Join(common.Map(metadata.DestinationAddresses, netip.Addr.String), ",") + "]"
			} else {
				remoteString = metadata.Destination.String()
			}
			var dialerString string
			if outbound, isOutbound := this.(adapter.Outbound); isOutbound {
				dialerString = " using outbound/" + outbound.Type() + "[" + outbound.Tag() + "]"
			}
			err = E.Cause(err, "open packet connection to ", remoteString, dialerString)
			N.CloseOnHandshakeFailure(conn, onClose, err)
			m.logger.ErrorContext(ctx, "[diag] event=connect_failed stage=dial network=udp error=", err)
			return
		}
		remotePacketConn = bufio.NewUnbindPacketConn(remoteConn)
		connRemoteAddr := M.AddrFromNet(remoteConn.RemoteAddr())
		if connRemoteAddr != metadata.Destination.Addr {
			destinationAddress = connRemoteAddr
		}
	} else {
		setupStage = "listen"
		if len(metadata.DestinationAddresses) > 0 {
			remotePacketConn, destinationAddress, err = dialer.ListenSerialNetworkPacket(ctx, this, metadata.Destination, metadata.DestinationAddresses, metadata.NetworkStrategy, metadata.NetworkType, metadata.FallbackNetworkType, metadata.FallbackDelay)
		} else if packetDialer, withDestination := this.(dialer.PacketDialerWithDestination); withDestination {
			remotePacketConn, destinationAddress, err = packetDialer.ListenPacketWithDestination(ctx, metadata.Destination)
		} else {
			remotePacketConn, err = this.ListenPacket(ctx, metadata.Destination)
		}
		if err != nil {
			var dialerString string
			if outbound, isOutbound := this.(adapter.Outbound); isOutbound {
				dialerString = " using outbound/" + outbound.Type() + "[" + outbound.Tag() + "]"
			}
			err = E.Cause(err, "listen packet connection using ", dialerString)
			N.CloseOnHandshakeFailure(conn, onClose, err)
			m.logger.ErrorContext(ctx, "[diag] event=connect_failed stage=listen network=udp destination=", metadata.Destination, " error=", err)
			return
		}
	}
	setupStage = "report_handshake"
	err = N.ReportPacketConnHandshakeSuccess(conn, remotePacketConn)
	if err != nil {
		conn.Close()
		remotePacketConn.Close()
		m.logger.ErrorContext(ctx, "[diag] event=connect_failed stage=report_handshake network=udp error=", err)
		return
	}
	if destinationAddress.IsValid() {
		var originDestination M.Socksaddr
		if metadata.RouteOriginalDestination.IsValid() {
			originDestination = metadata.RouteOriginalDestination
		} else {
			originDestination = metadata.Destination
		}
		if natConn, loaded := common.Cast[bufio.NATPacketConn](conn); loaded {
			natConn.UpdateDestination(destinationAddress)
		} else {
			destination := M.SocksaddrFrom(destinationAddress, metadata.Destination.Port)
			if metadata.Destination != destination {
				if metadata.UDPDisableDomainUnmapping {
					remotePacketConn = bufio.NewUnidirectionalNATPacketConn(bufio.NewPacketConn(remotePacketConn), destination, originDestination)
				} else {
					remotePacketConn = bufio.NewNATPacketConn(bufio.NewPacketConn(remotePacketConn), destination, originDestination)
				}
			} else if metadata.RouteOriginalDestination.IsValid() && metadata.RouteOriginalDestination != metadata.Destination {
				remotePacketConn = bufio.NewDestinationNATPacketConn(bufio.NewPacketConn(remotePacketConn), metadata.Destination, metadata.RouteOriginalDestination)
			}
		}
	} else if metadata.RouteOriginalDestination.IsValid() && metadata.RouteOriginalDestination != metadata.Destination {
		remotePacketConn = bufio.NewDestinationNATPacketConn(bufio.NewPacketConn(remotePacketConn), metadata.Destination, metadata.RouteOriginalDestination)
	}
	var udpTimeout time.Duration
	if metadata.UDPTimeout > 0 {
		udpTimeout = metadata.UDPTimeout
	} else {
		protocol := metadata.Protocol
		if protocol == "" {
			protocol = C.PortProtocols[metadata.Destination.Port]
		}
		if protocol != "" {
			udpTimeout = C.ProtocolTimeouts[protocol]
		}
	}
	if udpTimeout > 0 {
		ctx, conn = canceler.NewPacketConn(ctx, conn, udpTimeout)
		m.logger.InfoContext(ctx, "[diag] event=udp_timeout_config destination=", metadata.Destination,
			" requested_idle_timeout_ms=", udpTimeout.Milliseconds(), " sniffed_protocol=", metadata.Protocol)
	}
	var destination N.PacketConn = bufio.NewPacketConn(remotePacketConn)
	var done atomic.Bool
	summary := newConnectionSummary(metadata.Destination)
	summary.network = "udp"
	conn = bufio.NewCounterPacketConn(conn, nil, []N.CountFunc{summary.observeDownload})
	destination = bufio.NewCounterPacketConn(destination, nil, []N.CountFunc{summary.observeUpload})
	setupStage = "complete"
	go summary.monitor(ctx, m.logger)
	go m.packetConnectionCopy(ctx, conn, destination, false, &done, onClose, summary)
	go m.packetConnectionCopy(ctx, destination, conn, true, &done, onClose, summary)
}

// 每条连接一行关闭日志：字节数、耗时、先结束的方向和原因。
// 改动方：BoBoLink。定位"上行低/连接提前断"时，原来只有 inbound/outbound 两行开门日志，
// 没有任何一条记录连接结束时传了多少。
type connectionSummary struct {
	destination      string
	startedAt        time.Time
	upload           atomic.Int64
	download         atomic.Int64
	closeReason      atomic.Pointer[string]
	uploadReason     atomic.Pointer[string]
	downloadReason   atomic.Pointer[string]
	network          string
	observedUpload   atomic.Int64
	observedDownload atomic.Int64
	firstDownload    atomic.Int64
	finished         chan struct{}
}

func newConnectionSummary(destination M.Socksaddr) *connectionSummary {
	return &connectionSummary{
		destination: destination.String(),
		startedAt:   time.Now(),
		finished:    make(chan struct{}),
	}
}

func (s *connectionSummary) record(direction bool, bytes int64, err error) {
	if direction {
		s.download.Add(bytes)
	} else {
		s.upload.Add(bytes)
	}
	var reason string
	switch {
	case err == nil:
		reason = "eof"
	case E.IsTimeout(err):
		reason = "timeout: " + err.Error()
	case E.IsClosedOrCanceled(err):
		reason = "closed: " + err.Error()
	default:
		reason = "error: " + err.Error()
	}
	first := "upload " + reason
	if direction {
		s.downloadReason.Store(&reason)
	} else {
		s.uploadReason.Store(&reason)
	}
	if direction {
		first = "download " + reason
	}
	// 只保留先结束那个方向的原因：另一方向几乎总是被连带关闭。
	s.closeReason.CompareAndSwap(nil, &first)
}

func (s *connectionSummary) log(ctx context.Context, contextLogger logger.ContextLogger) {
	var reason string
	if first := s.closeReason.Load(); first != nil {
		reason = *first
	}
	upload, download := s.upload.Load(), s.download.Load()
	if s.network != "" {
		upload, download = s.observedUpload.Load(), s.observedDownload.Load()
	}
	contextLogger.InfoContext(ctx, "[diag] event=connection_closed up=", upload, "B down=", download,
		"B duration=", time.Since(s.startedAt).Round(time.Millisecond), " first=", reason, " destination=", s.destination, " network=", s.network, " first_down_ns=", s.firstDownload.Load(), " upload_end=", diagnosticReason(s.uploadReason.Load()), " download_end=", diagnosticReason(s.downloadReason.Load()), " context_error=", context.Cause(ctx))
	close(s.finished)
}

func (s *connectionSummary) isCompanionClose(direction bool, err error) bool {
	first := s.closeReason.Load()
	if first == nil {
		return false
	}
	otherEOF := "download eof"
	if direction {
		otherEOF = "upload eof"
	}
	return *first == otherEOF && isRemoteGracefulStreamClose(err)
}

func (m *ConnectionManager) connectionCopy(ctx context.Context, source net.Conn, destination net.Conn, direction bool, done *atomic.Bool, onClose N.CloseHandlerFunc, summary *connectionSummary) {
	bytesCopied, err := bufio.CopyWithIncreateBuffer(destination, source, bufio.DefaultIncreaseBufferAfter, bufio.DefaultBatchSize)
	summary.record(direction, bytesCopied, err)
	if err != nil {
		common.Close(source, destination)
	} else {
		destinationWriter, _ := N.UnwrapCountWriter(destination, nil)
		duplexDst, isDuplex := N.UnwrapWriter(destinationWriter).(N.WriteCloser)
		if isDuplex {
			err = duplexDst.CloseWrite()
			if err != nil {
				common.Close(source, destination)
			}
		} else {
			destination.Close()
		}
	}
	if done.Swap(true) {
		if onClose != nil {
			onClose(err)
		}
		common.Close(source, destination)
		summary.log(ctx, m.logger)
	}
	if !direction {
		if err == nil {
			m.logger.DebugContext(ctx, "connection upload finished")
		} else if !E.IsClosedOrCanceled(err) && !summary.isCompanionClose(direction, err) {
			m.logger.ErrorContext(ctx, "[diag] event=connection_end network=tcp direction=upload destination=", summary.destination, " copied_bytes=", bytesCopied, " error=", err, " context_error=", context.Cause(ctx))
		} else {
			m.logger.InfoContext(ctx, "[diag] event=connection_end network=tcp direction=upload destination=", summary.destination, " copied_bytes=", bytesCopied, " error=", err, " context_error=", context.Cause(ctx))
		}
	} else {
		if err == nil {
			m.logger.DebugContext(ctx, "connection download finished")
		} else if !E.IsClosedOrCanceled(err) && !summary.isCompanionClose(direction, err) {
			m.logger.ErrorContext(ctx, "[diag] event=connection_end network=tcp direction=download destination=", summary.destination, " copied_bytes=", bytesCopied, " error=", err, " context_error=", context.Cause(ctx))
		} else {
			m.logger.InfoContext(ctx, "[diag] event=connection_end network=tcp direction=download destination=", summary.destination, " copied_bytes=", bytesCopied, " error=", err, " context_error=", context.Cause(ctx))
		}
	}
}

func (m *ConnectionManager) kickWriteHandshake(ctx context.Context, source net.Conn, destination net.Conn, serverFirst bool, direction bool, done *atomic.Bool, onClose N.CloseHandlerFunc, summary *connectionSummary) error {
	if !N.NeedHandshakeForWrite(destination) {
		return nil
	}
	var (
		err          error
		wrotePayload bool
	)
	if serverFirst {
		_ = destination.SetWriteDeadline(time.Now().Add(C.ReadPayloadTimeout))
		_, err = destination.Write(nil)
		_ = destination.SetWriteDeadline(time.Time{})
	} else {
		var cachedBuffer *buf.Buffer
		sourceReader, readCounters := N.UnwrapCountReader(source, nil)
		destinationWriter, writeCounters := N.UnwrapCountWriter(destination, nil)
		if cachedReader, ok := sourceReader.(N.CachedReader); ok {
			cachedBuffer = cachedReader.ReadCached()
		}
		if cachedBuffer != nil {
			wrotePayload = true
			dataLen := cachedBuffer.Len()
			var written int
			written, err = destinationWriter.Write(cachedBuffer.Bytes())
			if direction {
				summary.download.Add(int64(written))
			} else {
				summary.upload.Add(int64(written))
			}
			cachedBuffer.Release()
			if err == nil {
				for _, counter := range readCounters {
					counter(int64(dataLen))
				}
				for _, counter := range writeCounters {
					counter(int64(dataLen))
				}
			}
		} else {
			_ = destination.SetWriteDeadline(time.Now().Add(C.ReadPayloadTimeout))
			_, err = destinationWriter.Write(nil)
			_ = destination.SetWriteDeadline(time.Time{})
		}
	}
	if err == nil {
		return nil
	}
	if !wrotePayload && (E.IsMulti(err, os.ErrInvalid, context.DeadlineExceeded, io.EOF) || E.IsTimeout(err)) {
		return nil
	}
	if !done.Swap(true) {
		if onClose != nil {
			onClose(err)
		}
	}
	common.Close(source, destination)
	if !direction {
		m.logger.ErrorContext(ctx, "[diag] event=connect_failed stage=upload_handshake error=", err)
	} else {
		m.logger.ErrorContext(ctx, "[diag] event=connect_failed stage=download_handshake error=", err)
	}
	return err
}

func (m *ConnectionManager) packetConnectionCopy(ctx context.Context, source N.PacketReader, destination N.PacketWriter, direction bool, done *atomic.Bool, onClose N.CloseHandlerFunc, summary *connectionSummary) {
	bytesCopied, err := bufio.CopyPacket(destination, source)
	summary.record(direction, bytesCopied, err)
	if !direction {
		if err == nil {
			m.logger.DebugContext(ctx, "packet upload finished")
		} else if E.IsClosedOrCanceled(err) {
			m.logger.InfoContext(ctx, "[diag] event=connection_end network=udp direction=upload destination=", summary.destination, " copied_bytes=", bytesCopied, " error=", err, " context_error=", context.Cause(ctx))
		} else {
			m.logger.InfoContext(ctx, "[diag] event=connection_end network=udp direction=upload destination=", summary.destination, " copied_bytes=", bytesCopied, " error=", err, " context_error=", context.Cause(ctx))
		}
	} else {
		if err == nil {
			m.logger.DebugContext(ctx, "packet download finished")
		} else if E.IsClosedOrCanceled(err) {
			m.logger.InfoContext(ctx, "[diag] event=connection_end network=udp direction=download destination=", summary.destination, " copied_bytes=", bytesCopied, " error=", err, " context_error=", context.Cause(ctx))
		} else {
			m.logger.InfoContext(ctx, "[diag] event=connection_end network=udp direction=download destination=", summary.destination, " copied_bytes=", bytesCopied, " error=", err, " context_error=", context.Cause(ctx))
		}
	}
	if !done.Swap(true) {
		if onClose != nil {
			onClose(err)
		}
	} else {
		summary.log(ctx, m.logger)
	}
	common.Close(source, destination)
}

type trackedConn struct {
	net.Conn
	manager *ConnectionManager
	element *list.Element[io.Closer]
}

func (c *trackedConn) Close() error {
	c.manager.access.Lock()
	c.manager.connections.Remove(c.element)
	c.manager.access.Unlock()
	return c.Conn.Close()
}

func (c *trackedConn) Upstream() any {
	return c.Conn
}

func (c *trackedConn) ReaderReplaceable() bool {
	return true
}

func (c *trackedConn) WriterReplaceable() bool {
	return true
}

type trackedPacketConn struct {
	net.PacketConn
	manager *ConnectionManager
	element *list.Element[io.Closer]
}

func (c *trackedPacketConn) Close() error {
	c.manager.access.Lock()
	c.manager.connections.Remove(c.element)
	c.manager.access.Unlock()
	return c.PacketConn.Close()
}

func (c *trackedPacketConn) Upstream() any {
	return bufio.NewPacketConn(c.PacketConn)
}

func (c *trackedPacketConn) ReaderReplaceable() bool {
	return true
}

func (c *trackedPacketConn) WriterReplaceable() bool {
	return true
}
