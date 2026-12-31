# 转发引擎（internal/relay）

`relay` 是网关的核心：`/v1/*` 的每一次转发、分组选路、熔断、会话粘合、Key 轮询、协议互转、脱敏挂载、请求体预算与全链路可视化都在这个包里。分层上 relay 不依赖 server 的路由与处理器，仅复用 `server/resp` 做请求级错误写回；业务与缓存走 op 与 model，另依赖 client（Bun sidecar）、helper 与 `utils/opencodeid`。

## 怎么做的

### 请求生命周期

一次 `/v1/chat/completions` 请求在 `handler.go` 的 `Forward` 中走完：

1. 全局停检查 + 进程级 body 预算准入（`bodylimit.go`：单请求压缩 16 MiB / 解压 64 MiB，进程总预算 128 MiB，超额返回 413，不进熔断不记失败）。
2. 协议自动检测：客户端把 Anthropic 原生格式发到 chat 端点时自动切换入站转换器。
3. 用 gjson 单字段提取 `model`——**模型名即分组名**（`op.GroupGetByName`）。
4. 会话键 `sessionScopeKey`：`X-Session-Id` 缺省回退 `x-opencode-session`；有 API Key 时格式为 `apiKeyID:sessionKey`。
5. 请求脱敏（fail-closed，见 [mask.md](mask.md)）。
6. 重试循环：`maxRequestRounds` 与请求总截止时间双保险，每轮重读分组配置。
7. 每轮选路先查会话粘合，未命中时由 `pickGroupItemSkipping` 选出成员，再沿分组引用逐层找到叶子成员。上下文过滤只按 `model_limits` 里的手动窗口跳过装不下的成员，同步目录窗口仅展示，未填手动窗口的成员照常尝试。若某个引用下的可达叶子已全部被本请求排除，本轮一并跳过该引用。手动窗口过滤、满载、上游 413 和上下文超限均保留其他会话的粘合。
8. 多 Key `selectChannelKey`（游标轮询 + Key 级冷却）+ 渠道 RPM 滑动窗口等待。
9. `buildOutbound` 按渠道类型与模型协议装配出站转换器，判定 `supportsNativeFormat` 走透传。
10. 失败分类记账（业务/基础设施错误独立计数）→ 熔断/冷却 → `exclude` 换下一成员重试。
11. 非流式上游成功响应体超过 64 MiB 即失败（`responselimit.go` 的 RoundTripper；`Content-Length` 超限时不读正文），客户端流式响应不设总字节上限。

### 三态熔断与紧急兜底

路由状态 `RouteState`（Cooldowns / Levels / HalfOpens / ProbeItemID / PostCommitStrikes / emergencyCounts）全部是进程内存，单锁 `routeMu` 保护，临界区内不做 IO：

- CLOSED 成员直接选中；OPEN 成员按 `cooldownMillis` 指数退避，受冷却上限封顶。
- 请求触发的半开探测由分组配置 `request_probe_enabled` 控制，默认 false：有 CLOSED 成员时不再探测到期成员；全部冷却时按优先级取第一个到期成员，直接由真实业务请求恢复（`recordRouteSuccess` 才真正恢复 CLOSED）。
- 设为 true 后：存在 CLOSED 成员时，对冷却到期的 OPEN 成员做**异步非阻塞探测**，本请求照常服务；全组冷却到期时整批原子切换 HALF_OPEN 并行探测，最先成功者胜出、置 `ProbeItemID` 等待真实业务请求二次确认。
- 后台定时探测不受该开关影响，仍由 `background_probe_enabled` 独立控制。
- 全部成员不可用时走紧急兜底 `claimEmergencyItem`，以 `emergencyMaxConcurrent=3` 的信号量节流放行最后防线。
- 完整流程图与配置项见 [DEVELOPMENT_routing.md](../DEVELOPMENT_routing.md)。

### 协议互转与透传

