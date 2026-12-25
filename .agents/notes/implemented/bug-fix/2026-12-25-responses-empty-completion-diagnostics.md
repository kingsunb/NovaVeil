# Agent Note: Responses 空完成分类与流式窗口结构诊断

Status: implemented

## 问题

Responses 上游可能在 `output_text.done`、推理或工具参数的完成事件中一次性交付输出，前面只有 `response.created`、空输出项或空增量。原 `analyzeStreamEvent` 对 Responses 只把非空 `.delta` 和 `output_item.added` / `output_item.done` 中的输出项当作内容信号，漏掉了这些完成事件及承载输出分部的 added / done 事件。预读窗口等不到 `hasContent`，到 `response.completed` 时也没有可提交的增量，健康的 done-only 响应因此被判为 `errStreamEarlyEof`，既贴上错误的传输中断标签，又消耗每个成员每请求一次的免记账重试，导致重复上游调用。

另一方面，真正正常结束却没有任何可识别输出的 Responses 空完成，与传输层提前耗尽共用 `early_eof`，无法区分业务空响应和断流。错误摘要还携带上游载荷尾片，`err_brief` 截断后管理台只剩不完整文本，无法从尝试轨迹判断窗口里到过哪些协议事件、完成快照是否带输出、上游是否上报用量。原加固决定见[空流合成终止事件检测与 finish_reason 白名单扩展](2026-09-17-empty-stream-and-finish-reason-hardening.md)，本次部分演进其中的 Responses 流验证与分类。

## 决定

### 按实际字段识别 Responses 输出

`responsesStreamEventHasContent` 统一判断 Responses 输出承载事件，仍由 `analyzeStreamEvent` 派生 `hasContent`，供预读窗口和转发判定复用。非空 `.delta` 保持原语义；`output_item.added` / `output_item.done` 继续检查输出项。此外，事件名去掉 `response.` 前缀后，以下字段非空即视为实际输出：

- `output_text.done`、`reasoning_text.done`、`reasoning_summary_text.done` 取 `text`，`refusal.done` 取 `refusal`；
- `function_call_arguments.done` 取 `arguments`，`custom_tool_call_input.done` 取 `input`；
- `content_part.added` / `content_part.done`、`reasoning_summary_part.added` / `reasoning_summary_part.done` 取 `part.text` 或 `part.refusal`。

空字符串、缺失字段和未列出的仅元数据事件不触发提交。实际输出一旦被识别，就按首个内容信号提交窗口，不再拖到终帧后误判为空。

### 区分空完成与提前 EOF

新增哨兵 `errEmptyCompletion` 与分类 `empty_completion`。`readStreamWindow` 在终止事件到达且窗口既无内容信号也无白名单内非空终止原因时，先执行既有 `rejectZeroOutput`，所以上游明确上报零输出仍归 `zero_output`。其余情况下：

- Responses 返回 `errEmptyCompletion`，错误文本不再拼接上游载荷尾片，避免正文进入错误摘要，也避免被按错误文本兜底的网络错误判定误收；
- Chat / Anthropic 的合成终止事件（例如空流经转换器追加 `[DONE]` 或 `message_stop`）仍返回 `errStreamEarlyEof`，保留原加固决定；
- 事件流真正耗尽且没有终止事件，仍归 `errStreamEarlyEof`。

`errEmptyCompletion` 不包装 `errStreamEarlyEof`，所以不触发提前 EOF 的免记账重试。同请求内，同一成员的失败结果由 `emptyCompletionStreak` 计数：首次空完成按普通业务失败记账并遵循现有 `member_max_attempts`、冷却和重试间隔；连续第二次空完成仍记账，随后加入本请求的 `rejections` 并在本请求余下部分跳过该成员，不因冷却清除或配置允许更多次数而再次复用。其他类型的失败会清零该成员的连续计数。全部候选都以空完成为最终拒绝原因时，下游收到统一的 400 `暂无可用渠道`；其他类型的汇总错误仍按各自规则返回。内部错误与分类只留在请求状态和日志。该约束是请求内局部状态，不新增配置字段，不改变默认重试配置或成员跨请求的冷却累计。

### 把窗口结构写入独立诊断字段

预读窗口的失败错误由 `streamWindowError` 包装，携带 `StreamDiagnostics`；主循环在统一失败收尾时通过 `attachRoundDiagnostics` 将它写入当前 `AttemptRecord.stream_diagnostics`。诊断只来自已有的窗口事件和当前失败帧，只在窗口失败路径采集，成功流不增加解析或存储。字段只保存脱敏后的结构标签和数字：

