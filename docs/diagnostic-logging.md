# BoBoLink diagnostic logging

Existing info-level DNS, inbound, outbound, and network logs remain available.
Search `[diag]` in `singbox.log` for the additional events. Error-level events
also remain visible with the configured level set to info.

| Event | Meaning |
| --- | --- |
| connect_failed | Business connection setup failure, stage and original error |
| connect_setup_end | Local setup result, stage, elapsed time and original error; does not confirm remote target reachability |
| quic_connect_start / quic_connect_failed | One shared HY2 tunnel attempt, server, elapsed time and error |
| quic_connected / quic_cc | HY2 authentication succeeded, remote endpoint, UDP support, congestion algorithm |
| tunnel_bind | Associates the existing contextual business connection ID with tunnel_id and stream_id/session_id |
| connection_progress | Five-second interval and cumulative bytes; first idle interval retained, consecutive idle intervals suppressed, traffic recovery retained |
| connection_closed | Both directions have finished; total bytes, forwarding duration, first end and both direction results |
| connection_end | Existing TCP/UDP error or cancellation branch, direction, destination, copied bytes and original error; visible at info without waiting for the other direction |
| quic_stats | Client/server BBR or Brutal sender statistics; `role` identifies the side, `cc` identifies the algorithm |
| quic_traffic | Client/server tunnel sent/received bytes and rates, RTT and local sender declared-loss deltas; final snapshot on shutdown |
| hy2_tcp_request | Client request submission or write failure; server request parsing result, peer, stream and destination |
| hy2_tcp_response | Client observed server acceptance/rejection or response-read failure; server response write result and original target-handshake error |
| hy2_tcp_closed | Explicit stream close result; does not identify why the remote application stopped streaming |
| hy2_udp_session | Server UDP session creation, peer, session ID and destination for correlation with client tunnel_bind |
| dns_exchange | Actual transport query, upstream tag/type, question, elapsed time, numeric response code and original error; sync and async covered |
| route_selected | TCP/UDP route choice, rule, sniffed domain/protocol and selected outbound tag/type |
| port_hop_dial | HY2 hopping socket dial result, selected address, initial vs subsequent attempt; successful UDP dial does not prove remote reachability or completed switching |
| core_start | Version, available VCS revision/dirty state, Go/platform and log level |
| runtime_stats | Every minute: tracked connection count, goroutines, Go heap and runtime memory |
| udp_local_anomaly | Five-second aggregation of local receive queue overflow, unknown/closed sessions, invalid datagrams and send errors; remaining counts flushed on tunnel shutdown |
| quic_closed | Transport termination and, when available, the locally recorded close cause |
| quic_stream_open_failed | Existing HY2 OpenStream failure, tunnel, destination and original error |
| udp_session_rejected | UDP disabled by the existing client configuration or server response |
| udp_receive_end | Existing HY2 datagram receive loop ended, including normal shutdown; original receive error |
| udp_receive_failed | Existing HY2 message decode failure, datagram length and original error, without packet contents |
| route_failed | `stage=fakeip_lookup`: missing mapping, source, destination and network before the unchanged route failure |
| fakeip_sniff_override | Opt-in TUN FakeIP conflict override: original fake address, mapped destination and sniffed domain; only this connection changes |
| udp_timeout_config | Idle timeout requested by the route for this UDP session; does not assert that the session timed out |
| quic_auth_start | Existing HY2 authentication attempt and the configured handshake deadline |
| quic_connect_cancelled | Client lifetime code canceled an existing connection attempt; original caller-supplied cause |
| quic_close_requested | Explicit client close/idle cleanup or existing server close path; original cause when available |
| quic_http3_end | Server HTTP/3 handler returned; peer and original result, which can also describe normal closure |
| hy2_request_failed | Server-side TCP request parsing/handling failure, stage, stream ID, peer and original error |

`connection_end` and `connection_closed` also include `context_error`, the context's
existing cancellation cause at the time of logging. For example, an I/O operation
can report a closed pipe while the context records a deadline. A nil value means
the context had no cancellation cause at that moment; it does not prove the
network was healthy. A cancellation can be a consequence of another failure, so
it is not automatically the initial cause. `requested_idle_timeout_ms` is the
route's requested value; an existing wrapper may already enforce a shorter one.