- 媒体估算只遍历协议内容字段及一层工具结果内容，不递归元数据、工具参数定义或任意扩展字段；深层扩展字段按普通文本计数，扫描开销受请求体字节上限约束。
- OpenCode 客户端环境在协议转换前按入站格式解析，以强类型快照传给出站整形；后台显式覆盖优先，未声明工作目录写 `unknown`，不使用网关主机目录。
- 协议转换核心使用外部库 `github.com/looplj/axonhub/llm`：入站支持 OpenAI Chat / OpenAI Responses / Anthropic Messages。出站按渠道类型只有 openai / openai_responses / anthropic / custom 四种（`model/channel.go`）；Gemini、Volcengine 等只是内置渠道上的模型名，不是渠道类型；custom（固定回复）按 OpenAI Chat 出站构造，真实传输被固定回复顶替。
- **完全透传 = 任意协议原样转发，但不跳过分组路由、failover、Key 轮询**（见 [CHANNEL_PASSTHROUGH.md](../CHANNEL_PASSTHROUGH.md)）。
- OpenCode 按模型协议：`ChannelModel.upstream_protocol` 只允许空 / `chat` / `responses` / `anthropic`，空值按渠道类型转发。协议来源分三层——种子（出厂免费模型）、目录同步（仅 `OpencodeCompat` 渠道读 OpenCode 公开能力目录）、未知（留空按 Chat 渠道转发）；目录失败只跳过协议填充，不抹掉已写的非空值。目录同步还提取上下文窗口(`context_window`)、最大输出(`max_output`)、推理(`reasoning`)、工具调用(`tool_call`)、输入模态(`input_modalities`)与最大思考档位(`max_reasoning_effort`)写入 `ChannelModel`，管理台模型列表以徽章展示；其中同步窗口仅作展示，路由过滤只认 `model_limits` 的手动窗口。请求 token 估算以成功请求的上游 `usage.prompt_tokens` 为权威，按 `channel_id:model` 维度用真实流量拟合「固定提示开销 `fixed_tokens` + 基准估算 × 正文密度 `density`」两段式参数（最多保留 24 条样本做重复中位数稳健回归，至少 4 条样本启用拟合：逐样本求与其他不同基准样本的斜率中位数，再取各斜率中位数的中位数作为正文密度并夹取到 `0.25..16`，没有可用斜率时回退上一版密度；固定开销取残差截距中位数，限定 `0..1_000_000`，截距为负时归零并改用样本 `prompt_tokens ÷ 基准估算` 的中位数作为正文密度；首条样本初始化比例，未满 4 条保留冷启动估算；前 10 条成功样本为校准期、之后每天最多 3 条验证），冷启动沿用密度 4/7.1、固定开销 0；参数由数据操作层统一管理缓存与落库，持久化成功后更新缓存，启动后复用；持久化行携带拟合格式版本 1 与覆盖参数、样本窗口和计数的 SHA-256 校验和，版本不匹配或校验失败的旧代际、降级改写行在读取、列表与拟合中均被忽略，并在下一条有效样本写入时覆盖；路由过滤、拒绝提示与日志兜底估算共用同一组参数，日志兜底的请求体字节上限只夹击正文变量、保留固定开销，估算不超过窗口 110% 时放行由上游最终判定。设置页展示正文密度与固定开销并说明当前拟合规则，可逐条或全部清除；渠道 Base URL 变更或模型删除会清空对应密度，并使变更前在途请求的观测失效；首次升级由迁移 036 清空旧单比例记录，此后由格式版本与校验和识别并重新学习回退旧二进制写入的行。基准估算对图片/音频/视频的 base64/URL 载荷不计字符，每个媒体按约 1000 token 计，避免媒体体积撑大预估并污染密度。
- OpenCode 会话号派生：`OpencodeCompat` 渠道与 WARP 代理渠道一律在选号前按 `DeriveSessionID` 派生会话号（`internal/utils/opencodeid`）。信号取自 `x-opencode-session` 等 10 余个请求头与正文字段；官方客户端 minted 的 `ses_`（格式与时间段递减校验通过）原样保留，其余信号混入调用方 scope（API Key ID 或 `console`）确定性派生，并混入进程盐（重启即换号，防跨进程复用）；信号全空时随机新铸。免费档统一按 v2 客户端形态出站；`OpencodeLane` / `opencode_lane` 字段与迁移 026 保留以兼容存量配置，不再按档位分支。`prompt_cache_key` 只在转到 Chat / Responses 且出站还没有该字段时从脱敏后的正文回写，Anthropic 出站不发明该字段。`OpencodeCompat` 渠道再补关联头：客户端 `x-opencode-session-id` 保留为 child（缺失时回退会话号）；root 会话（有父会话时为规范化后的父会话）写入 `x-opencode-session` / `x-session-affinity` / `X-Session-Id`，`x-opencode-session-id` 始终为 child。`x-opencode-project` 原样保留合法的 40 位小写十六进制值，缺失、`global` 或非法值按渠道稳定派生 40-hex；代理账号路径在上游 429 后为新账号随机铸造 project ID，并与新 session 同时轮换；`x-opencode-request` 不再主动注入，免费档显式删除客户端陈旧同名字头；`OpencodeCompat` 渠道按白名单过滤客户端请求头，白名单外（第三方插件的 `x-bili-*`、Node SDK 的 `x-stainless-*` 等）一律剥离。
- OpenCode 免费档出站报文契约（2026-10-30 实抓对齐）：**请求头**按 `opencodeOfficialHeaders` 白名单收敛——官方 15 个实抓头之外仅放行鉴权、协议、追踪与父会话必需头，共 24 项，`x-bili-*` / `x-stainless-*` 等客户端私有指纹一律剥离。**body 键序**按 `v2ChatKeyOrder`（`model / messages / tools / stream / stream_options / max_completion_tokens`）重排，未知键按字母序追加尾部。**body 字段**保留客户端定义，不剥离 `max_completion_tokens` / `store` / `prompt_cache_key`；`messages[].role/content` 与 `tools[].type/function{name,description,parameters}` 的嵌套键两边一致。
- OpenCode Zen 免费档改写：落在 Zen 档（`IsFree` 渠道或模型名含 `free` 子串）的请求出站前把请求规范成 Agent 形态——强制 `stream: true`、补齐 `stream_options.include_usage`、按协议处理工具：Chat 合并现有官方模板，完整定义一致才复用，同名冲突与自定义工具保留客户端 schema，仅以摘要改名并同步选择和历史引用；Responses/Anthropic 原生协议只补缺失的 `shell`/`edit`/`glob`/`grep`/`read`，不覆盖同名参数。Responses 补齐 instructions。客户端 `patch(diff)` 不会被改成 `patch(patchText)`。工具别名在跨协议响应转换前还原；客户端声明了官方工具等价名时，官方名回映客户端名并按客户端 schema 适配参数键（未声明键丢弃），未声明等价名时官方工具原样透传。UA 由运行时统一设置：免费档无条件覆盖为 `opencode/latest/2.7.0/cli`，存量库里的旧静态 CustomHeader 也生效；`Accept` 统一为 `*/*`，响应仍按上游 `Content-Type` 解析 SSE。免费档的 BaseURL 路径恰好为裸 `/inference` 时，按上游协议补 family 段：Chat / Responses 为 `/inference/openai/v1/<endpoint>`，Anthropic 为 `/inference/anthropic/v1/messages`；已带 family、`##` 完整 URL、`/zen` 与自定义路径不重复插入。免费档逐请求生成同源的 `b3` 与 `traceparent`，并覆盖入站同名头。Chat 正文在 `max_tokens` / `max_completion_tokens` / `max_output_tokens` 三者皆无时补 `max_completion_tokens: 128000`（渠道 `model_limits` / `param_override` 先于整形生效），生成工具带 `strict: false` 且 JSON 不转义 HTML。Anthropic 出站额外补 `beta=true` 并保留已有 query。客户端非流式时把上游折叠出的 SSE 聚合回 JSON 再下发。免费档只接受 Agent 形态流式请求（内置免费渠道指纹头 `x-opencode-client: cli`），非流式直连会被 403 FreeTierError 拒绝。Go 档（`/zen/v1`）与非 OpenCode BaseURL 不做改写。
- OpenCode 免费档身份替换只处理系统提示词：Chat system/developer、Anthropic system、Responses instructions 与 system/developer 输入文本。大小写不敏感匹配 `deepseek HARNESS`、`opencode`、`grok build`、`liveagent`、`novaveilagent`、`workbuddy`、`zcode`，按精确原始拼写派生稳定独立摘要；用户消息、历史回答、工具参数和其它正文不参与替换。响应只在文本与推理字段按本次映射还原，流式分片按输出通道隔离；普通 opencode 字样不被盲目反替换。付费档及非 OpenCode 请求不参与。详见[契约修复记录](../../.agents/notes/implemented/bug-fix/2026-10-30-opencode-free-contract-repair.md)。
- OpenCode 免费档出口账号与 WARP 槽位：免费档按出口代理账号（resin 出口会话）与 WARP 槽位轮换——账号池、429 按账号阶梯冷却、会话级账号独占、冷却落库与换号上限见 [DEVELOPMENT_routing.md](../DEVELOPMENT_routing.md) 第一节第 7 条。账号台账支持自动体检：渠道字段 `auto_probe` 按渠道独立开关（默认关闭，迁移 037 关闭存量渠道并删除旧全局开关 `opencode_account_auto_probe`）；周期任务每 24 小时只处理开启 `auto_probe` 的渠道，用与官方客户端同构的模板体检钉住账号，健康入池、被拒冷却，体检模型钉死 `deepseek-v4.1-flash-free`（`opencode_account_probe.go`、`opencode_account_probe_job.go`）。选号与台账同口径分层：体检健康或近 7 天真实成功为可用；曾成功但当前不满足可用层（如超期或最近体检非健康）为历史可用；当天未体检次之；当天已测非健康最后。只有体检健康或真实成功过的账号才展示为可用；403 冷却到下一个 UTC 零点；代理账号的 429 按同账号 UTC 日计数，依次冷却 10/30/60 分钟（第三次及以后均 60 分钟），不读取 `Retry-After`，详见 [429 阶梯冷却与请求身份轮换](../../.agents/notes/implemented/feature/2026-12-31-opencode-account-429-cooldown-and-identity-rotation.md)。`keyed` 渠道（1.x 停售后出厂不再提供，管理员仍可自建）：与普通 public 免费渠道并行，仍按 `OpencodeCompat` 走统一免费档 v2 整形；Key 由管理员配置、`selectChannelKey` 轮询选择（多 Key 时 Key 级 401/403/429 只冷却对应 Key），出厂不带 public Key 且默认禁用，默认不配代理。管理员为该渠道配置含 `{account}` 的代理模板后，它与其他免费渠道一样进入 IP 账号池，但账号池、会话粘合、403/429 冷却、体检与台账都按 `key_id` 分区：同渠道不同 Key 的池互不共享，同一 Key 的账号仍受单账号 5 并发请求与 1 个活跃会话限制。自动体检的一个渠道级开关覆盖该渠道全部 Key。台账唯一索引为 `(channel_id,key_id,account)`（迁移 027），存量行 `key_id` 为空串，仍归旧的单 Key/public 渠道；逐 Key 诊断测试只在渠道编辑器的测试入口保留，账号体检页不提供独立逐 Key 测试卡。keyed 渠道的账号不随机生成，固定为所选 Key 的稳定 `ID`：账号数等于 Key 数，体检和台账不提供新增其他账号的入口。台账把网络错误同时计入不可用并保留网络错误子集筛选；网络错误之后出现更晚的真实成功时，账号恢复可用。
- 流式健壮性：转换路径的流统一包装 `stickyEOFStream`，首次 EOF 后不再触达底层流，防 go-sse 解码器重复 Next 空指针（`upstream.go`）；免费档身份别名流遇到上游 `error` 字段非空的事件直接转流错误，不再被别名流吞掉（`opencode_alias.go`）。
- 流式 HTTP 失败保留状态码、响应头及有限错误正文，正文读取/关闭失败不丢弃 `Retry-After`；明确的 HTTP 状态优先于附带网络读取错误分类。Bun 启动失败冷却 1 秒后由后续请求重新尝试，单进程串行启动且不自动重放上游请求；上游 fetch 显式绑定入站取消信号，仍关闭 sidecar 空闲掐流。JSON/base64 线格式不变，仅减少中间字符串与字节数组复制，实际取消行为与性能仍需用户验证。
- 透传响应头按 blocklist 过滤：`Set-Cookie` / `Location` / `WWW-Authenticate` 及逐跳头一律丢弃，防止恶意上游的 `Set-Cookie` 驱逐管理台认证 cookie。