- `event_types`：按序最多 64 个事件类型；超出后置 `event_types_truncated`，前 63 个保留，最后一位持续替换为最新事件，确保终帧或错误帧仍可见；
- `output_item_types`：任意事件携带的 `item.type` 以及 `response.completed` 的 `response.output` 项类型，去重后最多 32 个，超限置 `output_item_types_truncated`；`response.completed` 的 `response.output` 还会给出 `output_count`；
- `usage`：上游事件带 `response.usage` 时记录 `input_tokens`、`output_tokens`、`total_tokens`，未上报则缺省。

每个标签先按 UTF-8 边界截到 96 字节，经 `op.RedactSensitiveText` 复用错误日志脱敏规则，再限到 64 字节；空事件名记为 `<empty>`。诊断不保存正文、原始事件、拒绝消息内容或工具参数，也不改动 `err_brief` 的截断规则。管理台时间线在失败尝试摘要之外独立展示事件链、输出项类型、完成快照输出数量和用量；错误筛选、前端类型联合与尝试记录同步加入 `empty_completion` 和 `stream_diagnostics`。

## 备选方案

### 继续把只有空完成事件的 Responses 流归为 early_eof

这样可以不改分类和前端，还能靠一次免记账重试碰运气恢复上游瞬时空白。但正常完成却无输出是协议层业务失败，不是传输中断；归为 early_eof 会放大重复请求并污染网络故障统计。真实流耗尽和 Chat / Anthropic 合成空终止已经覆盖传输中断语义，因此 Responses 正常空完成独立分类并走普通失败处理。

### 只增大 `err_brief` 或保留原始载荷尾片

扩大摘要无需新增字段和界面，排查信息看起来更多。但尾片通常被正文占满，且受摘要长度限制，结构信息仍不完整；保存原始正文还会把回答内容、敏感片段和噪声带入常驻请求状态。新哨兵移除载荷尾片，改为单独保存脱敏且限量的结构摘要，既保住 `err_brief` 的短摘要定位，也让时间线能稳定展示窗口结构。

### 全局降低成员重试次数或直接停用空完成成员

全局收紧阈值实现简单，也能减少重复空完成。但合法瞬时失败同样依赖现有重试和冷却次数，修改默认值会改变所有分组的故障转移行为；直接跨请求停用成员则让单个请求的异常扩大影响面。请求内连续上限只阻断同一成员的重复空完成，首次和跨请求健康度仍交给既有业务失败计数与冷却，影响范围可预测。

### 记录完整事件流或所有成功流的诊断

全量留存最利于事后复现，却会在成功热路径增加采集、序列化和存储开销，也不符合只保留必要结构摘要的可观测性边界。当前诊断随失败窗口错误附带，仅覆盖已有事件；需要原始响应正文时仍由既有预览、会话留档和错误日志入口承担各自职责。

## 后果

- **收益**：仅在 done / part 事件交付非空输出的 Responses 流能正常提交，不再被误判为 early EOF 或重复调用上游；正常空完成、传输耗尽和 Chat / Anthropic 合成空终止各有明确分类。管理台可独立查看脱敏事件链、输出类型、输出数量与用量，不再依赖被截断的 `err_brief`。
- **代价与已知上限**：后端分类、JSON 字段与前端类型需同步维护，新增 `empty_completion` 也可用于日志筛选。事件类型超过 64 个后只能看到前 63 个与最新一项，输出类型超过 32 种后不再追加，标签只保留脱敏后的有限长度，不能据此还原正文或完整长流。连续上限只约束同一请求内同一成员，非连续空完成和跨请求累计仍按普通业务失败规则处理；成功流不携带诊断，未走统一失败收尾的提前重试轮次也不附加窗口诊断。未上报用量时面板只能显示未知。

## 验证

后端回归覆盖：`internal/relay/empty_completion_test.go` 验证内容 done / part 事件提交、空完成分类与诊断内容、真实 raw EOF 仍为 early EOF、标签脱敏与长度上限、64 / 32 项截断顺序，以及同成员连续两次空完成后停止派发且两轮均保留诊断。`fallback_test.go`、`bug1_regression_test.go` 保留 Chat / Anthropic 合成终止断言并更新 Responses 空完成断言。前端 `web-next/src/pages/Logs.test.tsx` 验证时间线展示完整事件链、截断标记、输出数量与用量。

维护者可在仓库根目录执行：

```sh
go test ./internal/relay -run 'TestReadStreamWindowCommitsOnResponsesDoneEvents|TestStreamWindowDiagnosticsAndClassification|TestStreamWindowRawEOFDiffersFromEmptyCompletion|TestCollectStreamDiagnosticsBoundsAndRedacts|TestForwardResponsesEmptyCompletionStopsAtMemberLimit|TestStreamEventHasContent|TestReadStreamWindowTerminalWithoutContent|TestForwardResponsesCompletedSnapshotOnly' -v
go test ./internal/relay
cd web-next && pnpm typecheck && pnpm test -- src/pages/Logs.test.tsx
```

Agent Note 结构校验由仓库根目录的 `pnpm verify-notes` 另行执行。
