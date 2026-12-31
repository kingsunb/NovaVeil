# NovaVeil 前端页面切换与交互性能优化规划

> 目标：改善 `web-next` 页面切换时的空窗、布局跳变、滚动位置异常和高频重渲染问题。
> 范围：仅规划前端体验与运行时性能改造，不改变业务接口和视觉品牌方向。
> 现状依据：2026-12-29 对照 `web-next/src` 复核（原规划形成于 2026-09-15）。
> 验证边界：本次未安装依赖、构建、运行测试或启动服务；P0 四项已落地、待验收，其余据此区分“代码已有”“仍待实施”，均不代表性能或交互验收通过。

---

## 1. 背景与目标

源码可见的页面切换成本与待测风险如下，实际卡顿程度尚未通过浏览器测量：

1. React Router 卸载旧页面。
2. 新页面的动态 chunk 尚未加载完成，进入路由对应的分类 skeleton（已落地、待验收）。
3. 页面挂载后订阅各自的 Query；是否重新请求取决于缓存新鲜度等配置，并非每次挂载必然请求（全局 `staleTime` 为 30 秒）。
4. 部分页面（尤其 Logs）在进入后持续触发高频状态更新，造成整页重渲染。
5. 主内容区已实现 pathname 变化时即时滚动复位；真实浏览器的前进/后退及布局表现仍待验收。

目标是让用户感受到“页面立即响应、结构稳定、数据随后更新”，而不是等待新页面完成后突然重排。

### 1.1 目标指标

以下指标用于改造后的对比验收，具体基线数值在实现阶段通过浏览器性能面板记录：

- 导航点击后立即出现目标页面的稳定结构，不出现整块空白或错误形状的骨架屏。
- 已加载过的页面再次切换时，不因缓存数据缺失出现明显空窗。
- 路由切换后主滚动区域回到顶部，除非明确采用按路由保存滚动位置的策略。
- 高频导航页面的首次切换尽量在用户点击前完成 chunk 预加载。
- Logs 实时流更新不引起筛选器、工具栏和非相关区域的高频重渲染。
- 在 `prefers-reduced-motion` 下，页面仍然可用，且不依赖动画传达状态。
- 不增加新的运行时依赖，不改变后端 API 契约。

---

## 2. 问题清单与优先级

| 优先级 | 问题 | 主要位置 | 用户表现 | 处理方向 |
|---|---|---|---|---|
| P0 | 统一 Suspense fallback 与页面结构不匹配 | `web-next/src/App.tsx` | 切换时先显示错误形状，随后整页跳变 | ✅ 已落地（待验收）：稳定的路由 pending 容器与分类型 skeleton |
| P0 | 主内容区没有路由滚动复位 | `web-next/src/components/layout/AppShell.tsx` | 新页面从旧页面的滚动位置开始 | ✅ 已落地（待验收）：监听 pathname，切换时复位 `main` |
| P0 | 高频页面首次访问才加载 chunk | `web-next/src/App.tsx`、`Sidebar.tsx` | 点击导航后等待动态 import | ✅ 已落地（待验收）：导航 hover/focus 预加载，控制预加载范围 |
| P0 | 匿名灰度桶可能重新随机 | `App.tsx`、`lib/flags.ts` | 灰度状态在重渲染或状态变化时不稳定 | ✅ 已落地（待验收）：session/local 范围固定匿名 bucket |
| P1 | Logs SSE 更新导致整页重渲染 | `web-next/src/pages/Logs.tsx` | 实时日志多时页面操作卡顿 | 拆分组件、memo、合并更新 |
| P1 | Groups 筛选和 runtime 状态带动整页计算 | `web-next/src/pages/Groups.tsx` | 搜索、筛选、运行状态变化时响应变慢 | 拆分列表项、筛选 debounce、收窄更新范围 |
| P1 | 页面切换后的 Query loading 策略不一致 | 各页面 Query | 返回页面时旧数据消失，出现二次等待 | 优先展示缓存数据，区分 initial loading 与 refetch |
| P2 | Auth Context 更新传播范围过大 | `web-next/src/store/auth.tsx` | 状态刷新时壳层和页面一起重渲染 | 拆分 state/action context 或引入 selector |
| P2 | Dashboard 派生数据每次 render 重算 | `web-next/src/pages/Dashboard.tsx` | 数据更新时有额外计算 | 对 map/sort/slice 使用 `useMemo` |
| P2 | 玻璃 blur 合成成本 | `web-next/src/index.css` | 低端设备切换或滚动掉帧 | 保留品牌效果，减少常驻 blur，完善降级 |