### 全链路可视化与请求状态

`state.go` 的 RequestState 记录每轮 startRound / finishRound（含渠道 / Key / 代理 / 协议标签与每次尝试轨迹），`OpenRouteStream` 以 SSE 向管理台推送路由状态快照与增量；失败正文截到 64 KiB，API Key 只存尾 4 位。终态请求体与响应体常驻内存的是 64 KiB 预览；**会话留档（`data/conversations/` 下按天命名的 `YYYY-MM-DD.jsonl`，可归档为 `.jsonl.gz`，目录 0700、文件 0600）存全量终态报文**：请求侧为脱敏后的占位符版，响应侧为还原占位符→原文后的版本（已拍板：预期行为，不修，见 [mask.md](mask.md) 已知边界）。

流式窗口失败的尝试在 `AttemptRecord.stream_diagnostics` 保留结构诊断：事件类型按顺序最多 64 个（超出时保留前 63 个并以最新事件占第 64 位，同时置 `event_types_truncated`）、输出项类型去重最多 32 个、`response.completed` 快照的输出数量，以及上游上报的用量。每个类型标签脱敏并限制在 64 字节内，诊断只保存类型标签与数字，不保存原始正文；管理台时间线单独展示，不受 `err_brief` 截断影响。

### 渠道诊断测试

