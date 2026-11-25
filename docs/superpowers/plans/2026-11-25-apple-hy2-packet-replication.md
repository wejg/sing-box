# Apple HY2 密文包双写实施计划

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 在 Apple HY2 客户端与广州 Entry 之间实现零队列、低内存的加密 UDP 数据报双写。

**Architecture:** 在 sing-quic 的物理 PacketConn 下层增加同步 best-effort 双写包装器，客户端始终按配置双写；服务端仅对已认证远端地址双写。QUIC 自身完成重复 packet number 去重，业务层和后续链路只收到一份逻辑数据。

**Tech Stack:** Go 1.25、sing-quic v0.7.1、quic-go 0.61、sing-box、ygtklineAgent。

**Spec:** `docs/superpowers/specs/2026-11-25-apple-hy2-packet-replication-design.md`

## Global Constraints

- Apple 端不得创建复制发送队列、payload 副本、timer 或后台 goroutine。
- 任意一次底层写成功即返回成功；副写失败不得影响主写成功。
- 服务端认证前禁止双写。
- 只允许 copies=1 或 copies=2，默认关闭。
- 不修改广州到香港及香港到美国的复制策略。

---

### Task 1: 内嵌 sing-quic 低内存 PacketConn

**Files:**
- Create: `E:/code/sing-box/vendor-sing-quic/hysteria2/packet_replication.go`
- Create: `E:/code/sing-box/vendor-sing-quic/hysteria2/packet_replication_test.go`

**Interfaces:**
- Produces: `PacketReplicationConfig`, `NewPacketReplicationConn(net.PacketConn, PacketReplicationConfig) PacketReplicationConn`
- Produces: `EnablePeer(net.Addr) func()` 和 `Snapshot() PacketReplicationSnapshot`

- [ ] 写失败测试：主写成功、副写 `ENOBUFS` 时整体成功且 payload 未复制。
- [ ] 运行 `go test ./hysteria2 -run PacketReplication -count=1`，确认因类型不存在失败。
- [ ] 实现同步双写、任一成功语义、认证地址引用计数和原子指标。
- [ ] 增加认证前单写、认证后双写、释放后单写、双失败返回错误测试。
- [ ] 运行定向测试与 `go test -race ./hysteria2 -run PacketReplication -count=1`。

### Task 2: sing-quic HY2 客户端与服务端接入

**Files:**
- Modify: `E:/code/sing-quic/hysteria2/client.go`
- Modify: `E:/code/sing-quic/hysteria2/service.go`
- Test: `E:/code/sing-quic/hysteria2/packet_replication_integration_test.go`

**Interfaces:**
- Consumes: Task 1 的 `PacketReplicationConfig` 与 PacketConn。
- Produces: `ClientOptions.PacketReplication`、`ServiceOptions.PacketReplication`。

- [ ] 写失败测试：客户端 socket 每个 QUIC 数据报写两次；服务端认证前一次、认证后两次。
- [ ] 将客户端包装器放在 Salamander/Gecko 下层，确保复制的是最终线上密文包。
- [ ] Service 保存 PacketReplicationConn；认证成功时 `EnablePeer`，会话关闭时释放。
- [ ] 验证 handshake、TCP、UDP、自连接和 race 测试。

### Task 3: sing-box Apple 配置接入

**Files:**
- Modify: `E:/code/sing-box/go.mod`
- Modify: `E:/code/sing-box/option/hysteria2.go`
- Modify: `E:/code/sing-box/protocol/hysteria2/outbound.go`
- Test: `E:/code/sing-box/protocol/hysteria2/outbound_test.go`

**Interfaces:**
- Consumes: `hysteria2.PacketReplicationConfig`。
- Produces: JSON 字段 `packet_replication.enabled/copies`。

- [ ] 将绝对 `/Users/diannao/sing-quic` replace 改为仓库内 `./vendor-sing-quic`。
- [ ] 写配置解析和非法 copies 测试。
- [ ] 将 outbound 配置映射到 `ClientOptions.PacketReplication`。
- [ ] 运行 HY2 测试、普通构建和 Apple 交叉编译检查。

### Task 4: 广州 Core 入站接入

**Files:**
- Modify: `E:/code/.review-dual-core/vendor-sing-quic/hysteria2/packet_replication.go`
- Modify: `E:/code/.review-dual-core/vendor-sing-quic/hysteria2/service.go`
- Modify: `E:/code/.review-dual-core/option/hysteria2.go`
- Modify: `E:/code/.review-dual-core/protocol/hysteria2/inbound.go`
- Test: 对应 `*_test.go`

**Interfaces:**
- Produces: Entry inbound `packet_replication` 配置，认证后按远端地址双写。

- [ ] 将 Task 1 的 wire-independent PacketConn 语义移植到服务器 fork。
- [ ] 写认证前/后、会话释放和多会话同地址引用计数测试。
- [ ] 接入 inbound option 和 ServiceOptions。
- [ ] 运行 HY2、复制协议和 race 测试，确认不影响 relay_exit v4。

### Task 5: ygtklineAgent 配置生成与迁移

**Files:**
- Modify: `E:/code/.review-dual-agent/lib/instance/types.go`
- Modify: `E:/code/.review-dual-agent/lib/instance/config.go`
- Modify: `E:/code/.review-dual-agent/lib/instance/effective_config.go`
- Modify: `E:/code/.review-dual-agent/lib/ws/handler/system.go`
- Test: `E:/code/.review-dual-agent/lib/instance/hysteria2_test.go`

**Interfaces:**
- Produces: `client_entry_packet_replication` 请求字段和能力 `hy2_client_entry_packet_replication_v1`。

- [ ] 写失败测试：仅 Entry inbound 生成 `packet_replication`，outbound/Relay/Exit 不变化。
- [ ] 增加请求字段、默认关闭、有效值校验和 effective config 摘要。
- [ ] 增加存量配置升级函数，启用时只修改目标 Entry inbound。
- [ ] 运行 instance、handler 和 Linux amd64 构建测试。

### Task 6: 端到端和资源验收

**Files:**
- Create: `E:/code/.review-dual-core/test/client_entry_packet_replication_test.go`

**Interfaces:**
- Consumes: Tasks 1–5。
- Produces: 可重复的 TCP/UDP、丢包、内存与回滚验收。

- [ ] 建立 Apple Core→广州 Entry 的 namespace 测试。
- [ ] 验证 TCP/UDP 各只交付一次，并在丢弃每个第二副本时保持连续。
- [ ] 注入副写 `ENOBUFS`，验证无队列增长、主写不失败。
- [ ] 连续写 10 万次并比较 GC 后堆内存，增长不得随写次数线性增加。
- [ ] 验证关闭双方开关可恢复标准 HY2。
- [ ] 构建 macOS/iOS Core 和广州 Core，进行一条测试线路灰度。
