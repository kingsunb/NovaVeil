# Agent Note: 429 计票阈值调整为两会话 / 24 小时

Status: implemented

## 问题

[前一篇计票笔记](2026-10-31-opencode-proxy-session-quorum.md) 把 429 冷却定为「10 分钟窗口内三个不同会话」才触发。实际运行中单账号在较长时间内只被两个会话打到 429 时不会冷却，账号仍会被反复使用；同时窗口过短，跨小时的两次 429 不会被累计。

## 决定

- OpenCode 代理账号池：`ocProxy429Quorum` 由 3 改为 **2**，`ocProxy429VoteWindow` 由 10 分钟改为 **24 小时**。单会话仍只计票不冷却；无会话标识时仍回退单次冷却。
- WARP 槽位池：`/64` 计票阈值由 3 改为 **2**，计票窗口由 60 秒改为 **24 小时**。该判定后来被 [单次 429 单槽轮换](2026-11-02-warp-single-429-rotation.md) 取代。
- 网络错误保持不计票、不冷却；403 保持单次冷却；会话级账号去重不变。代理账号 429 的计数与冷却后来由 [按账号阶梯冷却与轮换请求身份](2026-12-31-opencode-account-429-cooldown-and-identity-rotation.md) 取代；本篇的 WARP 旧计票结论已由其独立轮换决定处理。

## 备选方案

- **只改代理池、WARP 维持三个 /64**：两条路径语义不一致，排障时容易误判。
- **维持三个会话、只拉长窗口**：仍无法覆盖「两个会话各自触发一次 429」的常见模式。
- **把 429 冷却也做成 24 小时**：会让一次限流长期闲置出口，超出本次需求。

## 后果

- 收益：24 小时内两个不同会话报 429 即冷却账号，跨小时的限流信号不再丢失；WARP 与代理池口径一致。
- 代价与已知上限：阈值降低后账号更早进入冷却，可用账号数量下降更快；计票仍只存内存，重启后清零。
- 作用面：仅 OpenCode 免费档代理账号池与 WARP 槽位池；403、网络错误、Key 冷却与成员健康度不变。

## 验证

```sh
go test ./internal/relay -run 'TestOcProxyRateLimitedQuorum|TestWarpSlotRateLimitQuorum' -v -count=1
go test ./internal/relay -run 'TestOpencodeProxy429' -v -count=1
go build ./...
```