# 提交静态审计（2026-11-26 至 2026-12-07）

结论：审计发现的 3 项问题（1 项 P1、2 项 P2）均已在 `e738c33` 修复并推送 GitHub，回归测试和自动检查通过。PR #29、#30 已合并，处理过程中修复了 `ws` 高危依赖漏洞。

## 范围与证据边界

- 时间按上海时区，从 `2026-11-26T00:00:00+08:00` 到本次同步完成。
- 审计基准主分支：`4d753057ef7263677010c18867d6bb205d8f20d6`；比较基线：`d8b141e12d1f48defbd085854e32ce0c8f2c6f44`。后续修复提交为 `e738c331f7b25f0f8754ecc9726845198dc62bea`。
- 期间提交共 26 个，包含本次 PR 处理产生的提交；比较范围另含 11 月 21 日创建、11 月 26 日合入的 2 个依赖提交，共 28 个提交、52 个变更文件。
- 阅读提交差异，并沿调用链核对上下文估算、路由、用量学习、Bun 连接重放、OpenCode 整形、配置迁移、前端设置与发布工作流。依赖核对覆盖版本与锁文件、JWT 使用方式、协议转换中的角色保留和漏洞公告；上游依赖未做全量源码审计。
- 按仓库要求，本地不执行编译、测试、安全扫描或服务启动。下文的通过结果来自 GitHub 自动检查；没有执行攻击载荷、真实性能测量或正式发版。
- 本次未运行官方 OpenCode 客户端、未抓取真实上游请求，因此不对 v2.4.5 的完整头集合、工具形态与 TLS 握手对齐作实抓背书。

## 审计发现与修复

下列问题描述是 `4d75305` 的审计快照。本轮修复状态：

| 问题 | 修复行为 | 回归证据 |
|---|---|---|
| P1 媒体扫描递归 | 删除任意 JSON 子树递归，按协议内容位置固定层数扫描；未知字段按文本计数 | 2 万层嵌套、非内容媒体样例、Gemini 和工具结果用例，以及嵌套规模基准 |
| P2 重复发布 | 构建前、上传前读取远端标签并核对实际提交；远端读取失败与既有 Release 缺失标签均中止 | 标签脚本测试，覆盖轻量/附注标签、提交不匹配和构建期间标签变动；接入 test 工作流 |
| P2 跨协议环境 | 转换前提取入站声明并传递 `model.PromptEnvironment` 快照 | 真实转换链覆盖两档、流式/非流式、后台覆盖优先和调用方正文不可变 |

修复未引入全局 JSON 深度截断：媒体估算直接取消不受协议约束的递归，避免误计工具参数中的媒体样例，也不为未知透传字段新增深度限制。本地只做静态核对，回归已由 GitHub CI 执行；未触发正式 Release，嵌套规模基准尚未运行。

修复提交 `e738c33` 的验证证据：