`quic_connect_start` includes local timeout/window/PMTU settings; configured idle
timeout is not the final negotiated timeout. `quic_connected` includes client
send/receive settings and the server's advertised receive rate/auto flag, all
rates explicitly in bytes per second. These are configuration/negotiation values,
not measured throughput. Use the existing `quic_cc` line for the selected algorithm
and its rate. `quic_traffic` adds packet-count deltas, cumulative sender loss and
the existing minimum RTT / RTT mean-deviation snapshots. The BBR/Brutal callback
observer counts declared-lost bytes and packets once per extended congestion
event and forwards the original event unchanged. This avoids quic-go's built-in
loss counters, which are not updated for external controllers. The observer
performs no logging in the callback; the existing five-second traffic sampler
reads atomic totals. `loss_source=cc_callback` and
`loss_semantics=local_sender_declared` identify this cumulative declaration count;
late acknowledgements do not subtract earlier declarations. An unavailable
observer is logged as `unavailable`, never as a fabricated zero. These sender
totals do not measure receive-side loss or final end-to-end loss.

`connect_setup_end scope=local_setup result=success` means the local setup path
returned successfully. In HY2, opening a local QUIC stream does not yet mean the
server connected to the requested target. `hy2_tcp_request status=submitted`
means its write was accepted locally; `hy2_tcp_response role=client status=accepted`
requires reading the server's successful protocol response. This still does not
prove an HTTP request or video playback succeeded. A server rejection preserves
the original handshake error. Stage logs are emitted once per stream, not once
per payload write, and include no payload or authentication contents.

A remote QUIC stream cancellation with code zero is retained at info when the
other direction has already ended with EOF. An independent cancellation or a
nonzero stream code retains its error severity. The original error and both
direction results remain in the log; copy errors and closure behavior do not
change.

Server events appear only on a server running the modified core. The server peer
address and QUIC stream ID are available without adding a new connection field;
client/server process-local tunnel IDs still cannot be equated. `quic_close_requested`
describes the call site shown, not every possible automatic teardown. Reused idle
cleanup, a user disconnect and a network update must not be labeled network loss.

The added QUIC tracer, per-read/write timing, per-session drop counter, one-second
stall detector and UDP diagnostic-ID field have been removed. Existing five-second
progress and congestion logs remain. The events above report existing error paths;
they do not infer a playback stall, its cause, or downstream loss from packet-number
gaps. In particular, an idle or deliberately canceled flow can end normally with
a cancellation error. Correlate these events with the existing close summary.

Business counters measure bytes accepted by the copy/write path, not application
receipt at the remote endpoint. Forwarding duration excludes initial dialing;
`first_down_ns` is time since forwarding setup until the first downstream byte
was counted (zero means none observed). A progress line with zero bytes is an
observation of inactivity, not proof of a network stall.

`quic_stats` is event-driven and emits at most once every five seconds. Quiet
intervals without losses can be omitted. No line does not prove a disconnect.
Its loss percentage is lost bytes / (acked bytes + lost bytes) processed in the
interval, not end-to-end UDP loss. These bytes can refer to packets sent in an
earlier interval. RTT/window/mode are snapshots; bandwidth is an estimate.
Brutal logs configured and pacing rates plus the ACK compensation ratio, not a
bandwidth estimate. Its loss percentage uses the same interval byte denominator;
`ack_ratio` is the algorithm's bounded compensation value, not raw delivery rate.
Server `quic_stats` requires deployment of this modified sing-quic on the server.
Client and server tunnel IDs are process-local and are not interchangeable.
The server also emits five-second `quic_traffic` and a final close snapshot.
Correlate peer address, stream/session ID and destination within the same QUIC
connection and time window; reconnects can reuse stream/session numbers.

`quic_traffic` includes QUIC framing, retransmissions and duplicate data, but
excludes outer UDP/IP framing. It is not application goodput. Loss deltas describe
the local sender's declarations from the installed controller's callbacks;
they do not measure downstream loss. Receive throughput is an observation of what
arrived, not available capacity. A final snapshot includes cumulative counters.

`dns_exchange` excludes cache hits and rule-synthesized responses; existing DNS
logs remain intact. `rcode=-1` means no DNS response code was available. Each
transport attempt is logged, including attempts canceled by DNS racing.
This diagnostic overrides the dialer's debug-level context locally to info,
preserving the connection ID and the original context. The global log threshold
still applies: info shows it, warning suppresses it.
An empty route rule denotes default routing; route_selected covers the ordinary
TCP/UDP forwarding path, not DNS hijacking, rejection or native flow offload.

`runtime_stats` memory is Go runtime memory, not process RSS or the iOS memory
limit. Tracked connections are the manager's tracked sockets, not a count of
applications or a separate TCP/UDP business-session count. These samples alone
cannot prove a jetsam kill. Build revision can be unknown when build metadata is
stripped; core_start is emitted after successful startup. HY2 settings (algorithm,
profile, initial QUIC packet size, hopping/obfuscation flags) appear at tunnel setup;
passwords and full configurations are never logged.

