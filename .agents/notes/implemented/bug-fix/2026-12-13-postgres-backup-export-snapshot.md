# Agent Note: PostgreSQL 备份导出使用重复读快照

Status: implemented

## 问题

完整备份在一个事务里逐表读取，但 PostgreSQL 默认的 `READ COMMITTED` 会为每条查询创建新快照。导出渠道后并发删除渠道和模型，可能让备份保留渠道、却漏掉它的模型。

## 决定

`DBExportAll` 在 PostgreSQL 上使用 `REPEATABLE READ`（可重复读）事务。首条查询建立的快照贯穿所有导出表。SQLite 和 MySQL 保持各自原有事务行为。

## 备选方案

- 保持 PostgreSQL 默认隔离级别无法阻止逐表查询看到不同时点的数据。

## 后果

备份中的跨表引用来自同一数据库快照。PostgreSQL 长时间导出期间会保留旧行版本，增加数据库清理压力。

## 验证

`TestDBExportAllPostgresRepeatableReadSnapshot` 在渠道查询后并发删除渠道及模型，再检查备份仍同时包含这两行。该测试仅在 PostgreSQL 上运行。
