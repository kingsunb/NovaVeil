# Agent Note: 对齐 opencode 2.7.0 客户端形态

Status: implemented

## 问题

上游 OpenCode 公开发布 2.7.0（2026-12-30 在华为云上海服务器实装核对），与 NovaVeil 当前对齐基线 2.4.5 相比，官方免费档客户端请求体有三处漂移：

1. User-Agent 内嵌版本升到 `opencode/latest/2.7.0/cli`（二进制实取）。
2. 系统提示整体改写：`# Harness` 新增 `<system-update>` 与 `<background-result>` 说明、并行调用规则；`# Code Mode` 由「Code Mode tools (call only inside execute)」目录改为 `search(...)` + Runtime API（`tools.classify`）+ Namespaces（`automation`、`opencode`）；`<env>` 块把「Prefer /tmp/opencode」移出块外。
3. 工具集由 13 个减为 11 个：移除 `experimental_image_generate` 与 `webfetch`；保留的 `edit`、`execute`、`read`、`shell`、`subagent` 描述变化，`grep` 参数 `literal` 描述扩写，`read` 参数 `limit` 由 `minimum: 0` 改为 `exclusiveMinimum: 0`，`shell` 新增 `persistent` 参数并改写 `timeout` 与描述。

体检模板与免费档整形共用同一份实抓模板，不同步会继续向官方客户端发旧系统提示与旧工具定义，触达上游形态门禁。

## 决定

- `internal/model/opencode_protocol.go` 的 `opencodeV2ClientVersion` 升到 `2.7.0`；`internal/builtin/builtin.go` 内置官方渠道静态 `User-Agent`、`internal/relay/opencode_free.go` 运行时覆盖注释、`docs/modules/relay.md` 与相关测试断言同步到 `opencode/latest/2.7.0/cli`。二进制仍内嵌 Bun 1.4.4，`bunRuntimeVersion` 与 `bunClientHello` 指纹保持不变。
- `internal/relay/opencode_probe_v2.json` 按 2.7.0 实抓重建：`system` 换成 139 行新版官方提示，动态字段仍只有 `{{MODEL_NAME}}`、`{{MODEL_ID}}`、`{{DATE}}`、`{{WORKDIR}}` 四处；`tools` 换成实抓 11 个工具（按实抓顺序与逐字节定义）。
- `internal/relay/opencode_tools.json` 同步更新 11 个工具的 `description` 与 `parameters`；保留 `experimental_image_generate`、`patch`、`todowrite`、`webfetch` 四条旧客户端历史定义不动（`patch` 有回归测试锁定，且不参与官方模板比对）。
- 请求头集实抓无变化（`Authorization`、`Content-Type`、`User-Agent`、`b3`、`traceparent`、`x-opencode-client`、`x-opencode-project`、`x-opencode-session`、`x-opencode-session-id`、`x-session-affinity`、`x-session-id`、`Accept: */*`），无需改头逻辑；body 键序仍为 `model / messages / tools / stream / stream_options / max_completion_tokens`，`max_completion_tokens` 实抓仍为 `32000`，正文整形与体检模板键序不变。
- `internal/relay/opencode_account_probe_test.go` 的期望工具列表更新为 2.7.0 的 11 项顺序；`internal/relay/opencode_account_probe.go` 模板来源注释更新为 2026-12-30 2.7.0 实抓。

## 备选方案

- **只升 UA 版本，不动系统提示与工具集** — 变更最小；但 2.7.0 客户端真实请求会命中旧模板比对，新工具描述/参数与官方不一致，等于把形态漂移留给线上 429，否。
- **保留旧工具定义并追加 2.7.0 定义** — 可兼容旧客户端；但模板工具集由官方集决定，重复工具会被上游视为非官方形态，且体检模板必须单一实抓快照，否。
- **删除 `opencode_tools.json` 里已下线的历史条目** — 让定义文件只反映当前版本；但会破坏既有 `patch` 回归测试与其他历史兼容用例，且这些条目不进入官方模板，保留无副作用，否。
- **在 `opencode_free.go` 的整形里强制移除客户端 `reasoning_effort`** — 2.7.0 实抓的默认请求无该字段；但旧客户端仍可能带，且字段存在与否属于客户端/模型差异，上游未以此拒收，强行剥离反而破坏客户端显式参数，否。

## 后果

- 免费档整形对 2.7.0 官方客户端真实请求逐字段幂等：系统提示前缀命中官方模板、11 个工具定义逐字节一致、键序不变，不再被替换或改名。
- 体检请求发出 2.7.0 同构的系统提示与工具集；上游若再次调整核心工具描述或提示段，需要重抓并更新模板与 `ocProbeExpectedV2Tools`。
- 历史 `experimental_image_generate` / `webfetch` 客户端工具不再命中官方集，出站会按摘要别名改名并保留客户端 schema。
- 免费档官方客户端的 `reasoning_effort` 字段在 2.7.0 默认请求中不再出现，NovaVeil 不改写该字段，新旧客户端行为均原样透传。

## 验证

由用户执行（AGENTS 禁止 AI 运行 build/test/vet）：

```sh
go test ./internal/relay -run 'TestShapeOpencodeFree|TestOcProbeRawRequestMatchesRealClient|TestEnsureOfficialOpencodeSystem|TestEnsureOfficialV2Toolset' -v
go test ./internal/client ./internal/model ./internal/builtin -v
pnpm verify-notes
```

- 实抓命令（上海服务器 `/root/cap270.py` 本地转发 `127.0.0.1:19970/openai/v1`，官方客户端 `OPENCODE_CONFIG_CONTENT='{"providers":{"opencode":{"settings":{"baseURL":"http://127.0.0.1:19970/openai/v1"}}}}' opencode run --standalone -m opencode/deepseek-v4.1-flash-free "Reply with exactly: ok"`）：抓得 11 工具正文 21214 字节、标题正文 2143 字节，请求头集与 2.3.0 一致。
- 官方客户端直连（不经过本地转发、匿名 HOME）返回 `ok`，确认 2.7.0 形态可正常请求上游；经本地 Python 转发出现 429 属于转发端 TLS 指纹与官方 Bun 不一致的旁路现象，不作为上游额度结论。
