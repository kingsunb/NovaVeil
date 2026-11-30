# Agent Note: Bun 断连重放仅限安全方法

Status: implemented

## 问题

`BunTransport` 在复用连接、首字节前断开时会把请求重放到新连接（见 [Bun 传输恢复所有方法断连重放](2026-11-11-bun-replay-all-methods.md)）。对非幂等 POST 重放时，上游可能已完整处理旧请求只是响应回程被重置，结果被处理两次：双倍推理、双倍 token 计费；而且这种重放发生在传输层，对 relay 层完全不可见，尝试次数、渠道健康度与失败率都少记一次，同 Key/渠道也不会触发轮换。

## 决定

`RoundTrip` 的重放判定在原有 `info.Reused && dropped && !retried && ctx.Err()==nil` 之后再加一道 `bunReplayable(req, body)`：

- 请求带 body 但 `req.GetBody == nil` 时不重放；
- 方法为空或 `GET/HEAD/OPTIONS/TRACE` 时重放；
- 其余方法（含推理 `POST`）只有带 `Idempotency-Key` 或 `X-Idempotency-Key` 才重放。

推理 `POST` 断连错误上抛，由 relay 层既有可见重试/故障转移处理。不向出站请求注入幂等键头，避免给上游新增指纹。

## 备选方案

- **保持所有方法重放**：保留连接抖动兜底、不惩罚渠道，但承担不可控的重复执行与统计失真；作为被替换的旧决定，因重复计费风险不再采用。
- **安全方法 + 传输层显式白名单（context 标记、不落线）**：可对确属可安全重放的请求保留兜底；但推理 `POST` 本就不安全，白名单对主流量无收益，增加契约复杂度而否。
- **给推理请求加 `Idempotency-Key` 后沿用重放**：看似两全，但该头会进入线上请求、改变官方客户端指纹，违背形态对齐口径，否。

## 后果

- **收益**：非幂等 `POST` 不再被传输层静默重发，消除不可见的重复推理/计费；连接抖动转为 relay 层可见的失败，尝试与渠道健康统计恢复准确。
- **代价与已知上限**：连接抖动不再由传输层免费吸收，会计入一次渠道失败并消耗重试预算；若日后确认某类 `POST` 可安全重放，需显式加幂等键后再开。

## 验证

```sh
go test ./internal/client -run 'TestBunTransport' -v
```