单模型、逐密钥、分组成员和模型评估共用 `test.go` 的发送入口。模拟下游协议取已保存渠道的生效协议：Chat → `/v1/chat/completions`，Responses → `/v1/responses`，Anthropic → `/v1/messages`；OpenCode 的模型协议覆盖和完全透传优先级与真实转发一致。固定回复（custom）渠道使用网关支持的 Chat 入站，再经现有转换器适配上游。

测试复用出站认证、代理、参数覆盖、模型限制和动态头。日志在发送前显示“面板测试”的运行态，重试在同一 ID 下增加尝试轨迹，最终显示成功、失败或取消；可以从日志停止正在执行或等待重试的测试。失败进入最近失败摘要，请求体、响应体通过日志详情读取，终态按既有历史上限淘汰。探针（含账号体检）不计入业务客户端统计、用量分桶或对话留存，只在日志展示。

面板单模型测试预算 300 秒；逐密钥和分组成员各 60 秒。诊断输出上限 4096，评估输出上限 100000。成功回复收集正文文本块，跳过 Anthropic 和 Responses 开头的推理/工具块。设计取舍见 [渠道测试生命周期与原生协议](../../.agents/notes/implemented/bug-fix/2026-09-28-channel-test-lifecycle-and-native-protocol.md)。

