# Apple HY2 密文包双写设计

## 目标

为 macOS/iOS 使用的 sing-box HY2 客户端增加低内存双发能力：客户端到广州、广州到客户端的 QUIC UDP 数据报各发送两次，由 QUIC 包号天然去重，先到的数据生效。广州去重后只向香港转发一份逻辑流，现有广港和港美结构不变。

## 边界

- 只复制 HY2 底层已加密 UDP 数据报，不复制 TCP/UDP 业务对象。
- 两份数据使用同一 UDP socket 和五元组，可抵御随机丢包，不能提供 ECMP 路径多样性。
- 不增加业务重排缓存、历史回放缓存或后台发送 goroutine。
- 客户端和广州均默认关闭，通过配置灰度启用。
- 旧客户端继续使用标准 HY2；QUIC 能安全忽略重复包。
- Apple 专用 sing-quic 源码固定保存在本仓库 `vendor-sing-quic`，不依赖构建机绝对路径或相邻仓库。

## 内存和发送队列约束

- `WriteTo` 同步执行两次，复用调用方 payload；不复制 payload，不持有 payload，不入队。
- 主写和副写均直接调用底层 `net.PacketConn.WriteTo`。
- 任意一次成功即向 QUIC 返回成功；仅两次均失败时返回错误。
- 主写成功、副写 `ENOBUFS` 或其他错误时，不阻塞、不重试、不影响主写结果。
- 不使用 timer、channel、goroutine 和延迟副本，新增常驻内存仅为计数器与地址状态。
- 广州服务端只在 HY2 认证成功后对该远端地址启用下行双写，避免握手前突破 QUIC anti-amplification 限制。
- 服务端按远端地址引用计数；会话关闭立即释放，空闲地址不残留。

## 配置

Apple HY2 outbound：

```json
{
  "type": "hysteria2",
  "packet_replication": {
    "enabled": true,
    "copies": 2
  }
}
```

广州 HY2 inbound：

```json
{
  "type": "hysteria2",
  "packet_replication": {
    "enabled": true,
    "copies": 2,
    "authenticated_only": true
  }
}
```

当前版本只允许 `copies=1|2`，默认 1。`authenticated_only=false` 不允许用于服务端。

## 数据流

### 上行

1. QUIC 生成并加密一个 UDP 数据报。
2. Apple PacketConn 第一次写入底层 socket。
3. 立即执行第二次写入，不缓存 payload。
4. 广州收到两份相同 QUIC packet number，QUIC 只处理第一份。
5. 广州路由层只看到一份 TCP/UDP 业务数据。

### 下行

1. 广州完成 HY2 用户认证后，为该远端地址增加双写引用。
2. QUIC 写出加密数据报时，底层 PacketConn 对该地址写两次。
3. Apple QUIC 只处理先到副本，丢弃重复 packet number。
4. 会话关闭后引用减一；归零后立即删除地址状态。

## 诊断

每个 PacketConn 维护原子计数：

- `primary_write_success_total`
- `secondary_write_attempts_total`
- `secondary_write_success_total`
- `secondary_write_failures_total`
- `primary_failed_secondary_success_total`
- `both_writes_failed_total`
- `authenticated_peers`

不输出每包日志。只有连续副写失败或两次均失败时进行限频日志，避免日志放大。

## 兼容与回滚

- 客户端关闭选项后立即恢复单写，无线路重建要求。
- 广州关闭选项后立即恢复单写，端口、密码和证书不变。
- 先部署广州支持代码且关闭，再发布 Apple Core，最后灰度启用一条线路。
- 广州仅复制到手机的下行；广州到香港不受该开关影响。

## 验收

- TCP 和 UDP 业务在双写时只交付一次。
- 注入每两个数据报丢一个副本时，业务仍连续。
- 副写持续返回 `ENOBUFS` 时，主写仍成功且无队列增长。
- 两次写均失败时向 QUIC 返回底层错误。
- 10 万次写后堆内存无随写次数增长。
- 认证前广州只发送一份；认证后发送两份；关闭会话后恢复单份。
- iOS/macOS 构建和现有网络切换测试通过。
