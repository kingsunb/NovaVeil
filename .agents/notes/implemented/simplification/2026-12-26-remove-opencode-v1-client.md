# Agent Note: 删除 OpenCode v1 客户端分支与遗留形态

Status: implemented

## 问题

OpenCode 1.x 免费档已停售，官方不再为 1.x 客户端提供免费模型。NovaVeil 已先后下线四条内置 v1 免费渠道并删除临时恢复的 `OpenCode Free V1`，当前内置只保留 `OpenCode Free V2` 与两条备用，均为 v2 形态。但生产代码、模板、抓包与测试仍保留一套可由 `OpencodeLane="v1"` 或旧 `/zen` 路径进入的 v1 客户端形态：1.x User-Agent、`msg_` 请求号、会话头子集、顶层字段黑名单与 32000 上限、CRLF system 归一、唯一 `read` 工具占位，以及 v1 体检模板。

这些分支已经没有真实官方客户端对应，继续保留会把过期指纹、额外字段规则和双份测试当成现行契约，也让共享的会话派生与免费档整形继续携带无用的档位参数。每次官方客户端升级都要额外核对这些不再使用的形态，维护收益为零。

## 决定

免费档只保留现役 v2 官方客户端形态；渠道上的 `OpencodeLane` 值不再参与任何请求整形、诊断或体检分支。

### 删除范围

- `internal/model/opencode_protocol.go` 只保留 `opencodeV2ClientVersion` 与 `OpencodeV2UserAgent`，删除 v1 UA、v1 provider-utils UA、v1 Bun 版本常量和 `OpencodeV1UserAgent`、`OpencodeV1Lane`、`OpencodeLaneOf`。`internal/helper/fetch.go` 的模型同步与探测路径对旧 zen 路径也统一写 `model.OpencodeV2UserAgent()`。
- `internal/relay/opencode_free.go` 删除 v1 模板、UA 拼接、键序 `v1ChatKeyOrder`、顶层黑名单、`max_tokens: 32000` 补齐、`tool_choice`/beta query 补齐、system CRLF 归一等全部 v1 分支。现行签名为 `shapeOpencodeFreeBody(body, protocol)` 与 `shapeOpencodeFreeBodyWithEnv(body, protocol, env)`；免费档统一写 `model.OpencodeV2UserAgent()`、`Accept: */*`，Chat 键序只使用 `v2ChatKeyOrder`，未知键按字母序追加，保留客户端的 `max_completion_tokens` / `store` / `prompt_cache_key`。
- `internal/relay/opencode_tool_alias.go` 的 `ensureOfficialToolset(body)` 固定使用 v2 官方工具模板；`ensureOfficialOpencodeSystem`、`ensureOfficialOpencodeInstructions` 去掉档位参数。Chat 官方模板合并、Responses / Anthropic 只补缺失核心工具及响应别名还原等 v2 契约不变。
- `internal/relay/random_headers.go` 删除 v1 头子集、v1 `global` 项目号回退与 v1 trace 差异。`OpencodeCompat` 渠道统一把 root 会话写入 `x-opencode-session` / `x-session-affinity` / `X-Session-Id`，`x-opencode-session-id` 始终保留 child（缺失时回退会话号）；`x-opencode-project` 只原样保留合法 40 位小写十六进制值，其余按渠道稳定派生 40-hex。免费档不注入 `x-opencode-request`，并显式删除客户端残留的同名头。
- `internal/utils/opencodeid` 删除 `GenerateMessageID`、`GenerateRequestID`、`UserMessageID`、`UserTurn`、`turnFingerprint`、`carriesToolResult`、`messageIDStore` 等 v1 消息号与 turn 专用逻辑，ID 生成器只保留会话降序编码；保留 `GenerateSessionID`、`ConversationSeed`、`firstUserTurn` 与会话派生函数 `ScopedSessionID`、`SessionIDFromSignal`、`DeriveSessionID`、`DeriveSessionIDForAccount`、`SessionIDForAccount`、`ProjectIDForLane`、`DerivedProjectID`，共享函数去掉 `v1Lane` 布尔参数，v2 派生结果不变。
- `internal/relay/opencode_account_probe.go` 删除 `opencode_probe_v1.json` 的嵌入、v1 模板与档位分支；体检只使用 `opencode_probe_v2.json`，`ocProbeClientBody(modelName, displayName, question, maxOutput)` 只装配 v2 形态，项目头始终按 v2 规则发送。
- 删除 `internal/relay/opencode_probe_v1.json` 与 `internal/relay/testdata/captures/` 下五份 v1 实抓；同步清理 `internal/helper`、`internal/client`、`internal/utils/opencodeid`、`internal/relay` 中 v1 专属测试、fixture 与旧签名调用，保留 v2 键序、工具别名、会话派生、关联头、上游透传/转换及体检契约测试。

### 保留边界

