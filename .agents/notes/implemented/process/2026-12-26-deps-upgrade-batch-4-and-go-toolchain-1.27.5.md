# Agent Note: 升级 Go 1.27.5 并跟进直接依赖最新版

Status: implemented

## 问题

2026-12-26 的 `docker-publish` 在镜像校验阶段失败：Go 1.27.4 构建出的二进制触发 5 条 HIGH 标准库漏洞（CVE-2026-97044、CVE-2026-97048、CVE-2026-97049、CVE-2026-97050、CVE-2026-97053）；`security-scan` 的 govulncheck 同时报 6 条标准库漏洞（GO-2026-7037、GO-2026-7038、GO-2026-7039、GO-2026-7049、GO-2026-7051、GO-2026-7052），修复版本全部是 Go 1.27.5。同期 Go 直接依赖 `gin-contrib/cors`、`axonhub/llm`、`tidwall/gjson` 已有更新版本，其中最新 `axonhub/llm` 的 `go.mod` 已要求 Go 1.27.5。Go 修复推送后，`security-scan` 只剩前端依赖审计失败：`pnpm audit --audit-level=high` 报 `vitest → jsdom → parse5` 路径上的高危公告 GHSA-wp8c-jm64-5g84（修复版 `>=8.1.1`）。

## 决定

- Go 最低版本与 CI 工具链统一为 1.27.5：`go.mod`、全部工作流、`scripts/build.sh` 的提示文案以及部署/构建文档同步。CI 的 setup-go 固定完整 patch 版本，避免 runner 自带旧标准库。
- 只升级 3 个直接依赖到当前最新：`github.com/gin-contrib/cors` v1.7.11 → v1.7.12，`github.com/looplj/axonhub/llm` 伪版本升级到 `v0.0.0-20261225072748-19146b488d5b`，`github.com/tidwall/gjson` v1.21.3 → v1.22.1。
- 只接受新版本 `go.mod` 强制抬高的最小间接依赖集，不做 59 个过期间接模块的全量升级。`go.mod` 与 `go.sum` 同步到 v1.48.0 OpenTelemetry 系列、`google.golang.org/api` v0.317.0、`tidwall/match` v1.2.2、`tidwall/pretty` v1.3.2 等 MVS（最小版本选择）结果，并预先登记新拆分出的 `go.opentelemetry.io/otel/log/global` 校验值。
- 前端只更新 `web-next/package.json` 中已有新版的直接依赖，并同步 `web-next/pnpm-lock.yaml` 的 importer、包校验值与快照引用：`@radix-ui/react-dialog` 1.3.4 → 1.3.6、`@radix-ui/react-slot` 1.5.3 → 1.5.4、`@radix-ui/react-switch` 1.4.4 → 1.4.6、`@tanstack/react-query` 5.108.7 → 5.108.9、`@tanstack/react-virtual` 3.15.0 → 3.15.4、`lucide-react` 1.92.0 → 1.96.0、`react-router-dom` 7.18.7 → 7.18.8；开发依赖 `@playwright/test` 1.66.0 → 1.66.1、`@vitejs/plugin-react` 6.3.1 → 6.4.0、`globals` 17.15.0 → 17.15.1、`knip` 6.56.0 → 6.58.0、`typescript-eslint` 8.76.0 → 8.77.0、`vite` 8.4.4 → 8.4.6。
- 前端传递依赖只跟随新版本要求的最小集合：Playwright 同步 `playwright`/`playwright-core` 1.66.1；TanStack 同步 `query-core` 5.108.9、`virtual-core` 3.22.2；路由同步 `react-router` 7.18.8；Radix 同步各直接包所依赖的 `@radix-ui/utils` 及内部组件到新版。`vite` 8.4.6 要求 `rolldown` 1.6.0、16 个平台绑定 1.6.0 与精确的 `@oxc-project/types` 0.164.0，同时保留 `oxc-parser` 0.162.0 所需的 `@oxc-project/types` 0.162.0。`knip` 6.58.0 同步 `formatly` 0.14.1、`parse-standard-args` 0.6.0、`globster` 1.0.2、`get-tsconfig` 4.14.8、`strip-json-comments` 5.0.3；`typescript-eslint` 及其 10 个作用域包统一到 8.77.0。包元数据、校验值与快照引用逐项更新，不用锁文件重生成器覆盖无关依赖。
- 用 `parse5` 8.1.1 替换 8.0.1，并按新版本要求将仅供其使用的 `entities` 8.1.0 → 9.0.0；不升级 `jsdom` 主版本，也不改动审计门禁。此次修复针对阻断 job 的高危公告，不代表审计报告中的低危和中危条目已全部消失。
- 继续遵守既有暂缓边界：TypeScript 保持 `~6.0.3`、`@types/node` 保持 `^22.20.8`，不引入 TS 7 或 Node 26 类型。注意 `strip-json-comments` 的 5.0.3 是 `knip` 6.58.0 的精确依赖，不追随 registry 上未被该版本接受的 5.1.0。

## 备选方案

- **只升级 `go.mod` 的 `go` 指令到 1.27.5，不动依赖**：能消除标准库漏洞，但会放过已经可用的直接依赖补丁与新协议适配，无法满足本轮同步到最新的要求。
- **全量升级 59 个过期 Go 间接模块**：版本号表面更整齐，但会把上游节奏不一的传递依赖混入本次安全修复；仓库依赖批次 1/2/3 已明确拒绝这种做法。
- **关闭 Trivy/govulncheck 门禁或放宽严重级**：会让漏洞继续随镜像发布，直接破坏供应链门禁，不采用。

## 后果

- **收益**：镜像与 govulncheck 的标准库漏洞来源由 Go 1.27.5 修复；Go 与前端直接依赖对齐当日最新稳定版；阻断前端审计的高危 `parse5` 路径由修复版替换；传递依赖变化均可追溯到直接依赖的新约束。
- **代价与边界**：其余过期 Go 间接模块仍等待各自上游兼容节奏；`go.sum` 保留的旧版本校验行不影响构建，后续由 `go mod tidy` 清理。Go patch 升级必须同步工作流、脚本与文档，避免本地与 CI 工具链漂移。前端锁文件为手工同步，必须由 CI 的冻结锁安装、审计、类型检查、测试和构建验证；后续升级仍应优先通过受控的锁文件工具生成，避免长期手工维护多版本与平台绑定校验值。

## 验证

AI 不在本地执行编译、测试或包管理命令；由推送后的 GitHub Actions 验证，用户也可在本地执行：

```sh
go test -count=1 -timeout=10m ./...
go vet ./...
cd web-next
pnpm install --frozen-lockfile
pnpm audit --audit-level=high
pnpm typecheck
pnpm lint
pnpm test
pnpm build
```