## 设计想法

- **模型名即分组名**：客户端不需要知道后端有几条渠道，分组本身就是对外暴露的模型；跨供应商故障转移对客户端完全透明。
- **非阻塞半开探测**：恢复探测绝不阻塞业务请求；探测胜出只是"候选"，业务二次确认才真正恢复——防止一个抖动渠道在探测成功瞬间被打回 OPEN 的同时又被放进流量。
- Responses 流中的空消息、空增量和仅含工具名的开始事件缓存在首个有效输出之前。此时收到失败事件仍可切换渠道。完整工具调用可直接触发提交。输出也可能只在完成事件中交付：`output_text.done`、`reasoning_text.done`、`reasoning_summary_text.done`、`refusal.done`、`function_call_arguments.done`、`custom_tool_call_input.done` 的文本、拒答或工具载荷非空，以及 `content_part.added` / `content_part.done` / `reasoning_summary_part.added` / `reasoning_summary_part.done` 的 `part` 文本或拒答非空时，同样作为内容信号提交；空字段不提交。仅收到 `response.completed` 时，`response.output` 必须含有效输出才能交付。完成事件带有 `response.error` 对象时按失败处理，即使它也带有正文。若聚合正文缺少有效输出，网关从已处理的完成事件补回 `output`，保留已有聚合结果和用量。
- Responses 正常终止但窗口内没有任何可识别输出时，归 `errEmptyCompletion` 与 `empty_completion`，不按提前 EOF 免费重试；没有终止事件的真实流耗尽，以及 Chat / Anthropic 的合成空终止，仍归 `early_eof`。空完成按业务失败计账：同一请求中，同一成员首次空完成仍遵循现有重试规则，连续第二次空完成后只在本请求余下部分被拒绝，不因冷却清除或重试配置被复用；其他候选照常尝试。该上限是请求内局部状态，不新增配置项，也不改变全局默认值。
- Chat 流的 `delta.content` 支持字符串和文本块数组，两种格式的非空文本都算作回答。流式日志与免费档折叠成 JSON 的响应共用聚合逻辑，按顺序拼接文本块，保留下发的原始事件。上游已发合法终止原因且流正常读完时，网关只补缺失的 Chat `[DONE]` 或 Anthropic `message_stop`。写入报错或字节数不足时保留已聚合用量，按下游写失败处理，不累计成员失败。
- **提交后失败静默截断**：流已提交给客户端后失败，不补发协议内错误帧。实测 Codex / opencode 等 Agent CLI 对「200 + 流内错误帧」只做异常展示不重试，而对「SSE 流缺终止事件」会整体自动重试——静默截断恰好命中客户端重试路径；服务端仍按失败记账、落错误日志、累计成员连击。
- **panic 兜底幂等**：转发循环内 recover 后幂等归还探测占用与半开标记（`releaseRefChainProbeHolds` 对无持有的跳为无操作），防止半开泄漏把整组钉死到重启。
- **单实例内存态**：熔断 / 粘合 / Key 冷却 / 可视化流全部在进程内存，不引入共享存储。单实例部署是明确边界，水平扩展在 ROADMAP 的"明确不做"清单里。