- `internal/builtin/builtin.go` 的三条内置免费渠道 `OpenCode Free V2`、`OpenCode Free V2 备用1`、`OpenCode Free V2 备用2` 与其 `OpencodeLane: "v2"` 保留；免费档现役 v2 行为、共享函数、v2 体检模板与三条内置渠道均不变。
- `internal/model/channel.go` 的 `OpencodeLane` 字段、`channels.opencode_lane` 数据库列与历史迁移 `internal/db/migrate/026.go` 及其测试保留，注释标明仅兼容存量配置。本次不新增迁移、不清库、不改写历史迁移。
- 存量库或自建配置里旧的 `opencode_lane="v1"` / 空值不再报错，也不再有 1.x 出站语义；命中免费档整形的渠道统一按当前 v2 形态出站。字段只保留数据兼容，运行时不再读取其值做分支。

## 取代检查

- 部分取代 [下线 OpenCode 1.x 免费档渠道](../feature/2026-11-17-retire-opencode-v1-channels.md) 与 [彻底删除 OpenCode Free V1 渠道](../bug-fix/2026-11-19-remove-restored-opencode-free-v1.md) 中“v1 整形代码与模板保留供自建渠道复现”的遗留范围；两篇下线内置 v1 渠道的决定仍有效，已就地更新事实并互链。
- 完全取代 [v1 档出站顶层黑名单与 max_tokens 补齐](../../archived/bug-fix/2026-10-30-opencode-v1-top-level-alignment.md)（已冻结为历史快照）。其独有实验结论仅对应已停售的 1.x：顶层新式参数本身不触发拒绝，当时必要的 CRLF system 与工具数条件不构成现行 v2 契约，也不作为恢复 v1 分支的理由；若上游未来要求支持新的客户端世代，必须按现行官方客户端重新实抓取证并另立决定。
- 更新 [OpenCode 代理账号批量体检](../feature/2026-10-24-opencode-proxy-account-probe.md) 中的 v1 模板、`msg_` 请求号与 `global` 项目号描述；v2 体检、自动体检和台账语义不变。同步 [Bun ClientHello 实抓更新](../bug-fix/2026-10-24-bun-clienthello-sigalgs-update.md) 的版本同步清单：两处 Bun 版本须一致，`opencodeV2ClientVersion` 单独维护 UA 版本。
- 其他较早笔记中散见的 v1 实抓、旧符号或旧行为只作为当时取证背景，不再代表现行代码；其中仍生效的 v2 对齐、会话派生、头白名单、工具别名与体检决定继续有效。

## 备选方案

- **保留 `OpencodeLane="v1"` 供自建渠道或旧客户端对照实验**：最强理由是此前下线内置渠道的笔记明确保留了该路径，可用于复现 1.x。但 1.x 免费档已停售、内置 v1 渠道已全部删除，用户也确认不再需要；保留会让不可验证的过期形态继续被文档与测试维护，故删除。
- **只删除已无引用的死代码，保留仍可由配置触发的 v1 分支**：最强理由是改动更小、不改变存量自建配置。但只要字段仍能驱动旧形态，模板、抓包、测试和每次升级的指纹核对面就不会减少，且与“统一现役 v2 形态”的目标相反，故一并删除 live 分支。
- **连同 `OpencodeLane` 字段、`opencode_lane` 列与历史迁移 026 一起删除**：最强理由是彻底消除旧概念。但字段与迁移涉及存量数据库兼容和历史迁移不可改写，超出“只删 v1 客户端逻辑、保留 v2 共用契约”的范围，且需要额外数据迁移；本次保留兼容壳与数据，只删除运行时分支。

## 后果

- **收益**：免费档只剩一套 v2 出站形态，1.x UA、`msg_`、少头、`global` 项目号、顶层黑名单、32000 上限、CRLF 归一、`read` 占位与 v1 模板全部退出生产、测试和文档契约；后续官方客户端升级只需核对 v2 与共享 Bun 指纹，减少漂移面与误维护。
- **代价与已知上限**：不再支持 OpenCode 1.x 客户端形态或复现实验；存量自建 `opencode_lane="v1"` 渠道与旧 `/zen` 路径统一按 v2 形态出站，可能不再满足旧的 1.x 专属断言。`OpencodeLane` 字段与数据库列成为兼容壳，代码审阅者不应再给它新增分支。
- **重访信号**：上游重新为某代旧客户端提供免费档，或要求兼容不同于当前 v2 的新客户端形态时，按最新官方客户端实抓另立决定；不要从本笔记恢复已删模板。

## 验证

由用户执行（仓库规则禁止 AI 运行构建、测试与 `pnpm` 校验）：

```sh
go build ./... && go test ./...
pnpm verify-notes
```

现行契约由更新后的 `internal/relay/opencode_free_test.go`、`opencode_protocol_contract_test.go`、`random_headers_test.go`、`opencode_account_probe_test.go` 与 `internal/utils/opencodeid/session_anchor_test.go` 等 v2 测试守护；`internal/db/migrate/026_test.go` 继续守护历史列的迁移兼容。
