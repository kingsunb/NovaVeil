# NovaVeil 当前状态与下一阶段规划

> 更新：2026-12-29（对照 c16072f 及之前的主分支校对状态句；原基线 `b38e340`，2026-09-22）。本轮核对源码，没有跑测试或 Compose。
> 本文是跨模块优先级。OpenCode 三项的实施细节分别在专项计划里，这里不复制任务清单。
> 2026-09-16 及更早的路线图条目已被本页取代。历史审计快照已从 docs/ 移除，仍开放的问题记录在各主模块文档的「已知边界」（[modules/](modules/)）。

## 1. 状态口径

- **代码已有**：能定位实现。不等于测试通过、已部署或验收完成。
- **待修**：本轮核对里仍然存在的实现缺口。
- **待改文档**：代码已经如此，文档或界面文案还没对齐。
- **待实施**：专项计划里写明、本轮没有开工的产品项。

`docs/FEATURES.md` 的 REQ-024 已按现行契约改写：`ok` 与 `violation` 都可进排序，`position` 从 0 递增（界面名次从 1 展示）且数值越小越优先，10 分钟是执行超时。管理台「加入排序」按钮仍只对 `ok` 可点。

## 2. 不要再排期

以下已经落地。新工作不要把它们当成未做功能重开。

- 脱敏命中摘要有界下发；脱敏映射在 `apiKeyID > 0` 时按 `apiKeyID + ":" + sessionKey` 隔离。MAC/USCC 规则默认关闭。
- 凭据列 `nv1:` 静态加密覆盖渠道 Key、多 Key、渠道代理和 API Key。列表接口对渠道 Key 与多 Key 打码，渠道代理保留明文。数据库备份导出的渠道 Key 与 API Key 是明文，代理和自定义头值仍打成 `****`。
- Cookie 在 `cookie_secure`、直接 TLS，或入站 `X-Forwarded-Proto: https` 时带 Secure。管理 API 令牌桶有开关，默认关闭。
- 评估队列有 panic 恢复、条件更新、running 租约和单实例互斥。路由骨架、滚动复位、导航预加载已在前端。
- 渠道 `sort` 可以写成 0。完全透传不跳过分组路由、故障转移和 Key 轮询。
- OpenCode 免费渠道均为内置渠道，只保留 V2 lane（Free V2 / 备用1 / 备用2）；V1 lane 与 v1 兼容已于 2026-12-28 移除，存量库启动时自动删除退役的 V1 内置渠道。官方渠道同为内置渠道。自定义渠道的 `opencode_compat` 被强制关掉。Chat、Responses、Anthropic 的转换在现有 relay，不需要第二套协议栈。

