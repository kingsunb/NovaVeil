# Agent Note: Codex 模板版本内置动态解析与 24 小时检测

Status: implemented

## 问题

请求头模板的 codex User-Agent 把版本号写死在设置值里，导致每次升级版本都只能改字面量；已部署环境保存的旧模板不会被默认设置覆盖，升级二进制后仍然停留在旧版本。同时管理员希望设置页能在不依赖频繁发版的情况下检测官方最新 Codex 版本，并可选地每 24 小时自动同步，但自动同步不能覆盖用户自定义的模板，也不能在离线或上游故障时破坏当前可用版本。

## 决定

1. 出厂 codex 模板的 User-Agent 使用两处 `{codex_version}` 占位符，内置常量 `CodexTemplateVersion = "0.180.0"` 作为离线兜底；`model.RenderHeaderTemplates` 在对外读取时渲染，`model.NormalizeHeaderTemplates` 在保存、启动缓存迁移、备份导入时把旧出厂形态字面量转回占位符。识别规则只匹配完整的出厂 User-Agent 形态且两处版本号一致，其他 User-Agent 原样保留。
2. `SettingGetString` / `SettingList` 对外返回渲染后的模板，缓存和数据库保存规范化后的占位符形态；`settingRefreshCache` 在启动时把已部署环境的旧字面量规范化并加密回写，因此升级程序后旧部署无需改设置即生效。
3. 远程版本解析独立于模板内容：`codex_version_state` 保存最新检测版本、已应用版本、检测时间与上次错误，`codex_version_auto_sync` 保存自动同步开关（默认关闭）。当前有效版本取内置常量与已应用远程版本的较大者，避免上游回退或程序升级导致版本倒退。状态更新与开关切换在 `op` 的互斥锁内串行，防止检测结果、手动应用和自动同步互相覆盖。
4. 新增 `internal/helper/codex_version.go` 负责上游检测，后台任务 `TaskCodexVersionCheck` 每 24 小时运行一次并在启动时按上次检测时间最多补检一次；检测先查 npm `@openai/codex` 最新版，失败回退 GitHub Release；配置全局代理时复用系统代理客户端；只接受严格三段数字版本号。检测失败记录错误和失败时间，不清空上次成功版本或已应用版本。同一时刻由互斥锁保证只有一个检测请求，启动补检在持锁后复核到期。
5. 设置页新增「Codex 版本」区域：展示当前模板版本、内置兜底版本、最新检测版本、上次检测时间和错误；「立即检测」触发检测，「应用最新版本」把手动同步结果写入已应用版本，「自动同步」开启时检测到更高版本自动应用，关闭时只提示。开启自动同步时会立即应用此前已检测到的更高版本。
6. 专用接口为 `GET /api/v1/setting/codex-version`、`POST /api/v1/setting/codex-version/check`、`POST /api/v1/setting/codex-version/apply`、`POST /api/v1/setting/codex-version/auto-sync`；普通 `/setting/set` 拒绝直接改写 `codex_version_state`，该键由内部检测、应用逻辑或备份导入维护。

## 备选方案

- **只在启动时迁移旧出厂默认模板** — 不需要占位符机制，但每次升级版本都要维护旧字面量识别与回写，也无法离线动态解析；否掉。
- **定时任务直接把最新版本写入 `header_templates` JSON** — 实现直接，但会覆盖用户编辑过的模板，关闭自动同步后还要反向恢复，模板存储与网络状态强耦合；改为模板保存占位符、版本作为独立渲染参数。
- **只保留内置常量，不做远程检测** — 最稳定且离线可用，但无法满足设置页 24 小时检测最新版本和可选自动同步的需求；保留为兜底而非唯一来源。
- **直接把上游返回内容写入模板或自动跟随 prerelease** — 上游返回内容不经严格版本校验存在写入异常值风险，预发布版本也未经客户端验证；只接受严格三段稳定版本号并保存纯字符串。

## 后果

- **收益**：升级二进制后已部署环境的 codex 模板自动使用当前有效版本；离线时使用内置兜底版本；检测或同步失败不影响已有模板；用户自定义模板和非出厂形态 User-Agent 不被覆盖。
- **代价与已知上限**：只有出厂形态的 codex User-Agent 能保持动态，用户手动改过形态的固定值不会自动更新；已一键填充到渠道 `custom_header` 的旧字面量不会被自动改写，需要重新应用模板；版本状态为进程内定时任务维护，未运行服务时不会主动检测。
- 重访信号：官方版本源变更或 npm 持续不可用、需要支持预发布版本或更多客户端动态版本时，再扩展版本源与多模板占位符。

## 验证

- `go test ./internal/model/... ./internal/op/... ./internal/helper/...`
- `cd web-next && pnpm typecheck && pnpm test -- src/pages/Settings.test.tsx`
- `pnpm verify-notes`
