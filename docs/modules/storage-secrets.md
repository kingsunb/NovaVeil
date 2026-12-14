# 数据与凭据（internal/db · op · model · seal）

存储层是 GORM 单库三方言，外加 `seal` 静态加密与进程内缓存。所有凭据类字段落库前统一走 `nv1:` 密文。

## 怎么做的

### 表与方言

- AutoMigrate 建 18 张表：User、Channel、ChannelModel、ModelEval / ModelEvalStats / ModelEvalRank / ModelEvalQueueTask（评估 4 张）、Group、GroupItem、APIKey、Setting、LoginAttempt、ErrorLog、ClientStat、UsageBucket、OpencodeProxyAccount、TokenDensity、MigrationRecord。
- SQLite（glebarez 纯 Go）按 WAL 单写者收缩连接池并设 busy_timeout；MySQL / PostgreSQL 连接池 100；Postgres 在迁移完成后执行 `DEALLOCATE ALL` 与 `DISCARD ALL` 清理陈旧预编译计划与会话状态。

### 迁移

- `db/migrate/` 编号迁移（003 起）+ `migration_records` 幂等判重；`BeforeAutoMigrate` 与 `AfterAutoMigrate` 两阶段——需要先清重才能建唯一索引的迁移放 Before；失败记 FAILED 后中止启动，下次启动重跑收敛，成功记录写入带重试防抖。

### seal 静态加密

- AES-256-GCM，nonce 每次加密用 crypto/rand 生成 12 字节；密钥文件 0600、所在目录 0700。
- 密钥文件损坏（内容非法）启动即拒绝，不裸写明文；无 `nv1:` 前缀的存量明文兼容读、写路径恒为密文。
- 启动链保证 `seal.Configure` 先于内置渠道补建、缓存与任何业务读写。
- 覆盖范围：渠道 Key、多 Key、渠道代理、自定义头值、头模板、JWT 密钥、全局代理、API Key。

### 备份导入导出

- 数据库导出中**渠道 Key 与 API Key 是明文**（管理员自助迁移的有意决策），代理 / 自定义头值 / 头模板打成 `****`，`auth_jwt_secret` / `proxy_url` / `proxy_pool` 整行剔除；导入侧同规则过滤。
- 管理台先调用 dry-run（只读预检），展示新增、跳过、更新的数量和校验问题。仅当前预检返回 `can_import=true` 时提供二次确认。重新预检时旧结果失效，实际提交再次校验。导出、预检和导入都限制单文件 128 MiB，六类配置合计最多 10 万条，用量分桶与客户端统计合计最多 100 万条。导出前按空库校验配置，超限时提示使用数据库原生备份。管理台原样保存并提交 JSON，保留大整数编号。多数表跳过主键或唯一键冲突，设置按名称更新，文件中缺失的本地行保留。
- 预检按文件顺序比对本地记录和本次已接受的记录。渠道名称、同一渠道下的模型名、分组名称、客户端 IP 或用量桶的时间与模型组合重复时，后续冲突行计入跳过。跳过的行不占用其他唯一键。
- API Key 与本地明文相同或主键相同时跳过，备份内部出现重复明文时拒绝整份导入。渠道 Key 或 API Key 为精确 `****`、凭据解密失败时也拒绝导入。代理和自定义头上的掩码不恢复，只有打码头值的模板设置计入跳过。
- 渠道和分组按 ID 与名称确认身份，渠道模型按 ID、所属渠道 ID 和模型名确认身份。新增子行引用的父记录不存在或身份不匹配时，预检将问题记入 `invalid_refs` 并拒绝整份导入。本地主键已存在的成员直接跳过。复用本地模型时仅要求本地父渠道存在，备份中同 ID 异名的渠道不影响该模型。
- 渠道模型和分组成员分别从备份顶层的 `channel_models` 和 `group_items` 导入。渠道内嵌的 `models` 或分组内嵌的 `items` 非空时，预检拒绝整份备份，并提示应使用的顶层字段。
- 渠道、渠道模型、分组和分组成员各自的非零 ID 在备份内必须唯一。新增成员与本地成员合并后，同组内的渠道模型和分组引用各自不得重复。成员只能指向一个渠道模型或一个分组，合并后的引用不能成环或超过 8 跳。设置名重复会拒绝整份备份。仅实际新增的渠道会清理对应编号的运行状态。新增手动分组指定的生效成员必须实际写入且属于本组。
- 自增表先写显式 ID，再写 ID 为零或省略 ID 的记录。子记录按 ID 引用父记录时必须提供确定的非零编号。按名称引用分组时可以指向自动编号的新分组。写入时若预检选中的渠道、模型、分组或成员发生意外冲突，导入事务回滚。
- 实际导入与相关编辑共用进程内写锁。在事务中重新校验并准备缓存，提交后依次发布受影响的设置、渠道、模型、分组和 API Key。新分组可立即解析其模型引用。
- PostgreSQL 导出使用可重复读事务，所有表来自同一个快照。
- PostgreSQL 导入按固定顺序锁定本次涉及的自增表，包括渠道、渠道模型、分组、分组成员、API Key 和用量汇总。若下一编号会落在现有主键范围内，导入事务用 `ALTER SEQUENCE … RESTART WITH` 把它调到表中最大 ID 加一。数据库账号需要读取及修改对应序列的权限。校准失败会回滚导入。预检、SQLite 和 MySQL 均跳过这一步。
- 敏感导出一律 POST + NoStore + IP 告警。

