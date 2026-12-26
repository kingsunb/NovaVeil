# Agent Note: 上下文 token 密度改为两段式拟合与窗口安全余量

Status: implemented

## 问题

原来的单比例密度把上下文占用近似为 `prompt_tokens = 基准估算 × 密度`，系统提示、工具模板等固定提示开销也被摊进同一个比例里。固定开销不随请求体增长，短请求的实测比例天然偏高、长请求偏低；用单一比例覆盖两种长度，会让长请求被高估、短请求被低估，估算随样本构成来回摆动。用户已经因此遇到两个连续问题：超长请求按过高密度估算后仍打到上游收到 400；密度回落后成功请求又被低估。

同时，窗口过滤此前要求「估算不超过窗口」才放行，把估算误差直接变成误跳过；上下文超限的最终判定权应留给上游。

## 决定

### 两段式拟合

按「渠道 ID + 模型」独立维护请求 token 估算参数：

- 基准估算不变：ASCII 每 4 字符 1 token，非 ASCII 每字符 1 token，媒体载荷按每个媒体约 1000 token 折算；上游成功响应的 `usage.prompt_tokens` 仍是唯一权威（已包含缓存命中部分）。
- 参数从单一密度扩展为「正文密度 `density` + 固定提示开销 `fixed_tokens`」，即 `prompt_tokens ≈ 基准估算 × density + fixed_tokens`。`TokenDensitySnapshot.EstimateTokens` 与 `EstimateTokensFromFit` 是唯一换算入口，`base ≤ 0` 返回 0，正整数结果至少为 1；冷启动仍用 `density = 4/7.1`、`fixed_tokens = 0`。
- `token_densities` 保存拟合参数与加权蓄积量 `fit_weight`、`fit_base`、`fit_prompt`、`fit_base_sq`、`fit_base_prompt`。每次接纳新样本前将旧蓄积量乘以 `0.98`，再加入当前样本，使旧样本影响缓慢衰减。
- 样本数大于 0 且已有蓄积量时，用带斜率先验的最小二乘求两段参数：先验为 `TokenDensityMinBase²`（即 `2000² = 4,000,000`），把正文密度向上一版 `density` 收缩；密度夹取到 `0.25..16`。若拟合出的固定开销为负，则固定开销归零，并用同一先验重新求过原点斜率。首条样本按 `prompt_tokens ÷ 基准估算` 初始化正文密度，固定开销为 0。
- 采样边界沿用真实流量规则：只接纳成功、非测试、非账号体检、`prompt_tokens > 0` 且基准估算不低于 2000 的请求。前 10 条样本不受每日验证上限约束，样本数达到 10 后每天最多接纳 3 条；不再使用旧的 `3%` 容差判断。持久化成功后才更新进程内缓存。
- `AttemptRecord` 与 `RoundTarget` 增加 `fixed_tokens`；日志首次观测输出 `observed`、`density`、`fixed`、`prompt`、`base`、`samples`、`daily`，后续降为 Debug。前端尝试时间线在 `fixed_tokens > 0` 时追加显示固定开销。

### 同一组参数服务全部出口

- 分组上下文过滤：`contextFitsWindow` 与 `scanContextFit` 都改用两段式快照估算。
- 全部成员装不下时的拒绝消息：使用最大窗口候选按两段式快照估算的数值。
- 日志兜底：上游缺失或异常 zero-usage 时，`sanitizeUsage` 使用同一份快照估算 `prompt_tokens`，包含固定开销。

### 窗口安全余量

`contextWindowFitsEstimate` 以 `contextFitSafetyMargin = 0.10` 判定：估算值不超过窗口的 110% 时放行，超过 110% 才判定装不下；窗口未知（0）继续放行。扫描跳过集合与派发前判定共用该函数，例如 210,000 窗口容纳估算不超过 231,000 的请求。放行不等于保证成功，上游的 400/413 仍是最终权威。

### 旧密度迁移

