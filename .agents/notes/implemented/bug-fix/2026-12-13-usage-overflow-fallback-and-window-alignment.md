# Agent Note: 用量队列回退与统计窗口对齐

Status: implemented

## 问题

用量队列满时，原写入路径丢弃记录后仍报告入队成功，导致 Token、费用、请求和错误汇总漏记。数据库遇到同一小时、同一模型的记录时，累加表达式没有指定原表，PostgreSQL 无法区分原表列和待插入的同名列。

24h 趋势包含当前小时及之前 23 个小时，其他汇总从当前小时前 24 小时取数，多算一个小时，还可能计入未来的分桶。

## 决定

队列满时 `usageBucketWriter.enqueue` 返回失败。`RecordUsageBucket` 和 `RecordErrorBucket` 释放队列锁后同步写库。`UsageBucketFallbackCount` 统计因队列已满而回退的次数，首次和每千次回退记录告警。正常入队的记录仍由后台协程合并写入。

同步写入和批量写入共用 `upsertUsageBucket`。累加表达式通过 GORM（数据库访问库）的 `clause.CurrentTable` 指定原表，由数据库驱动处理表名和列名的引用。

用量趋势、Token 汇总、错误数、模型排名、详细指标和 `UsageWindowSince` 共用 `usageWindow.bounds`。有限窗口从下一个整点倒推指定时长，包含起点，排除下一个整点及以后的记录。

热力图由数据库按原始小时汇总，应用把时间换算成 UTC（协调世界时）后按天累加。这样不依赖数据库驱动把日期转换成哪一种字符串。查询窗口包含首日零点，排除次日零点。最多两年数据按小时返回，代价是每天最多读取 24 行。仪表盘的客户端数或错误数查询失败时，`stats_available` 也置为假，避免空流量与查询失败显示相同结果。

趋势点数由总时长与步长相除后向上取整。永久趋势的 3650 天按每点 30 天计算，需要 122 个点。原先固定的 121 个点只覆盖 3630 天，最近 20 天没有对应的点。永久汇总仍统计全部保留数据。

本篇取代 [后端一致性加固](2026-11-10-backend-consistency-hardening.md) 中队列满时丢弃记录的决定。原决定以降低请求路径阻塞为依据，完整收益与代价仍见原篇。

## 备选方案

- 满队列继续丢弃并告警能避免请求等待数据库，但汇总的用量和费用仍会失真。
- 等待队列出现空位有利于合并写入，但请求会依赖后台协程继续消费。已有的同步写入路径可直接使用。
- 24h 汇总继续从当前小时前 24 小时取数会覆盖 25 个小时，无法与趋势图的 24 个点核对。

## 测试

- `TestUsageBucketWriterQueueOverflowFallsBackToDatabase` 覆盖普通用量和错误桶在满队列时同步落库，并验证回退计数。
- `TestRecordUsageBucketAccumulates` 覆盖同一小时和模型的重复写入。
- `TestUsageRangeFunctionsShareWindowBounds` 用当前小时、窗口首小时、首小时前一小时和下一小时的数据核对所有分桶汇总。
- `TestUsageWindowSince` 固定 24h 和 7d 的小时边界。
- `TestUsageTrendLongRangesIncludeLatestHour` 核对 1 年、3 年和永久档的尾段。

## 后果

### 收益

队列满时仍尝试写入用量和错误记录。有限时间范围内的各项统计使用相同的小时边界。

### 代价与已知上限

数据库繁忙时同步回退可能延长请求耗时。同步写入失败会告警，记录仍可能丢失。回退计数无法反映实际写入成功数。

## 验证

```sh
go test ./internal/op -run 'TestUsage|TestRecordUsageBucket' -count=1
```
