# Agent Note: 日志错误现场复制与下载

Status: implemented

## 问题

日志页能展示失败请求的尝试时间线、上下文预估、错误文本和请求/响应体，但这些信息分散在详情弹窗与错误日志条目中，管理员无法一次性带走完整现场。只截屏或复制可见文字会漏掉尝试级 `fixed_tokens`、窗口、密度与上下文摘要等隐藏字段，难以定位预估偏差和上游 400 的原因。

## 决定

- 失败/取消请求的「错误信息」面板标题栏增加「复制」「下载」按钮；持久化错误日志的每条记录也提供同样的「复制」「下载」按钮，无需先展开详情。
- 导出为带 schema 标识的格式化 JSON：请求现场为 `novaveil.request-trace.v1`（`schema`、`exported_at`、`request`、`request_body`、`response_body`），错误日志为 `novaveil.error-log.v1`（`schema`、`exported_at`、`error_log`）。
- 导出时重新调用 `getRequestBody` / `getResponseBody` 获取已加载的最新预览，接口失败则保留当前页面已加载内容；持久化错误日志直接导出当前记录。
- 复制优先走 `navigator.clipboard.writeText`，不可用时回退到隐藏 `textarea` 与 `document.execCommand("copy")`；下载复用 `downloadJson`，文件名分别为 `novaveil-request-<id>.json` 与 `novaveil-error-<id>.json`。
- 尝试时间线在 `fixed_tokens > 0` 时追加显示固定提示开销，前端类型补齐后端已输出的 `fixed_tokens`、终态 `error`/`class` 与错误日志代理字段。
- 导出只发生在管理员浏览器本地，不新增后端接口；请求/响应体现有截断与脱敏边界不变，导出内容包含管理员在页面上已可见的请求与响应正文。

## 备选方案

- **只复制页面可见文字**：实现最小，但会丢失尝试级固定开销、窗口、密度样本数与上下文状态等排查必需字段，否掉。
- **新增后端导出接口统一生成文本**：格式集中，但需要新增鉴权接口与序列化契约，而所需数据已在前端状态或现有请求体接口中，否掉。
- **导出剔除请求/响应正文**：可减少敏感内容外带，但排查上下文估算和上游拒绝原因需要原始请求形态，且这些正文本来就在管理员日志页可见，否掉。
- **仅在错误日志列表提供按钮**：实时请求失败时还没有可用的持久化记录，无法第一时间带走现场，因此实时错误面板与持久化列表都提供。

## 后果

- **收益**：失败现场可一键复制或保存为结构化 JSON，包含排查上下文预估与上游 400 所需的完整尝试链、`fixed_tokens`、错误文本及请求/响应预览，便于直接交给维护者或自动化分析。
- **代价与已知上限**：导出文件/剪贴板包含请求与响应正文，离开浏览器后的保管责任由管理员承担；请求结束后页面只保留 `64KB` 预览，因此超大上下文请求的正文不是全量；剪贴板权限不可用且回退复制失败时会提示改用下载。
- 相关字段来源见 [上下文窗口与上下文预估日志可见性](./2026-11-25-opencode-free-global-context-window-and-context-log.md)，估算口径见 [上下文 token 密度改为两段式拟合与窗口安全余量](./2026-12-26-context-token-density-two-stage-fit.md)。

## 验证

- `cd web-next && pnpm typecheck && pnpm test -- src/pages/Logs.test.tsx && pnpm lint`
- `pnpm verify-notes`
