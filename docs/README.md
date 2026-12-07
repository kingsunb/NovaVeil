# NovaVeil 文档索引

## 从这里开始

- **主模块实现**：见下方「主模块实现」一节，按模块读「怎么做的」与「设计想法」。
- **当前项目规划**：[ROADMAP.md](ROADMAP.md)。OpenCode 协议和会话头已落地；能力快照已实施（2026-10-16 首批，2026-10-20 补 max_reasoning_effort）。
- **功能记录**：[FEATURES.md](FEATURES.md)，查看需求与修复背景；其中历史条目不替代当前工作区状态或发布记录。
- **部署运维**：参见下表中的部署、备份与安全指南。
- **专项实施**：前端生产改进以 [FOLLOW_UP.md](frontend-redesign/FOLLOW_UP.md) 为入口；脱敏当前进度以 [脱敏开发总览](脱敏开发/README.md) 为入口。

源码中已有实现、测试源码存在、CI 通过和线上验收是不同状态。以下规划不能作为发布或验收证明。

| 文档 | 说明 |
|------|------|
| [STANDALONE_DEPLOYMENT.md](STANDALONE_DEPLOYMENT.md) | 单机部署指南（二进制直接运行） |
| [SECURE_DEPLOYMENT.md](SECURE_DEPLOYMENT.md) | 安全部署指南（TLS、防火墙、硬化） |
| [BACKUP_RESTORE.md](BACKUP_RESTORE.md) | 备份与恢复操作手册 |
| [CHANNEL_PASSTHROUGH.md](CHANNEL_PASSTHROUGH.md) | 渠道 PassThrough 透传机制设计文档 |
| [OPENCODE_MODEL_CAPABILITY_PLAN.md](OPENCODE_MODEL_CAPABILITY_PLAN.md) | OpenCode 同步能力快照，不带计价（已实施，附落地差异） |
| [DEVELOPMENT_routing.md](DEVELOPMENT_routing.md) | 请求路由与故障转移开发文档 |
| [DEVELOPMENT_errors.md](DEVELOPMENT_errors.md) | 下游错误响应契约：格式、状态码与提示文案 |
| [STABILITY_UX_BASELINE.md](STABILITY_UX_BASELINE.md) | 稳定性与 UX 验收基线 |
| [FEATURES.md](FEATURES.md) | 功能需求清单（REQ/BUG 记录与设计意图） |
| [FREELLMAPI_PROVIDERS.md](FREELLMAPI_PROVIDERS.md) | FreeLLMAPI 免费 LLM 供应商清单（快照收录 48 个供应商，上游已增至 82；含适配器与配额信息） |

## 主模块实现

按主模块组织的实现说明：每个模块讲「怎么做的」与「设计想法」，已知边界与深入阅读一并列出。事实与代码不一致时以代码为准；当初为什么这么定、否决过什么见各链接的 Agent Note。

| 模块文档 | 覆盖范围 |
|------|------|
| [modules/relay.md](modules/relay.md) | 转发引擎：请求生命周期、三态熔断、会话粘合、协议互转、透传、全链路可视化 |
| [modules/server-auth.md](modules/server-auth.md) | HTTP 服务、JWT Cookie / API Key 鉴权、登录限速、SSE |
| [modules/mask.md](modules/mask.md) | 请求脱敏：三层开关、规则引擎、流式还原、会话隔离 |
| [modules/storage-secrets.md](modules/storage-secrets.md) | 数据层：三方言、迁移、seal 静态加密、备份导入导出 |
| [modules/eval.md](modules/eval.md) | 模型评估：队列、租约、崩溃恢复、互斥 |
| [modules/task-limits.md](modules/task-limits.md) | 后台任务、模型同步、并发与 RPM 限流 |
| [modules/web-next.md](modules/web-next.md) | 前端控制台：结构、鉴权前端面、凭据生命周期、测试体系 |
| [modules/build-ci.md](modules/build-ci.md) | 构建链、Docker、CI 工作流、供应链 |

## 脱敏开发（实现说明与后续规划）

请求脱敏核心功能已有实现（REQ-015）；规则增强与日志命中明细按各专项文档区分当前代码、未提交改动及待实施部分，不能将核心功能已实现理解为全部规划完成。

| 文档 | 说明 |
|------|------|
| [脱敏开发/README.md](脱敏开发/README.md) | 脱敏功能总览 |
| [脱敏开发/01-架构与插入点.md](脱敏开发/01-架构与插入点.md) | 架构设计与代码插入点 |
| [脱敏开发/02-规则引擎设计.md](脱敏开发/02-规则引擎设计.md) | 规则引擎与正则匹配设计 |
| [脱敏开发/03-流式还原设计.md](脱敏开发/03-流式还原设计.md) | 流式响应的脱敏与还原设计 |
| [脱敏开发/04-配置与前端.md](脱敏开发/04-配置与前端.md) | 配置 API 与前端管理页 |
| [脱敏开发/07-日志详情命中明细.md](脱敏开发/07-日志详情命中明细.md) | 日志命中明细（已实施：下发 label/占位符 + 有界原文片段） |

maskit 源码借鉴与思路参考（原 05/06）已从 docs/ 移除，历史参考见 git 历史。

## 前端重设计

| 文档 | 说明 |
|------|------|
| [frontend-redesign/ROUTE_TRANSITION_PERFORMANCE_PLAN.md](frontend-redesign/ROUTE_TRANSITION_PERFORMANCE_PLAN.md) | 页面切换与交互性能优化规划（skeleton、滚动复位、预加载、SSE 重渲染） |
| [frontend-redesign/FOLLOW_UP.md](frontend-redesign/FOLLOW_UP.md) | 生产前端美化后续计划、当前实现差异与验收清单 |

早期原型阶段的规划、设计、审计与原型快照已从 docs/ 移除，历史参考见 git 历史。

## 审计报告

历史审计快照（2026-09-13 起的问题清单、全面审计、跟进审计、验证与修复摘要）已从 docs/ 移除：全部条目的闭环状态已并入各主模块文档的「已知边界」与 Agent Notes，历史原文见 git 历史。

| 文档 | 说明 |
|------|------|
| [audit/2026-11-01-static-audit.md](audit/2026-11-01-static-audit.md) | 2026-11-01 全仓静态审计快照：无外部未授权高危；新问题为管理台凭据明文、已登录改密不限速、错误文本不脱敏 |
| [audit/2026-12-07-commit-audit.md](audit/2026-12-07-commit-audit.md) | 2026-11-26 起全部提交与 PR #29/#30 审计：ws 漏洞已修复，媒体扫描、重复发布与跨协议环境提取的修复和回归用例已落盘 |
