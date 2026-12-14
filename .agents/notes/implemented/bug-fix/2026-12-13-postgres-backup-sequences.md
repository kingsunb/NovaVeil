# Agent Note: PostgreSQL 增量导入只向前校准自增序列

Status: implemented

## 问题

备份用显式 ID 维持父子关系。PostgreSQL 插入这些行时不会自动推进对应序列。导入可以成功，但后续普通写入可能分到已占用的主键。另一种情况是最高编号的行已删除，表中最大 ID 比序列位置小，直接重置会重复分配历史编号。

## 决定

`DBImportIncremental` 只处理本次备份中非空的自增表。表名来自固定清单，按固定顺序加表锁，阻止导入期间普通写入与编号检查交错。预检只读，SQLite 和 MySQL 使用各自的自增机制。

渠道模型和分组成员只接受导出器生成的顶层 `channel_models` 和 `group_items` 列表。父对象内嵌子行时，数据库组件会顺带写入关联表，导致顶层列表无法反映实际要校验引用和推进序列的行。预检直接拒绝这种输入。

预检按文件顺序筛选出实际新增的记录。渠道名称、同一渠道下的模型名、分组名称、客户端 IP 和用量桶的时间与模型组合，都要和本地数据及文件内已接受的记录比对。跳过的记录不占用其他唯一键。实际写入前重新生成这份列表。

同一张表可能同时有显式编号和自动编号的记录。先写显式编号，再通过 `pg_get_serial_sequence` 读取数据库绑定的序列名。`last_value` 表示序列记录的值，`is_called` 为假时下一次取号直接返回这个值。只有下一编号不大于表内最大 ID 时，才在同一事务里用 `ALTER SEQUENCE … RESTART WITH` 从最大 ID 加一开始分配。序列就绪后才写入需要自动编号的记录。读取序列、校准或后续分组快照加载失败均中止事务。

## 备选方案

- `setval` 调用简单，对权限要求较低。但该调用的效果无法随导入回滚，后面一张表失败时会留下部分序列改动。
- 直接对每张表按最大 ID 重置可以省去读取序列状态。删除过高编号记录或导入低编号备份时，这会使序列回退。

## 后果

导入后正常写入可以继续使用数据库自动生成的 ID，重复导入保留领先的序列位置。导入期间涉及的表会阻塞其他写入，数据库账号需要读取序列和执行序列变更的权限。此判断按项目自动建表使用的正向、步长为一的序列设计。

## 验证

`TestImportMixedGroupIDsPreservesManualSelection` 检查显式编号与自动编号混用时的成员归属。`TestImportPreviewCountsOnlyAcceptedRows` 对照预检统计和实际新增行数，并检查重复导入时保留原有计数。

`TestImportRejectsEmbeddedChildRows` 检查预检能定位两类内嵌子行。`TestImportPostgresAdvancesSequencesWithoutRewind` 在 PostgreSQL 测试库向六张表导入显式高 ID，分别检查取号结果，再次导入同一份备份并确认取号继续前进。`TestImportPostgresSequenceBoundaries` 在临时表上检查空表、首次取号、序列耗尽和主键上限。默认 SQLite 环境跳过序列测试。
