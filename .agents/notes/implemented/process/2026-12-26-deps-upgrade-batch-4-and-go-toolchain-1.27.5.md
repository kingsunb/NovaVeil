# Agent Note: 升级 Go 1.27.5 并跟进直接依赖最新版

Status: implemented

## 问题

2026-12-26 的 `docker-publish` 在镜像校验阶段失败：Go 1.27.4 构建出的二进制触发 5 条 HIGH 标准库漏洞（CVE-2026-97044、CVE-2026-97048、CVE-2026-97049、CVE-2026-97050、CVE-2026-97053）；`security-scan` 的 govulncheck 同时报 6 条标准库漏洞（GO-2026-7037、GO-2026-7038、GO-2026-7039、GO-2026-7049、GO-2026-7051、GO-2026-7052），修复版本全部是 Go 1.27.5。同期 Go 直接依赖 `gin-contrib/cors`、`axonhub/llm`、`tidwall/gjson` 已有更新版本，其中最新 `axonhub/llm` 的 `go.mod` 已要求 Go 1.27.5。

## 决定

- Go 最低版本与 CI 工具链统一为 1.27.5：`go.mod`、全部工作流、`scripts/build.sh` 的提示文案以及部署/构建文档同步。CI 的 setup-go 固定完整 patch 版本，避免 runner 自带旧标准库。
- 只升级 3 个直接依赖到当前最新：`github.com/gin-contrib/cors` v1.7.11 → v1.7.12，`github.com/looplj/axonhub/llm` 伪版本升级到 `v0.0.0-20261225072748-19146b488d5b`，`github.com/tidwall/gjson` v1.21.3 → v1.22.1。
- 只接受新版本 `go.mod` 强制抬高的最小间接依赖集，不做 59 个过期间接模块的全量升级。`go.mod` 与 `go.sum` 同步到 v1.48.0 OpenTelemetry 系列、`google.golang.org/api` v0.317.0、`tidwall/match` v1.2.2、`tidwall/pretty` v1.3.2 等 MVS（最小版本选择）结果，并预先登记新拆分出的 `go.opentelemetry.io/otel/log/global` 校验值。
- 前端直接依赖与锁文件若同批升级，继续遵守既有暂缓边界：TypeScript 停留在 6.0.3、`@types/node` 停留在 22.20.x，不引入 TS 7 或 Node 26 类型。

## 备选方案

- **只升级 `go.mod` 的 `go` 指令到 1.27.5，不动依赖**：能消除标准库漏洞，但会放过已经可用的直接依赖补丁与新协议适配，无法满足本轮同步到最新的要求。
- **全量升级 59 个过期 Go 间接模块**：版本号表面更整齐，但会把上游节奏不一的传递依赖混入本次安全修复；仓库依赖批次 1/2/3 已明确拒绝这种做法。
- **关闭 Trivy/govulncheck 门禁或放宽严重级**：会让漏洞继续随镜像发布，直接破坏供应链门禁，不采用。

## 后果

- **收益**：镜像与 govulncheck 的标准库漏洞来源由 Go 1.27.5 修复；Go 直接依赖与最新协议模块对齐；间接依赖变化仍可追溯到新版本 `go.mod` 的最小要求。
- **代价与边界**：其余过期 Go 间接模块仍等待各自上游兼容节奏；`go.sum` 保留的旧版本校验行不影响构建，后续由 `go mod tidy` 清理。Go patch 升级必须同步工作流、脚本与文档，避免本地与 CI 工具链漂移。

## 验证

由用户在可编译环境或推送后的 GitHub Actions 执行：

```sh
go test -count=1 -timeout=10m ./...
go vet ./...
git push origin main
```