| 检查 | 结果 | 证据 |
|---|---|---|
| 前端构建、6 项标签脚本测试、Go 全包测试（包含新增媒体与环境用例） | 通过 | [test](https://github.com/kingsunb/NovaVeil/actions/runs/47804766474) |
| Go vet、gosec 高危门禁、govulncheck、pnpm 高危漏洞门禁 | 通过 | [security-scan](https://github.com/kingsunb/NovaVeil/actions/runs/47804766367) |
| 前端类型检查与单测、Go 全包测试与 vet | 通过 | [Docker 发布前测试门禁](https://github.com/kingsunb/NovaVeil/actions/runs/47804766465/job/146579722238) |
| 笔记树、格式、归档封印 | 通过 | [Verify Agent Notes](https://github.com/kingsunb/NovaVeil/actions/runs/47804766425) |

Docker 镜像构建与发布仍属后续自动流水线，以上证据只覆盖已完成的测试门禁，不表示镜像已经发布。

### 1. P1：媒体扫描无深度限制，深层 JSON 会反复扫描子树

引入提交：`b9fd11c`。位置：[context_fit.go](../../internal/relay/context_fit.go#L107)，入口：[handler.go](../../internal/relay/handler.go#L260)。

`walkMedia` 对整个请求的每个对象、数组调用 `gjson.Result.ForEach`，然后递归进入子节点，没有深度上限、节点预算或取消检查。锁定版本 gjson 1.20.7 的 `ForEach` 通过 `parseAny` / `parseSquash` 扫过完整子树，才能取得子节点的原始 JSON；递归下一层又扫描同一段内容。对于单链嵌套数组，深度为 d 时，请求长度随 d 线性增长，累计扫描量随 d 的平方增长，调用栈也随深度增长。

触发前提是持有可调用现有分组的 API Key。请求在合法 `model`、`messages` 之外带一个深层嵌套的扩展字段即可进入扫描；此时尚未经过跨协议转换器的完整解析。入站字节预算限制大小，但没有限制嵌套深度。`handler.go` 在判断 `ContextFitEnabled` 之前就无条件调用估算，因此关闭上下文过滤仍会进入该路径。

影响：少量深层请求即可大量占用 CPU；请求取消后，当前递归不会主动退出。此结论来自调用链与算法结构，未测量实际耗时或进程崩溃阈值。

修复方向：在输入边界限制 JSON 深度，并将媒体扫描限定到各协议的内容字段，避免递归扫描无关扩展字段和工具 schema（参数结构定义）。补充深层数组、深层对象、无媒体请求和取消场景的行为与复杂度验证。

依赖证据：[gjson v1.20.7 ForEach](https://github.com/tidwall/gjson/blob/v1.20.7/gjson.go#L270)、[parseSquash](https://github.com/tidwall/gjson/blob/v1.20.7/gjson.go#L1090)。

### 2. P2：重复发布同一版本会让二进制与源码标签不一致

引入提交：`55f69d9`。位置：[release.yaml](../../.github/workflows/release.yaml#L95)。

工作流按当前 `GITHUB_SHA` 构建二进制。若该版本的 Release 已存在，就直接执行 `gh release upload --clobber`，没有核对既有 tag 指向的提交。

触发方式：先在提交 A 发布 `v1.0.0`，再从提交 B 手动填写同一版本。第二次运行会把 B 的二进制与校验文件覆盖到原 Release，而 `v1.0.0` 标签和源码归档仍指向 A。校验和只验证产物自身，无法证明其对应标签源码。

影响：发布页的源码、版本标签与可执行文件失去对应关系，影响故障追溯和按源码重建。此路径已静态确认，未实际发布任何版本。

修复方向：构建、上传前解析既有标签对应的实际提交；与本次构建提交不一致时立即失败。允许重复发布的范围限定为同一提交。

### 3. P2：Codex 环境声明在 Responses 转 Chat 后被忽略

引入提交：`0ef8321`。位置：[opencode_client_env.go](../../internal/relay/opencode_client_env.go#L51)、[opencode_free.go](../../internal/relay/opencode_free.go#L322)；调用方：[upstream.go](../../internal/relay/upstream.go#L797)。

`parseOpencodeClientEnv` 只有 Responses 分支读取 user 消息里的 Codex `<environment_context>`；Chat 分支只读 system/developer 中的 `<env>`。实际跨协议路径在 `OnOutboundRawRequest` 中对已经转换的请求调用整形，并传入出站协议。

触发方式：Codex 通过 Responses 发送独立 user 环境消息，分组选择 Chat 协议的 OpenCode 免费模型。axonhub 转换保留 user 角色，将内容放入 `messages[].content`；环境提取随之进入 Chat 分支，整条 user 环境声明被跳过。未配置后台覆盖时，新注入的系统提示写入 `Working directory: unknown`，平台沿用模板值，即使原始请求明确声明了目录与平台。

影响：该路径没有实现新增功能承诺的客户端环境采用，且新注入的环境会与保留的用户环境消息矛盾。现有环境测试只验证直接解析和同协议整形，没有覆盖 Responses 到 Chat 的完整调用链。这里不推断真实上游是否因此拒绝请求。

修复方向：在转换前按入站协议提取环境，并通过强类型字段传递给出站整形；保持后台显式覆盖优先，补充跨协议契约测试。

依赖证据：[Responses 入站保留消息角色](https://github.com/looplj/axonhub/blob/69569658fa13/llm/transformer/openai/responses/inbound.go#L626)、[Chat 出站消息转换](https://github.com/looplj/axonhub/blob/69569658fa13/llm/transformer/openai/outbound_convert.go#L55)。

## PR 处理结果

| PR | 变更与处理 | 合并提交 |
|---|---|---|
| [#30](https://github.com/kingsunb/NovaVeil/pull/30) | 7 项前端依赖更新；补充 `ws 8.22.0 → 8.23.1`，合入最新主分支后等待检查通过 | `b7dc2bd` |
| [#29](https://github.com/kingsunb/NovaVeil/pull/29) | `charmbracelet/log 1.0.0 → 1.0.1`、`golang-jwt/jwt/v5 5.3.1 → 5.4.0`；合入包含 ws 修复的主分支后等待检查通过 | `4d75305` |

两者原始安全扫描均被 `ws` 的 [GHSA-37g9-w4hg-h9qr](https://github.com/advisories/GHSA-37g9-w4hg-h9qr) 阻塞：8.x 的修复版从 8.23.0 开始。该依赖位于 happy-dom 测试链；本次通过 pnpm 11.21.0 仅更新锁文件，保留 `cross-spawn 7.1.2`。初始笔记门禁运行时尚无 `dependencies` 标签，后续标签事件的检查已通过，无需修改门禁。

JWT 5.4.0 收紧换行和部分 MapClaims（通用声明映射）的解析；项目签发、验证使用 `RegisteredClaims`（标准声明结构），并要求过期时间、签发者、受众及 HS256 算法。静态核对未发现此次升级造成的现有登录契约冲突。

## 自动检查证据

| 对象 | 已通过的检查 | 证据 |
|---|---|---|
| #30，提交 `8cfd1a6` | Go 全包测试；执行前包含前端构建 | [test](https://github.com/kingsunb/NovaVeil/actions/runs/47760105944) |
| #30，提交 `8cfd1a6` | Go vet、gosec 高危门禁、govulncheck、pnpm 高危漏洞门禁 | [security-scan](https://github.com/kingsunb/NovaVeil/actions/runs/47760105933) |
| #30，提交 `8cfd1a6` | 前端类型检查、lint、单测与覆盖率、构建与包体积、端到端与无障碍检查 | [web-next CI](https://github.com/kingsunb/NovaVeil/actions/runs/47760106012) |
| #30，提交 `8cfd1a6` | 笔记树、格式、归档封印与 PR 门禁 | [Verify Agent Notes](https://github.com/kingsunb/NovaVeil/actions/runs/47760105926) |
| #29，提交 `c49f8a0` | Go 全包测试；执行前包含前端构建 | [test](https://github.com/kingsunb/NovaVeil/actions/runs/47760460176) |
| #29，提交 `c49f8a0` | Go vet、gosec 高危门禁、govulncheck、pnpm 高危漏洞门禁 | [security-scan](https://github.com/kingsunb/NovaVeil/actions/runs/47760460235) |
| #29，提交 `c49f8a0` | 笔记树、格式、归档封印与 PR 门禁 | [Verify Agent Notes](https://github.com/kingsunb/NovaVeil/actions/runs/47760460367) |

PR 合并后的审计基准 `4d75305` 与已通过检查的 `c49f8a0` 具有相同 Git 树：`ff0ba0a307c42470ba5fe34fb0f30b21773aad49`。这组 PR 证据不包含 Windows 交叉编译、正式 Release 验收或新增缺陷的回归验证；修复后的回归证据见前文。两份原始 PR 的模板工作流曾出现 `startup_failure`，该 opened 事件工作流不在后续同步时重跑；本次合并依据是表中对应提交的检查。

本地可由用户执行以下 3 条命令：

```powershell
go build ./...
go test ./internal/client ./internal/db/migrate ./internal/relay ./internal/server/auth
pnpm --dir web-next typecheck
```

## 提交覆盖清单

以下包括比较范围全部 28 个提交；前两项创建于时间窗口之前，其变更在窗口内经 PR #23、#24 合入。日期按上海时区。

| 提交 | 日期 | 审阅主题 |
|---|---|---|
| `5ff56a7` | 11-21 | #23 的 Go 依赖更新 |
| `77eb526` | 11-21 | #24 的前端依赖更新 |
| `58077e5` | 11-26 | 合并 #23 |
| `94f7b74` | 11-26 | 合并 #24 |
| `652e430` | 11-26 | Go / Node 工具链、axonhub 协议转换升级 |
| `55f69d9` | 11-26 | 手动 Windows Release 与许可证识别 |
| `c9a1bf0` | 11-26 | CHANGELOG 保持 Unreleased |
| `b9fd11c` | 11-26 | 媒体载荷估算与密度口径 |
| `045893d` | 11-26 | 删除免费档全局窗口、迁移 35、设置页删除 |
| `796f960` | 11-26 | Codex 默认请求头模板 |
| `0ef8321` | 11-30 | Bun 重放、客户端环境、工具描述不换行空格 |
| `11471ec` | 11-30 | Go 与前端依赖更新 |
| `654374f` | 11-30 | gjson 更新 |
| `e9594bb` | 11-30 | #28 前端依赖更新 |
| `b9dd239` | 12-02 | 工具描述笔记链接修复 |
| `b490f87` | 12-02 | 同一链接修复的主分支提交 |
| `b28b38d` | 12-02 | cross-spawn 安全补丁 |
| `e799743` | 12-02 | 合并 #28 |
| `9703efb` | 12-02 | #27 同步主分支 |
| `01e398d` | 12-02 | 合并 #27 |
| `03059a1` | 12-05 | #29 日志与 JWT 更新 |
| `9f89611` | 12-05 | #30 前端依赖更新 |
| `caa85d4` | 12-07 | OpenCode v2 UA 2.4.5 |
| `2cd38c2` | 12-07 | ws 安全补丁 |
| `8cfd1a6` | 12-07 | #30 同步最新主分支 |
| `b7dc2bd` | 12-07 | 合并 #30 |
| `c49f8a0` | 12-07 | #29 纳入主分支与 ws 修复 |
| `4d75305` | 12-07 | 合并 #29 |
