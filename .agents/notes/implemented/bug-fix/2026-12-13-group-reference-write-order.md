# Agent Note: 分组引用校验与缓存发布共用写锁

Status: implemented

## 问题

两个请求同时建立 A 到 B 和 B 到 A 的引用时，各自读取的旧分组都没有反向边。两边单独校验均可通过，提交后却形成循环。导入只包含分组成员时，也可能向现存分组追加同样的边。数据库已提交、缓存仍保留旧成员的间隙足以让下一次校验作出错误判断。

## 决定

`groupTopologyWriteMu` 在单进程中串行化读取旧分组、校验、落库和发布缓存。新增、更新、删除、评估结果替换、手动生效项更新和全量缓存刷新都在同一把锁下更新分组快照。渠道删除和模型更新可能级联删除成员，涉及两把锁时，先锁渠道，再锁分组。转发读缓存无需获得该写锁。

分组成员只允许一个目标，渠道模型编号为正或指定引用名称。普通编辑与导入对合并后的分组图沿当前路径判环，并记住每个已检查分组到最远下游的跳数。共享下游仍允许重复到达，路径总长从祖先算起，链尾增添引用同样受 8 跳上限约束。

删除渠道或替换渠道模型会清理关联分组成员。写入事务在提交前读取清理后的分组与成员，读取失败时整个变更回滚。否则删除已经提交，下一次编辑却仍可能读到旧成员。

导入预检与实际写入共用同一套筛选规则。实际导入在锁内按库重新校验。文件内渠道、渠道模型、分组和成员各自的非零 ID 必须唯一，否则同一编号可能指向不同的父行或生效成员。预检先跳过与本地成员主键冲突的行，再按 `group_id` 合并新旧成员，对有新增成员的分组检查重复模型和重复引用。判环只包含合并后生效的引用。

导入新分组时，手动模式的生效成员和各模式的紧急兜底成员一旦指定，都必须能实际插入且属于本组。先写显式编号的记录，完成[自增序列校准](./2026-12-13-postgres-backup-sequences.md)后再自动取号，避免先出现的无编号成员占用指定编号。预检已选中的父行在落库时发生意外冲突会使事务回滚，防止子行挂错对象。

导入事务内预读受影响的渠道、模型、分组与 API Key 快照。任一读取失败都回滚。提交后先更新设置、渠道和模型，再发布依赖模型的分组，最后更新 API Key。分组在发布时就能从模型缓存补齐关联对象。各缓存依次更新，读者仍可能先看到新渠道和旧分组。

## 备选方案

- 单分组锁可以让独立编辑同时执行，但相互引用的写入分别持有不同分组的锁，仍能各自通过校验。
- 仅在数据库写入时串行化能缩短持锁时间，但两个请求可以在锁外基于相同旧图完成检查。只依靠导入接口返回前的全量缓存刷新也会留下提交后的空档。

## 后果

同一实例中，后取得锁的编辑可以看到已经提交的引用。批量导入和全量刷新会延长其他配置写入的等待时间。此约束只覆盖单实例，多个进程共享数据库时需要独立的数据库协调机制。

## 验证

`TestGroupReferenceConcurrentOppositeUpdates` 同时发起两个方向的引用，检查数据库和缓存仅留同一条边。`TestGroupReferenceImportAndUpdateShareGraph` 验证只导入成员后，普通更新、导入预检和实际导入都拒绝反向边。

`TestGroupReferenceDiamondIsAllowed` 覆盖共享下游分组。`TestChannelRemovalRollsBackOnGroupReadFailure` 检查分组读取失败后模型、成员和生效项仍在。`TestImportPublishesChannelAndGroupCachesTogether` 检查导入返回时的模型关联。

`TestImportDuplicateGroupItemIDs`、`TestImportRejectsAmbiguousParentIDs` 和 `TestImportRejectsDuplicateMembersAfterMerge` 覆盖编号歧义和合并去重。`TestImportRejectsManualGroupActiveItemFromOtherGroup` 和 `TestImportMixedGroupIDsPreservesManualSelection` 检查手动生效项的归属。`TestImportEmergencyItemOwnership` 检查预检与实际导入对紧急兜底成员的归属要求一致。