---

### 2.1 源码状态补充（2026-09-16）

- **P0 性能四项目前已落地，待验收**：`App.tsx` 的 `LazyPage` 已按路由传入 `TableSkeleton`/`CardGridSkeleton`/`LogsSkeleton`/`SettingsSkeleton`，未登录分支改用 `LoginSkeleton`；`AppShell.tsx` 已绑定 pathname 与 main 滚动 ref 并在切换时复位；Sidebar（`preloadPage`）已接入页面 loader 预加载——loader 已统一收敛到 `lib/page-loaders.ts` 的 `createPageLoader`（缓存 Promise、失败清 pending），`route-loaders.ts` 仅作 re-export；并配 `App.route-transition.test.tsx` 回归。命令面板已于 2026-11-07 后续需求中移除，本文 §3.3/§4 的相关描述不再适用。
- **灰度匿名 bucket 已用 `sessionStorage` 固定**：`flags.ts` 的 `getAnonymousBucket()` 读取/写入 `sessionStorage`（仅接受规范整数，存储不可用时由模块内存兜底），同一浏览器会话内保持一致；粘性用户仍按 `userBucket(userId)` 哈希。依赖变化和重挂载仍需验证。
- **Groups 已有部分计算优化与缓存保护**：列表过滤/排序、渠道映射已使用 `useMemo`，自定义排序有乐观更新和失败回滚，编辑保存返回实体后直接回填 `['groups']`。仍未见搜索 debounce 或卡片 memo 隔离；性能改造需保留自定义顺序、成员名次与路由 priority 的不同语义。
- **Query 并非没有缓存策略**：`main.tsx` 已配置 30 秒 `staleTime`、4xx 不重试与禁用窗口聚焦刷新。渠道、自定义模型、分组保存已取消在途查询并回填实体；下一步是核验返回页面、后台失败和跨 query key 的展示策略，不是重做已存在的保存回填。
- **Logs、Dashboard、Auth 的结构性待办仍成立**：Logs 的 live 状态与 SSE 订阅仍在页面层，已有 `LiveTable` 及部分派生 `useMemo`，未见消息批处理；Dashboard 的模型 map/sort/slice 仍直接计算；Auth 虽有 memoized value/actions，仍是单一 context。收益必须经性能采样确认。

## 3. 分阶段实施方案

### 阶段一：切换稳定性基础（P0）

四项 P0 已全部落地，待浏览器验收；实现事实见 [modules/web-next.md](../modules/web-next.md)。

- 路由 pending 容器：`App.tsx` 的 `LazyPage` 按路由传入 `TableSkeleton` / `CardGridSkeleton` / `LogsSkeleton` / `SettingsSkeleton`，未登录分支用 `LoginSkeleton`；失败仍由 `ErrorBoundary` 接管。
- 滚动复位：`AppShell.tsx` 监听 `pathname`，切换时把 `main.scrollTop` 即时复位到 0；按路由保存滚动位置不在本规划内。
- chunk 预加载：页面 loader 收敛到 `lib/page-loaders.ts` 的 `createPageLoader`（缓存 Promise、失败清 pending），`Sidebar.tsx` 在导航项 `onMouseEnter` / `onFocus` 时预加载；移动端保留点击后的正常加载路径。
- 匿名灰度桶：`flags.ts` 的 `getAnonymousBucket()` 用 `sessionStorage` 固定匿名 bucket，存储不可用时由模块内存兜底；粘性用户仍按 `userBucket(userId)` 哈希。`shouldUseNewWeb` 现为 `sticky-bucket ? (userId ? userBucket(userId) : getAnonymousBucket()) : userBucket(Math.random().toString())`，非粘性语义保留。命令面板已于 2026-11-07 的后续需求中移除，不再属于本规划范围。

回归用例：`App.route-transition.test.tsx`。

---

### 阶段二：高频更新页面降噪（P1）