## 已知边界与缺陷

- 主循环集中在 `handler.go`（1700+ 行），选路 / 熔断 / 脱敏 / 协议 / 超时 / panic 兜底交织在一个循环里，是最大的维护热点。
- 请求体峰值内存放大：`raw.Body` 与 RequestState 内的 string 双份常驻，脱敏替换产生第三份，每轮 sjson 整份复制均未计入预算；预算按 2 份口径计，大 body 高并发下峰值可达预算 1.5 倍——按实际 3 份拷贝修正预算口径列为 ROADMAP 未来项。
- 上游错误文本进入请求状态、管理台 SSE 与对话留档时只截断不脱敏（`error_logs` 落库另行脱敏）。本仓库出站请求不把 Key 放进 query，因此是否泄漏取决于上游错误体或 URL 自身是否携带凭据。

## 深入阅读

- 路由权威文档：[DEVELOPMENT_routing.md](../DEVELOPMENT_routing.md)
- 透传语义：[CHANNEL_PASSTHROUGH.md](../CHANNEL_PASSTHROUGH.md)
- 脱敏：[mask.md](mask.md)
- 决策记录：会话粘合与三态熔断 [2026-09-11-session-affinity-circuit-breaker-routing](../../.agents/notes/implemented/architecture/2026-09-11-session-affinity-circuit-breaker-routing.md)、OpenCode 按模型协议 [2026-09-22-opencode-upstream-protocol](../../.agents/notes/implemented/feature/2026-09-22-opencode-upstream-protocol.md)、OpenCode 会话头 [2026-09-22-opencode-session-and-prompt-cache-key](../../.agents/notes/implemented/feature/2026-09-22-opencode-session-and-prompt-cache-key.md)、OpenCode 免费档改写 [2026-09-29-opencode-free-tier-agent-shape-rewrite](../../.agents/notes/implemented/bug-fix/2026-09-29-opencode-free-tier-agent-shape-rewrite.md)、OpenCode 免费档客户端保真 [2026-10-22-opencode-free-client-fidelity](../../.agents/notes/implemented/bug-fix/2026-10-22-opencode-free-client-fidelity.md)、OpenCode 免费档指纹修正 [2026-10-22-opencode-free-fingerprint-parity](../../.agents/notes/implemented/bug-fix/2026-10-22-opencode-free-fingerprint-parity.md)、v1 档出站顶层黑名单 [2026-10-30-opencode-v1-top-level-alignment](../../.agents/notes/archived/bug-fix/2026-10-30-opencode-v1-top-level-alignment.md)、出站头白名单 [2026-10-30-strip-dsh-fingerprint-headers](../../.agents/notes/implemented/bug-fix/2026-10-30-strip-dsh-fingerprint-headers.md)、会话号进程盐 [2026-10-30-opencodeid-session-process-salt](../../.agents/notes/implemented/bug-fix/2026-10-30-opencodeid-session-process-salt.md)、Bun ClientHello 指纹核对口径 [2026-10-24-bun-clienthello-sigalgs-update](../../.agents/notes/implemented/bug-fix/2026-10-24-bun-clienthello-sigalgs-update.md)、代理账号体检 [2026-10-24-opencode-proxy-account-probe](../../.agents/notes/implemented/feature/2026-10-24-opencode-proxy-account-probe.md) 与后台体检任务 [2026-10-26-opencode-account-probe-background-job](../../.agents/notes/implemented/feature/2026-10-26-opencode-account-probe-background-job.md)、WARP 槽位账号化与 429 计票 [2026-10-30-warp-slot-account-and-429-quorum](../../.agents/notes/implemented/feature/2026-10-30-warp-slot-account-and-429-quorum.md)、两会话计票（历史决定，已被新阶梯冷却取代）[2026-11-01-opencode-429-quorum-two-sessions](../../.agents/notes/implemented/feature/2026-11-01-opencode-429-quorum-two-sessions.md)、429 阶梯冷却与请求身份轮换 [2026-12-31-opencode-account-429-cooldown-and-identity-rotation](../../.agents/notes/implemented/feature/2026-12-31-opencode-account-429-cooldown-and-identity-rotation.md)、stickyEOFStream [2026-10-31-sticky-eof-stream](../../.agents/notes/implemented/bug-fix/2026-10-31-sticky-eof-stream.md)、别名流 error 事件 [2026-10-31-opencode-alias-error-event](../../.agents/notes/implemented/bug-fix/2026-10-31-opencode-alias-error-event.md)、删除 OpenCode v1 客户端分支 [2026-12-26-remove-opencode-v1-client](../../.agents/notes/implemented/simplification/2026-12-26-remove-opencode-v1-client.md)
