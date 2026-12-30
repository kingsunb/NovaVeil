# Agent Note: OpenCode 免费档工具描述改回零宽空格

Status: implemented

## 问题

2026-12-30 线上反馈：纯消息请求正常，但客户端声明自定义工具后（NovaVeil 把工具改为 `mcp_<摘要>` 出站）立刻 429 `FreeUsageLimitError`。定位到上游已开始 429 过滤客户端工具描述里的不换行空格（NBSP，U+00A0），而 `obfuscateToolDescription` 恰好用 NBSP 替换空格（见 [NBSP 混淆决定](2026-11-30-opencode-tool-description-nbsp.md)），带工具请求因此被直接拒绝。

参考 `opencode2api-rs`（`src/toolshape.rs`）：它仍使用 `mcp_<12hex>` 改名，但明确注释“上游 429 过滤 NBSP，改用零宽空格（U+200B）并清理客户端自带 NBSP”，对所有客户端声明的顶层 `function.description` 把普通空格与 NBSP 统一替换为 U+200B。

## 决定

- `obfuscateToolDescription` 改为用 `strings.NewReplacer(" ", "\u200b", "\u00a0", "\u200b")`：普通空格与客户端自带 NBSP 都替换为零宽空格（U+200B），幂等；参数 schema 仍不改写（沿用 2026-11-30 决定）。
- `oc_tool_alias_test.go` 锁定空格与 NBSP 都归一为 U+200B、结果不含 NBSP、重复调用幂等、无空格与空串不变。

## 备选方案

- **保留 NBSP 混淆** — 变更最小；但线上带工具请求稳定 429，且社区实现已确认上游新过滤器针对 NBSP，否。
- **彻底取消描述混淆，只保留 `mcp_` 改名** — 少一层字符改写；但上游按描述字面词汇识别客户端工具的风险仍在，否。
- **连参数 schema 内 description 一起改零宽空格** — 混淆更彻底；但 2026-11-30 已决定不改 schema（减少工具参数语义漂移），且上游只比对顶层描述，否。

## 后果

- 带自定义工具与 `mcp_` 摘要名的请求不再因 NBSP 被 429，恢复与纯消息一致的可用性。
- 客户端若自带中文/特殊空白，仅 ASCII 空格与 NBSP 被替换；其他空白原样保留。
- 上游若再次收紧字符过滤（如过滤 U+200B），需要重新实抓并更换分隔字符。

## 验证

```sh
go test ./internal/relay -run 'TestObfuscateToolDescription|TestShapeOpencodeFreeBodyPreserves|TestEnsureOfficialToolset' -v
```

- 线上复核：带自定义工具的 `POST /v1/chat/completions` 返回 200 而非 429；纯消息请求保持正常。