新增迁移 036（`resetLegacyTokenDensities`）：在自动迁移后清空 `token_densities` 表。旧单比例记录没有两段式拟合蓄积量，`density` 也是不同口径的参数，不能直接当作新模型的正文密度继续使用；清空后由后续成功请求按新规则重新校准。

### 取代关系

- 部分取代 [上下文 token 密度改由真实流量校准、落库并删除探测页](./2026-11-19-context-token-density-from-upstream-usage.md)：真实流量采样来源、缓存与落库生命周期、三个出口与删除探测页的决定继续有效；单比例 EWMA 与 `3%` 容差被本文的两段式回归取代。
- 部分取代 [上下文窗口手工定义与统一实测密度校准](./2026-10-21-context-window-manual-limits-and-uniform-density.md)：手动窗口来源、默认密度锚定、十进制单位继续有效；其 EWMA 采样规则由本文取代。
- 部分取代 [分组级上下文窗口过滤](./2026-10-20-context-fit-routing.md) 的估算方式与边界判定：分组开关、窗口来源、跳过不记失败继续有效；估算改为两段式并增加 10% 安全余量。
- [会话与密度缓存生命周期及 sidecar 诊断边界](../bug-fix/2026-11-20-session-density-cache-lifecycle-and-sidecar-diagnostics.md) 的写入顺序、失效边界与锁序继续有效，采样规则以本文为准。

## 备选方案

- **保留单比例 EWMA，只调平滑权重或容差**：实现和调参最省；但固定提示开销仍被摊进比例，短长请求互相拉扯，无法解释同一模型随长度变化的固定偏差，否掉。
- **引入本地 tokenizer（如 tiktoken）精确计数**：单条请求的正文计数更准；但每个上游分词器不同，依赖与维护成本随渠道数增长，而且测不到上游额外注入的 system/tool 开销，否掉。
- **继续用严格「估算 ≤ 窗口」判定**：边界更保守；但估算天然有误差，稍高估就会误跳过可用成员，改为窗口 110% 内交给上游做最终判定。
- **不清空旧密度，直接把旧比例当正文密度继续拟合**：少一次冷启动；但旧记录缺少回归蓄积量，且旧比例混入了固定开销，继续用会把旧偏差固定进新模型，否掉。

## 后果

- **收益**：固定提示开销与正文密度分开建模，长度变化不再被迫共用一个比例；`0.98` 衰减和斜率先验抑制单条离群样本把参数拉飞；10% 安全余量降低边界请求被误跳过的概率；日志与诊断导出能看到 `fixed_tokens`，便于复核拟合残差。
- **代价与已知上限**：仍然是按「渠道:模型」共享的线性模型，不区分中文/代码/工具调用的内容构成，也不包含上游在下游请求体之外注入的文本；固定开销只能取非负值，若真实截距为负会退化为过原点斜率；迁移 036 清空旧密度后需要重新积累样本，前 10 条校准期与每天最多 3 条验证会让新模型收敛变慢；10% 余量意味着估算在窗口 100% 到 110% 之间的请求仍会打到上游。
- **重访信号**：日志导出持续显示系统性高低估、接近窗口的请求仍频繁收到上游 400/413，或需要按内容类型/协议分别建模时，再评估更细的特征或分段模型。

## 验证

由维护者执行：

- `go test ./internal/op/... -run 'TestTokenDensity' -count=1`
- `go test ./internal/relay/... -run 'TestContextFitsWindow|TestContextWindowFitsEstimateSafetyMargin|TestObserveRoundContext|TestSanitizeUsage|TestEstimateRequestTokens|TestEstimateModelTokens' -count=1`
- `go test ./internal/db/migrate/... -run TestResetLegacyTokenDensities -count=1`
- 启动后发送基准估算不低于 2000 的成功请求，日志应出现 `token density <渠道 ID>:<模型> observed=... density=... fixed=... prompt=... base=... samples=... daily=...`；重启后设置页「上下文密度」应保留新参数与拟合蓄积量对应的记录。
