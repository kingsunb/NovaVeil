# Agent Note: OpenCode 免费档注入提示改写为客户端环境

Status: implemented

## 问题

免费档整形注入的官方系统提示里，`<env>` 块此前用网关进程 cwd 和模板固定的 `Platform: linux` / `Is directory a git repo: no`（见 [Bun sidecar TLS 行为](2026-10-26-opencode-bun-sidecar-tls-behavior.md) 第 8 项）。这有两个问题：网关是远程服务，它的 cwd 对真实客户端没有意义，等于泄漏服务器路径；跨平台客户端（Windows/macOS）被描述成 Linux。客户端自己 system/developer 里的 `<env>` 或 Codex `<environment_context>` 声明也完全被忽略，导致注入块与客户端真实环境矛盾。

## 决定

新增 `internal/relay/opencode_client_env.go`：

- `parseOpencodeClientEnv` 在整形前从**客户端原始请求**提取环境：Chat/Anthropic 的 system/developer 文本里的 `<env>` 块，Responses 的 `instructions` 与 user 消息里的 Codex `<environment_context>`（`cwd`/`workspace_root`/`platform`/`is_git_repo`）。只读指令通道，不扫描任意用户散文。
- `mergeOpencodePromptEnv` 合并优先级：后台 `prompt_environment` 显式值优先，客户端声明只补空位。
- 跨协议请求在 `sendConverted` 中按入站协议、从脱敏后的原始正文提取环境，早于身份别名替换；`conversionMiddleware.opencodeEnvironment` 持有本轮快照，`shapeOpencodeFreeBodyWithEnv` 消费快照，不按出站协议重读用户声明。同协议入口仍由 `shapeOpencodeFreeBody` 解析。
- 路径值经 `sanitizeOpencodeEnvValue` 校验（≤256 字节、拒控制字符与 `<`/`>`、行分隔符），平台仅接受 `linux/darwin/win32`。

`renderOfficialOpencodeTemplate`、`ensureOfficialOpencodeSystem`、`ensureOfficialOpencodeInstructions` 改为接收解析后的 `model.PromptEnvironment`；`Working directory` 未声明时写 `unknown`，不再回退 `os.Getwd()`。体检探针（`ocProbeClientBody`）仍用运行时 cwd，作为诊断用的合成客户端身份。

## 备选方案

- **全字段对齐 opencode2api 的 unknown**：工作目录、平台、git 全部 unknown；但会让未声明客户端失去官方模板既有取值，且社区实现仅作参考，故只把"会泄漏网关主机"的工作目录默认改 unknown，其余保留模板值，客户端声明时覆盖。
- **保留运行时 cwd（旧决定）**：实现最简单，但泄漏服务器路径且对远程客户端无意义，问题未解决。
- **同时让工具描述跟随客户端平台**：会改写追加的官方工具定义字节，触碰上游对核心工具的逐字节比对，风险高，另行评估，本次不做。
- **只处理 `<env>` 不处理 Codex `<environment_context>`**：Codex 类客户端拿不到自己的 cwd，覆盖不全。
- **转换后再从 Chat user 消息识别 Codex 环境块**：改动少，但会扩张 Chat 用户文本的解释边界，也不能保留转换前的声明来源；按入站协议提取并显式传递。

## 后果

- **收益**：注入的 `<env>` 反映客户端自报的工作目录与平台，跨平台客户端不再被写成 Linux；不再泄漏网关 cwd；Codex 客户端的环境声明被采用。
- **代价与已知上限**：后台设置仍是显式覆盖，优先级高于客户端；工具描述里的平台措辞仍只跟随后台设置（未跟随客户端），已知边界，见上；客户端 `<env>` 与注入块可能同时出现在正文（注入在前、原文追加在后）。

## 验证

```sh
go test ./internal/relay -run 'TestParseOpencodeClientEnv|TestMergeOpencodePromptEnv|TestShapeOpencodeFreeBody(UsesClientEnvironment|UnknownWorkdir)|TestOpencodeConvertedClientEnvironment' -v
```

跨协议契约用例通过真实转换器与测试上游检查两档免费渠道、流式/非流式、后台覆盖优先及原始请求不可变；命令由用户或 CI 执行。