目标是降低进入页面后的持续卡顿，尤其是实时日志和分组管理页面。

#### 3.5 拆分 Logs 页面实时更新路径

涉及：

- `web-next/src/pages/Logs.tsx`
- 可选新增 `web-next/src/components/logs/LiveLogTable.tsx`
- 可选新增 `web-next/src/components/logs/LogStatsBar.tsx`
- 可选新增 `web-next/src/components/logs/LogTraceDialog.tsx`

方案：

1. `LogsPage` 当前已经有 `LiveTable` 子组件；本项不是重复拆表，而是将现有 `LiveTable`、统计栏、追踪详情和错误日志区域的更新边界真正隔离。
2. 将 SSE 订阅和 live 状态管理集中在较小的容器中。
3. 对现有 `LiveTable`、统计栏、实时表格行、追踪详情弹窗分别使用稳定 props 和 `React.memo`；不依赖 `live` 的工具栏和错误日志区域不要接收 live props。
4. 表格行只接收自身需要的 request 数据；更新单条记录时避免无关行重复计算。
5. 对高频 SSE 消息设置轻量批处理窗口（建议 50–100ms），在一次 render 中合并多个消息；批处理不能改变最新记录优先顺序，也不能丢失最终状态。
6. `tracing` 详情只在打开弹窗或对应记录变化时更新，避免每个列表变化都重新驱动整页派生计算。
7. 保留现有连接状态、自动重连、停止全部和恢复接收行为。

验收：

- SSE 高频更新时，筛选器、按钮和非实时区域不随每条消息闪动。
- 实时列表顺序、重复 ID 替换、最多 200 条限制与现有行为一致。
- 打开追踪详情后仍能看到对应请求的最新状态。
- 切换到错误日志 Tab 后 SSE 能关闭，返回实时 Tab 后能恢复。

#### 3.6 优化 Groups 页面筛选与列表渲染

涉及：

- `web-next/src/pages/Groups.tsx`
- 相关分组卡片或列表子组件

方案：

1. 将单个分组卡片/行拆成稳定 props 的子组件并使用 `React.memo`。
2. 对文本搜索增加 150–250ms debounce；明确区分输入值和实际过滤值。
3. 保留已有列表排序/过滤与渠道映射的 `useMemo`；针对仍在卡片 render 内执行的成员排序和 runtime 派生计算测量后再优化，保证依赖数组完整，不重复包装已有计算。
4. 如果 runtime 更新频率高，只更新受影响的分组项，不让整个页面工具栏重新计算。
5. 不改变分组排序、priority 和成员编辑的现有语义。

验收：

- 连续输入搜索词时，输入框无明显延迟，列表不会每个字符产生多次无意义更新。
- runtime 状态更新仍能及时反映。
- 分组排序和编辑后的顺序与当前功能保持一致。

#### 3.7 统一 Query 的缓存显示策略

涉及：

- `web-next/src/main.tsx`
- 各页面的 `useQuery` 使用处

方案：

1. 区分 `isLoading`（无缓存的首次加载）与 `isFetching`（已有数据的后台刷新）。
2. 页面已有缓存数据时继续显示旧数据，仅在局部显示刷新状态。
3. 对适合的列表 Query 使用明确的 `placeholderData` 或保留上一次数据，避免筛选/路由切换时整块消失。
4. 不盲目提高全局 `staleTime`；按数据更新频率在页面或 query key 层级覆盖。
5. 保留现有 4xx 不重试和窗口聚焦不自动 refetch 的安全约束。

验收：

- 返回已访问页面时，缓存数据先展示，后台刷新不造成空白。
- 首次加载仍有明确 skeleton，错误状态和重试入口不被吞掉。
- 不因缓存策略展示明显过期且误导用户的关键状态。

---

### 阶段三：结构性优化与视觉微调（P2）

目标是在前两阶段稳定后，处理传播范围和低端设备成本。

#### 3.8 收窄 Auth Context 更新范围

涉及：

- `web-next/src/store/auth.tsx`
- `web-next/src/App.tsx`
- 依赖 `useAuth` 的布局和页面组件

建议顺序：