`udp_local_anomaly` counts only instrumented local HY2 paths. Queue-full counts
complete messages; session counters count datagrams. Unknown sessions can be
late packets after normal session closure. Recoverable DATAGRAM-too-large
signals used for fragmentation are excluded from send_errors. This does not
measure quic-go internal receive queue loss or incomplete fragment expiration.

Use contextual IDs to find a TikTok domain's connection and its tunnel binding,
then correlate progress, QUIC stats, DNS and network events by timestamp.
All applications sharing a tunnel contribute to its QUIC statistics. Encrypted
video resolution/codec decisions and server-to-origin behavior are not visible.

Build and install the modified Libbox before collecting logs. Source tests do
not validate device overhead. Each active business connection adds up to twelve
progress lines per minute while traffic continues and a timer goroutine. Repeated
idle lines and the redundant connection_io_end event are suppressed; closure
still records both direction results and existing error logs remain.
Do not log credentials, full configuration, or payload contents.

## Bounded seven-day retention

BoBoLink configures `level=info`, `compact=true`, `retention_days=7`,
`max_file_bytes=8388608`, and `max_total_bytes=134217728` on the file logger.
The retention options are opt-in and require a file output. The active file keeps
its name; closed segments are named `singbox.log.YYYYMMDDTHHMMSS.fffffffffZ` in UTC.
Rotation happens at UTC day changes or the segment size limit. Startup and minute
maintenance remove expired segments; the total byte limit deletes the oldest
segments first, even when they are less than seven days old. An unbounded legacy
active log is archived before applying these limits. Retention metadata records
capacity eviction and overlarge log records, so neither the client nor support
should assume seven complete days survived. No directory or unrelated file is
removed. Only the writer rotates the live core file.

Compact mode retains existing info-level DNS, route and connection context.
For repeated `connect_failed` and `connection_end` events with the same error,
target, stage and direction within ten seconds, it emits the first line and a
`log_repeat` summary containing total occurrences, first/last times, first/last
connection IDs and the last original message. Counts include the first line;
they must not be added to the first occurrence again. Different errors and
targets remain separate, table overflow passes new messages through, and Close
flushes pending summaries. Debug/trace records are filtered before platform
delivery in compact mode to avoid recreating the same noise in tunnel logs.

The App retains core/tunnel/action/flow logs at 128/32/16/16 MiB respectively,
excluding crash reports, metadata and temporary ZIP/export files. Upload exports
all available retained segments within the last seven days, not a 5 MiB tail.
`log-manifest.json` describes requested and actual time ranges, per-file read
errors, truncation and capacity losses. macOS uses bounded 32 KiB IPC reads with
file identities to follow renamed segments; disconnected extensions are reported
as unavailable rather than silently substituted with a preview. The settings
viewer remains a bounded preview. Server upload-size policy is separate and
must accept the resulting ZIP; rejected uploads are retained for retry.

When compact mode or retention is enabled, normal log records use a bounded
background queue of at most 512 entries and 1 MiB of message/tag bytes, plus one
record being written. Connection IDs and original timestamps are retained without
keeping the business context alive. Formatting the initial message and enqueueing
still have CPU/allocation cost, but file writes, platform delivery, repeated-log
aggregation and rotation run in the worker. Fatal/panic preserve their synchronous
behavior. The opt-out logger keeps its previous synchronous behavior.

A full queue drops new records instead of waiting for storage. A later
`log_dropped reason=queue_full` warning reports cumulative record/byte losses.
File maintenance/open/write failures do not prevent core startup: safe writes are
rejected until the file recovers, and `log_sink_error` reports errors and failed
record/byte totals. If even that warning cannot reach the file, the worker emits
a stderr warning at most once per minute. There is no unbounded file fallback.
An unusable output can still lose diagnostics; never assume complete coverage
without checking these warnings and the export manifest.

Close stops accepting normal records and waits up to 250 ms for the worker to
drain and flush summaries. If a sink remains blocked, cleanup continues in the
worker after Close returns; queued records may be lost if the process exits.
One permanently blocked worker/sink cannot be forcibly interrupted, but its queue
stays bounded and VPN shutdown does not wait indefinitely. The HY2 transport's
original independent cleanup waiter is preserved; its lifecycle does not depend
on the diagnostic monitor. Slow-writer and slow-platform regression tests cover
producer, congestion callback, queue overflow and shutdown isolation. They do not
replace target-device CPU, memory and weak-network acceptance.
