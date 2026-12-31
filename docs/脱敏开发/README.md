# NovaVeil 请求脱敏与还原功能

> 状态：核心链路、日志命中明细与规则扩展均已实现（对应需求 REQ-015 / REQ-023）。核心代码位于 `internal/relay/mask/`，接入点在 `internal/relay/handler.go` 与 `internal/relay/mask_integration.go`；配置管理、预览页与日志命中明细均已接通。出厂默认全关，详见 [默认关闭保证](#默认关闭保证硬约束)。
> 当前运行事实以 [modules/mask.md](../modules/mask.md) 为准；本目录是设计与实现细节的深入阅读。参考项目：[Data Maskit（数据面具）](https://github.com/xiaYuTian11/maskit)（Python + mitmproxy 实现）。

## 文档索引

| 文档 | 内容 |
|---|---|
| `01-架构与插入点.md` | NovaVeil 请求/响应链路与脱敏/还原精确插入点 |
| `02-规则引擎设计.md` | Go 版脱敏规则引擎、占位符规范、内置 12 类 + 扩展 15 条规则、多轮会话一致性 |
| `03-流式还原设计.md` | SSE 跨 chunk 增量还原的缓冲拼接方案 |
| `04-配置与前端.md` | 规则开关、自定义敏感词、管理 API 契约与前端管理页 |
| `07-日志详情命中明细.md` | 日志详情命中明细：下发规则标签/命中原文片段/占位符，带条数/字节上限与截断标记 |

> maskit 源码借鉴与思路参考（原 `05-借鉴思路总结.md` / `06-关键源码参考.md`）已从 docs/ 移除，历史参考见 git 历史。

---

## 一、背景与目标

使用 Cursor、Claude Code、Codex 等 AI 编程助手时，代码中的高危敏感信息（API Key、数据库连接串、私钥、手机号/身份证等）会随请求发往外部模型服务商。NovaVeil 本身就是 LLM API 网关，客户端的 `base_url` 已指向它，天然处于请求必经之路：无需 mitmproxy 中间人代理、无需安装自签名 CA、无需多端口反代，且已有会话（`X-Session-Id`）与日志基建可复用。目标是**请求出网前在本地自动打码成结构化占位符，模型回答时流式无感还原成原文**。选型因果见 [网关层脱敏决定](../../.agents/notes/implemented/feature/2026-09-10-gateway-native-request-masking.md)。

## 二、核心原理

```
你的输入: 排查数据库 mysql://root:Pass123@192.168.1.50:3306  联系人李四
  ↓ NovaVeil 本地脱敏（requestMask 插入点，handler.go）
上游收到: 排查数据库 mysql://root:{{REDACTED_CONNECTION_PASSWORD_zkpmqx}}@192.168.1.50:3306  联系人 {{REDACTED_CUSTOM_SENSITIVE_TEXT_fnqtsw}}
  ↓ 模型推理
上游回答: 建议 {{REDACTED_CUSTOM_SENSITIVE_TEXT_fnqtsw}} 核对 mysql://root:{{REDACTED_CONNECTION_PASSWORD_zkpmqx}}@192.168.1.50:3306 的连通性
  ↓ NovaVeil 本地还原（restoreNonStream / restoreStreamEvent）
你看到:  建议 李四 核对 mysql://root:Pass123@192.168.1.50:3306 的连通性
```

请求侧占位符与响应侧占位符后缀不同是正常的：会话映射表以 `apiKeyID + ":" + sessionKey` 隔离，同一会话内同一原文复用同一占位符。

---

## 三、关键工程约束（须单测守死）

1. **100% 本地运算零遥测**：脱敏与还原全部在本地进程内，严禁任何用户追踪/云端日志。
2. **Fail-Closed 严格熔断**：配置读取或引擎异常时拒绝请求并截断流，**绝不放行未脱敏明文出网**。
3. **占位符规范 `{{REDACTED_<类型>_<6位辅音>}}`**：明确标记本地脱敏及被替换内容；后缀使用 6 位纯辅音随机串，多轮会话复用同一占位符。
4. **流式中途无事件返回空**：严禁返回空字节导致 chunked 语法提前断连。
5. **命中原文有界下发**：命中明细以 `label + original + placeholder` 随日志详情与错误日志下发，受 128 条 / label 32 字符 / original 256 字符 / placeholder 64 字符 / 总 32KB 上限约束，超限置 `mask_matches_truncated` 截断标记；不 redact 原文（见 [07](07-日志详情命中明细.md)）。
6. **安全拷贝**：脱敏生成新切片，不原地改写 `raw.Body`。

---

## 四、代码位置

```
internal/relay/mask/              # 脱敏核心包
  ├── rules.go                    # 内置 12 类正则规则 + 校验函数
  ├── rules_crypto.go             # 扩展：加密钱包私钥/助记词 11 条
  ├── rules_personal.go           # 扩展：SSN/IBAN/公网 IP/护照号 4 条
  ├── placeholder.go              # 占位符生成（6 位辅音串）+ 映射表
  ├── engine.go                   # 脱敏引擎：扫描请求体 → 替换占位符
  ├── restore.go                  # 还原引擎：占位符 → 原文（非流式）
  ├── stream_restore.go           # 流式增量还原：跨 chunk 缓冲拼接
  ├── session.go                  # 会话级映射表 + 滑动窗口复用
  └── *_test.go                   # 单测
internal/relay/mask_integration.go # 与转发循环的耦合点
internal/model/mask_setting.go     # 脱敏配置模型
internal/op/mask.go                # 脱敏配置读写
internal/server/handlers/mask.go   # 脱敏配置管理 API
web-next/src/pages/Mask.tsx        # 前端脱敏管理页
```

---

## 五、默认关闭保证（硬约束）

本功能出厂状态恒为**全关**，且此为不可退化的硬约束，非可配置倾向：

1. **全局开关**：`MaskConfig.Enabled` 默认 `false`。`MaskConfigGet` 读取 `SettingKeyMaskConfig`；setting 行不存在即视为关，无需初始化写入任何默认行；JSON 损坏按失败处理，拒绝中转而不是静默关闭脱敏。
2. **分组开关**：`GroupRelayConfig.MaskEnabled` 为 `bool` 零值 `false`，旧分组持久化 JSON 反序列化自动得到关，无需数据迁移。
3. **单规则开关**：`BuiltinRuleMeta` 中全部规则 `default_enabled` 恒为 `false`，不提供任何默认开启项（区别于 maskit 默认开 7 类）。
4. **短路语义**：全局或分组关闭时不进入引擎；单条内置规则关闭只跳过该规则，两级总开关开启时自定义词仍可生效。关闭路径仍先读取/解析配置。启用但零命中时原样返回请求体原始字节与 nil 映射，不接还原器；「是否脱敏」以命中明细为准，而非字节是否变化。
5. **热生效**：开关走 `settingCache`，管理台改写即刷新，无需重启。

详细设计见本目录 `01` ~ `04`、`07` 文档。