1. 先统计 `refreshStatus`、登录、登出和 bootstrapping 的实际更新频率。
2. 将稳定 action（login/logout/refresh）与易变状态拆成两个 context，减少 action 消费者被状态更新触发的重渲染。
3. 只有在仍有明显收益时，再引入 selector 模式；避免为了局部优化增加全局状态复杂度。
4. 登出清理 Query 缓存的安全语义保持不变。

#### 3.9 优化 Dashboard 派生计算

涉及：

- `web-next/src/pages/Dashboard.tsx`

将 tokens by model 的 map、sort、slice 等派生计算放入 `useMemo`，并检查数组引用是否在 Query 更新之外稳定。该项优先级低于 Logs 和 Groups，不应为了微小收益引入额外抽象。

#### 3.10 评估玻璃效果的合成成本

涉及：

- `web-next/src/index.css`
- 相关 layout class

方案：

1. 保留现有品牌玻璃风格，不整体移除 `backdrop-blur`。
2. 通过开发者工具对滚动和路由切换记录合成层开销。
3. 对常驻大面积 blur 提供低透明度或无 blur 降级类。
4. 与现有 `prefers-reduced-motion` 和透明度降级策略保持一致。

---

## 4. 实施顺序与提交拆分

P1 / P2 仍按「一个主题一个提交」推进，便于回滚和定位体验变化；不得把 P2 的架构改动与 P1 的体验修复强行合并，避免难以判断收益来源。P0 已落地的提交见 git 历史。

---

## 5. 验收矩阵

遵循 [`docs/STABILITY_UX_BASELINE.md`](../STABILITY_UX_BASELINE.md)，至少覆盖以下组合：

### 5.1 页面与网络状态

- 1440px 桌面、768px 平板、390px 移动端。
- 首次进入页面、重复进入页面、浏览器前进/后退。
- 动态 chunk 慢、API 慢、API 失败、SSE 断开后重连。
- Dashboard、列表页、Groups、Logs、Settings 五类页面。

### 5.2 交互与视觉

- 切换后滚动位置正确。
- 导航项 hover、focus、点击预加载行为正确。
- 键盘 Tab/Enter/Escape 仍可操作。
- 浅色和深色主题下 skeleton 与真实页面无明显跳变。
- `prefers-reduced-motion` 开启时不依赖过渡动画。
- 无意外横向滚动，主内容区高度和侧栏状态稳定。

### 5.3 性能观察项

实现阶段记录以下对比数据，不预设脱离设备的绝对阈值：

- 路由点击到目标页面首个稳定结构出现的时间。
- 动态 chunk 请求开始时间，以及点击前是否已完成预加载。
- 路由切换期间的 React commit 次数和最长 commit 时间。
- Logs SSE 高频更新时每秒 commit 数量。
- 切换前后主线程长任务数量和持续时间。
- Query 重新进入页面时是否展示缓存数据。

---

## 6. 风险与不做事项

### 风险

- 预加载过多会增加首屏带宽和缓存压力，必须限制在高频路由。
- 过度 memo 可能造成依赖遗漏和陈旧数据，组件拆分后必须保留现有行为测试。
- SSE 批处理会增加极短的显示延迟，窗口不能过大，也不能改变最终状态。
- Query 缓存展示过期数据时，需要保留明确的刷新状态。
- 路由滚动复位与浏览器历史滚动恢复可能存在冲突，需要在真实导航流程中验证。
- 玻璃效果优化不能破坏现有主题和品牌层次。

### 本规划不包含

- 不更换 React Router、TanStack Query 或整体状态管理框架。
- 不新增后端接口，不改变 SSE 消息协议。
- 不用动画掩盖 chunk 加载或 API 请求延迟。
- 不一次性预加载所有页面。
- 不为低收益的微优化引入新的重型依赖。
- 不改变现有权限、认证、灰度和登出清缓存语义。

---

## 7. 完成定义

当以下条件全部满足时，可认为本轮优化完成：

- P0 四项已实现并通过验收矩阵。
- 高频路由首次切换不再出现明显空白和错误形状跳变。
- Logs 实时更新不会使页面整体操作明显掉帧。
- Query 缓存和错误状态行为经过回归确认。
- `prefers-reduced-motion`、键盘可用性、深浅色主题和移动端布局没有退化。
- 每个实施主题有独立变更记录，性能对比数据和残余问题写入对应 PR 或后续审计文档。