### 进程内缓存

- `op.InitCache` 依次加载设置、渠道、分组、密钥和客户端统计。各缓存独立发布，跨表读取可能看到处在不同更新阶段的快照。进程内写锁不负责多个实例之间的缓存同步。

## 设计想法

- **落库密文、导出明文（已拍板：预期行为，不修）**：库被拖走时不泄漏凭据（静态加密），但备份必须能离机还原——把"明文备份"定位为管理员自担的凭据文件处理义务，文档反复强调备份文件视同生产凭据。2026-09 审计再次列为 high 后明确维持该取舍：导出文件必须 0600 加密保存是部署义务，产品不为导出口径加密或强制口令。见决策记录 [2026-09-21-credential-at-rest-encryption-and-export-redaction](../../.agents/notes/implemented/bug-fix/2026-09-21-credential-at-rest-encryption-and-export-redaction.md)。
- **导入拒绝精确 `****`**：掩码哨兵一旦被当成真值写回，对应的渠道密钥就永久损毁——哨兵拒绝是数据完整性防线，不是脱敏功能。
- **编号迁移而非全包 AutoMigrate**：历史 schema 变更包含 AutoMigrate 表达不了的数据修正（清重、列改型），编号 + 幂等判重让升级路径可审计可重跑。

## 已知边界

- 密钥文件缺失时生成新密钥并伴随启动 WARN 日志（首次部署属正常；已有 `nv1:` 密文数据时旧密文不可解，需从备份恢复密钥文件）——备份密钥文件是运维义务；轮换 / re-seal 工具仍缺，列为 ROADMAP 未来项。
- 多实例共库同时启动的迁移互斥明确不做：单管理员、单实例是支持的部署形态，多实例不受支持（ROADMAP「明确不做」）。
- `seal` 包目前没有单测文件（`db/migrate` 已有编号迁移单测），列为 ROADMAP 未来项。
- Postgres 的 `DEALLOCATE ALL` 只作用于池中单条连接，其余连接的陈旧计划不保证被清理。

## 深入阅读

- 操作手册：[BACKUP_RESTORE.md](../BACKUP_RESTORE.md)
- 加密决策：[2026-09-21-credential-at-rest-encryption-and-export-redaction](../../.agents/notes/implemented/bug-fix/2026-09-21-credential-at-rest-encryption-and-export-redaction.md)