参考 [gpt-load](https://github.com/tbphp/gpt-load) 和本地的 opencode2api 时：只借鉴行为，不复制源码，不引入第二套数据库、`auth.key` 或无库配置面。不移植订阅 OAuth、Responses WebSocket、CLI 指纹或双 Key 池。免费档的 Agent 形态请求改写（强制 stream + 注入核心工具、非流式折叠回 JSON）已按「只借鉴行为」落地，见 [OpenCode 免费档改写](../.agents/notes/implemented/bug-fix/2026-09-29-opencode-free-tier-agent-shape-rewrite.md)。

## 3. 第一批：凭据、内存和部署

### 3.1 凭据

库内渠道 Key、多 Key、自定义头、头模板、JWT 密钥、全局代理和渠道代理都是 `nv1:`。管理列表与单条查询对渠道 Key、多 Key、自定义头值与头模板头值只出掩码，自定义头与模板编辑提交 `****` 时保留线上原值，设置页与渠道表单经按需接口取明文；全局代理与渠道代理仍明文。数据库备份里的渠道 Key 与 API Key 是明文；代理和自定义头值仍是 `****`。`channel_proxy` 与 `BaseURL` 均不做目标地址范围限制，内网代理/内网上游都可直连。导入与渠道写路径均不把精确 `****` 当真实凭据落库。

前端眼睛按钮不把密钥放进 `useQuery`。渠道保存和创建 API Key 的明文也不进 mutation state。渠道代理在列表与编辑页直接显示完整明文。

- [x] 上述列已加密。数据库备份的渠道 Key 与 API Key 是明文。渠道文本导出包含全部渠道（含内置渠道和没有 Key 的渠道），写出明文渠道名、明文 BaseURL 和明文 Key。列表接口对渠道 Key、多 Key、自定义头值与头模板头值只出掩码，全局代理与渠道代理出明文。
- [x] 保存和创建成功后清掉 mutation 里的明文，创建结果只留在组件状态。渠道代理明文经列表进入 React Query 缓存（管理员界面直接显示）。
- [x] 数据库导入拒绝 Key、多 Key 与 API Key 的精确 `****` 并丢弃代理 / 自定义头掩码项；渠道创建 / 更新拒绝 Key、多 Key 与代理上的精确 `****`，文本导入已经拒绝。
- [x] `channel_proxy` 与渠道 `BaseURL` 均不做出口地址范围限制。内网代理/内网上游都可写，说明在 `docs/SECURE_DEPLOYMENT.md`。

### 3.2 请求体并发内存

单请求仍是压缩 16 MiB、解压 64 MiB。进程内总预算默认 128 MiB。超额返回 413，不进成员冷却。取消、解压失败、脱敏失败和 panic 都会归还额度；脱敏前失败、取消或拒绝会清空请求状态里的原文，脱敏后终态保留 64 KiB 预览。

- [x] 读入和解压共用可取消的进程级预算，结束路径释放并截断。

### 3.3 评估崩溃重入与 Compose 插值

单实例 SQLite 启动立刻把遗留 `running` 退回 `queued`。停机只退回本进程未完成的任务。多实例仍只回收过期租约。`NOVAVEIL_WEB_NEXT_IMAGE` 只出现在 `web-next` profile 上，未设置时默认 Compose 解析不再失败。

- [x] 单实例启动立即回收本进程留下的 `running`；停机把未完成任务退回 `queued`。
- [x] 必填镜像插值已移出默认文件。未开 profile 不依赖该变量。

## 4. 第二批：relay 隔离与流式终态

这三项不改变 OpenCode 计划里的协议选择。会话计划只决定上送的头，不扩大下面这张表的键。

- [x] 粘合、上游会话号和脱敏共用 `sessionScopeKey`。有 API Key 时是 `id:sessionKey`，控制台是 `console:` 前缀。原文超过 256 字节视为无会话。粘合单组 4096，跨组 16384。
- [x] 脱敏会话只有写出占位符才入表，未命中在请求结束时丢掉。上限 4096，超限淘汰最久未访问。
- [x] 污染流静默截断，不再补成功的 `stop` 和 `[DONE]`。缺哨兵但终止原因合法的完整流仍合成正常收尾。

不列入：透传跳过路由、故障转移热旋。当前实现在无候选或结构性跳过超过成员数时会等待并清空排除，不是紧循环。

## 5. 第三批：OpenCode，用现有转换器

协议和会话头已提交落地。能力快照已实施（2026-10-16 首批，2026-10-20 补 max_reasoning_effort）。

| 计划 | 状态 |
|---|---|
| [按模型、按档的原生协议](modules/relay.md) | 已落地。`upstream_protocol` 为空则按渠道类型。出厂免费种子模型中六个是 `chat`，muse-spark 两个是 `responses`。官方 Go 渠道出厂无模型。思考档位仍按渠道类型注入。 |
| [合法 ses_ 与 prompt_cache_key](modules/relay.md) | 已落地。官方 minted 的 `ses_` 原样保留，其余按调用方 scope 与进程盐派生。`prompt_cache_key` 只在 Chat/Responses 转换后回写。 |
| [能力快照](modules/relay.md) | 已实施。不单独打目录，不计价；同步写入 `context_window` / `max_output` / `reasoning` / `tool_call` / `input_modalities` / `max_reasoning_effort`，仅作展示，路由只认 `model_limits`。 |

## 6. 第四批：文档、界面和低优先级代码

代码契约已在本文和对应文档改正的，不再单列。界面项里还没单独决定的只有「加入排序」按钮。

- [x] 评估排序列表文案已与 `ok` / `violation` 都入列对齐。管理台「加入排序」按钮仍只对 `ok` 可点，比 `from-history` 接口更窄。不要在未单独决定前放宽这个按钮。
- [x] `legacy-path` 用 URL 解析，只允许 `http`、`https`、`mailto` 或同源路径，拒绝反斜杠。
- [x] 全库 JSON 导入先经应用内确认，写明覆盖渠道、分组、密钥和设置。
- [x] 启停、删除、文本导入、队列上移和停止、日志全停/恢复在写之前取消对应列表查询。评估队列的 SSE 推送仍直接写缓存。
- [x] 移动抽屉有焦点圈定和恢复。脱敏空态复用 `EmptyState`。强制改密页和回退提示使用 `BrandMark`。总览把统计失败和「暂无用量」分开。
- [x] 可选 `router.nginx.conf` 的本地 location 重复安全头。`style-src` 的 `unsafe-inline` 仍保留。
- [ ] Cookie 是否只在可信代理之后才承认 `X-Forwarded-Proto`，要改代码。当前任意该头都会把 Cookie 设得更严，不会放宽客户端 IP。未配置 `trusted_proxies` 时，反代后的登录限速桶会塌成代理地址。
- [x] 半开恢复候选的提交后失败已归还探测占用与紧急兜底额度，回归测试 `TestPostCommitClientGoneReleasesProbeHold`；探测 goroutine panic 兜底与测试竞态修复已落地。

明确不做，除非另开一项并写明客户端：Gemini 入站、Rerank 互转、订阅 OAuth、Responses WebSocket、提示词软亲和、水平扩展、多实例部署 / 迁移互斥、models.dev 自动计价。gpt-load 里值得以后单独立项、但排在本页四批之后的，是凭据加模型的短冷却、API Key 协议白名单、`previous_response_id` 钉扎，以及上游没回成本时的手动单价。

## 7. 完成门槛

- [x] 已落地项有对应 Agent Note。Cookie 只信可信代理仍未做，本页保持未勾；能力快照已实施。
- [x] 2026-09-22 本地构建与测试、前端类型检查/lint/单测通过；具体文件与用例数随代码演进，以最近一次 CI 结果为准，不再在此维护易过期的统计数字。未跑浏览器验收，也未执行 Compose。
- [ ] 部署、队列和流式改动有对应的失败路径测试，不只靠阅读。

## 8. 审计遗留

以下问题在 2026-11-01 全仓静态审计中列出，源码核对后仍开放；事实已写入对应模块文档的「已知边界」，此处只做跨模块索引。

- [ ] 管理接口对全局代理（`proxy_url` / `proxy_pool`）与渠道代理仍明文返回；渠道自定义头与头模板头值已打码并提供按需明文接口（[server-auth.md](modules/server-auth.md)）。
- [ ] 上游错误文本进入请求状态、管理台 SSE 与对话留档时不脱敏（[relay.md](modules/relay.md)）。
- [ ] 渠道自定义头头名不做敏感名拦截（[storage-secrets.md](modules/storage-secrets.md)）。
- [ ] 主密钥派生为单次无盐 SHA-256；debug 日志对非标准命名的凭据头不截断（[server-auth.md](modules/server-auth.md)）。
- [ ] seal 轮换 / re-seal 工具与 `seal` 包单测（`db/migrate` 已有编号迁移单测）（[storage-secrets.md](modules/storage-secrets.md)）。
- [ ] Chat SSE 解析器专项单测（[web-next.md](modules/web-next.md)）。
- [ ] 请求体内存预算按实际 3 份拷贝修正口径（[relay.md](modules/relay.md)）。
