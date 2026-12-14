# Agent Note: 忽略已删除模型的迟到评估结果

Status: implemented

## 问题

模型删除时，应用会同时删除它的评估排名。正在执行的评估仍会保留历史并继续写回排名。若同渠道后来重建同名模型，迟到结果可能按 `(channel_id, model_name)` 命中并覆盖新模型排名，也可能重新插入已删除模型的排名。

## 决定

`ModelEvalRankUpsert` 对带有 `source_eval_id` 的评估结果，在写排名前从数据库复核 `channel_model_id` 仍对应相同的渠道和模型名。来源模型已删除或身份不符时返回模型不可用错误。后台调度器记录告警并保留评估历史，从历史加入排序的接口向管理员报告失败。

自动评估写回已有排序条目时还要求来源评估 ID 不早于当前条目。排序事务等待或旧 worker 迟到时只保留更新的自动结果，从历史显式加入仍可按管理员选择切回旧结果。

对评估历史写排名时先获取 `channelCacheWriteMu`，再获取 `modelEvalRankMu`，随后校验模型并写入排名。渠道模型删除与创建也持渠道写锁，因此同进程的删除、重建不会插入到复核和排名写入之间。此锁序与渠道更新和分组替换的锁序兼容。

手动批量加入排序也从读取候选模型开始持有渠道写锁，防止在校验与插入之间删除已选模型。

## 备选方案

- 只在从评估历史加入排序的入口复核模型，无法覆盖评估调度器直接调用 `ModelEvalRankUpsert` 的路径。
- 仅依赖排序表的渠道与模型名去重键无法区分同名模型重建前后的评估结果。

## 后果

### 收益

已删除模型的迟到结果不会覆盖当前同名模型的排名，也不会阻止历史留存。

### 代价与已知上限

写回评估排名期间会等待当前进程的渠道写操作。互斥锁不跨进程生效，多实例同时直接修改共享数据库仍需以部署约束或数据库级互斥另行处理。

## 验证

`TestModelEvalRankUpsertIgnoresDeletedModelEvaluation` 覆盖删除模型、重建同名模型、写入新结果后再提交旧结果的行为。

```sh
go test ./internal/op -run 'TestModelEvalRankUpsertIgnoresDeletedModelEvaluation|TestModelEvalRankUpsert' -count=1
```
