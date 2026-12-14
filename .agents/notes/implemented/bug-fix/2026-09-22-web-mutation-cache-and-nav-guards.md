# Agent Note: web 明文不进 mutation 缓存，并收紧导航防护

Status: implemented

## 问题

眼睛揭示已经不把密钥放进 `useQuery`，但渠道保存仍把含 `keys[].key` 的草稿当作 mutation variables，创建 API Key 的返回值留在 `mutation.data`。登出前这些明文可以从 React Query 的 mutation state 读回。`legacy-path` 的前缀判断放行了 `/\evil.com` 和 `///host`：前者浏览器把反斜杠当成斜杠，后者经 URL 解析落到别的源。全库 JSON 导入把增量写入描述为覆盖，且选中文件后未显示 dry-run 预检结果。启停、删除、文本导入、队列上移和全停在写缓存之前没有取消对应列表查询，在途 refetch 会把旧列表写回来。

## 决定

- 渠道保存用一次性 ticket 取出草稿。`mutation.state.variables` 只保留数字，不保留 `keys[].key`。创建 API Key 的请求体放在提交瞬间的 ref 里，mutation 返回值去掉 `api_key`；明文只经 `onCreated` 进入「仅此一次」对话框的组件 state。全库导入的 `File` 同样不进 variables。
- 非空 `channel_proxy` 在列表里只显示 `****`。编辑器点眼睛时 `POST /channel/proxy/:id`，明文只留在高级页组件 state，不进 React Query。保存时字段仍是 `****` 就省略该字段，不当成新代理；复制渠道同样不把 `****` 写进新渠道。空串仍表示清除。（后续决定反转：渠道代理在管理台直接显示明文，移除眼睛揭示与 `****` 哨兵，见 [管理台直接显示渠道代理明文](../simplification/2026-09-24-show-channel-proxy-plaintext-in-admin-ui.md)。）
- `safeLegacyHref` 用 `URL` 解析。只放行 `http`、`https`、`mailto`，以及相对 `http://localhost` 解析后仍同源的 `/`、`./`、`../` 路径。原始值里的反斜杠或空白一律回退 `/legacy`。这收紧 [legacy-path 链接协议白名单](./2026-09-21-legacy-path-href-protocol-allowlist.md)，不恢复把 flags 原值直接写入 `href`。
- 全库 JSON 导入先 POST `/setting/import?dry_run=true`，展示新增、跳过、按 key 更新的数量与冲突和校验问题。仅 `can_import=true` 时显示已有的二次确认组件 `ConfirmButton`，确认后再 POST 实际导入。备份按增量契约导入，保留本地其他行。
- 页面只使用当前预检请求返回的结果。重新预检期间禁用文件选择，移除旧结果和确认按钮，避免沿用前一次的许可。取消或导入成功时一并清除文件和预检状态。
- 对话留存开关、天数和目录容量各自加载。未保存的输入独立于查询结果，开关迟到时保留正在编辑的天数和容量。保存只提交改过的字段。`saveSettingField` 收到成功响应后取消该字段的旧查询，再把服务端返回值写入缓存。
- 删除渠道或移除渠道模型后，刷新分组、评估排序和 Token 密度列表，让管理台及时反映后端清理的关联记录。变更渠道地址也刷新密度列表。
- 写之前 `cancelQueries` 对应列表：自定义模型启停/删除、API Key 删除/创建/更新、渠道文本导入取消 `["channels"]` 或 `["keys"]`。评估队列上移/停止、日志全停/恢复在 `setQueryData` 之前再取消一次对应 queryKey。渠道删除、分组保存、渠道与自定义模型主保存原有的 cancel 保持不动。
- 小屏抽屉在 `max-width: 767px` 时把 Tab 圈在侧栏内，关闭后焦点回到打开按钮；桌面常驻侧栏不圈定。脱敏内置规则空态用 `EmptyState`。强制改密页和灰度回退提示用 `BrandMark`。总览「模型用量 Top」在统计失败时显示加载失败，不用「暂无模型用量」。`router.nginx.conf` 的 `/healthz`、`/legacy`、`/assets/`、`/__flags/` 重复五条安全头，`style-src` 仍保留 `'unsafe-inline'`。

眼睛揭示仍不走 `useQuery`，见 [API Key / Channel Key 明文 reveal 不进入 React Query 缓存](./2026-09-21-api-key-channel-key-reveal-outside-react-query.md)。管理台「加入排序」仍只对 `ok` 可点。

## 备选方案

- **保存成功后 `mutation.reset()` 清掉 variables**：能抹掉已经写入的草稿，但 reset 与在途 mutation promise 抢状态，失败路径上明文会多留一轮。ticket 从一开始就不把草稿放进 state。
- **创建结果继续留在 `mutation.data`，只在登出时 `queryClient.clear()`**：登出前的窗口仍然可读，不符合「创建明文只放组件 state」。
- **全库导入用新的确认对话框**：归档清空已经是两段式 `ConfirmButton`，再造一套对话框会有两套确认交互。
- **队列 SSE 每次 `setQueryData` 都先 cancel**：上移/停止是用户发起的写；SSE 是连续推送，每条都 cancel 会打断 5 秒轮询，还可能让后到的事件先落缓存。SSE 推送保持直接写入。

## 后果

- **收益**：登出前不能从 query cache 或 mutation state 读回渠道保存草稿、创建返回的 `api_key`、用户输入的自定义密钥和导入文件正文。`/\evil.com`、`///evil.com` 和带空白的 legacy 链接回到 `/legacy`。导入前可查看增量影响与校验结果，现有行不会被描述成或按全库覆盖处理。列表写与在途 refetch 不再互相覆盖。
- **代价与已知上限**：渠道保存进行中，ticket 对应的草稿只活在那一次 `mutationFn` 的局部变量里，不在 cache state。创建成功后的明文仍在对话框组件 state，关掉才丢，这是「仅此一次」展示所要求的。评估队列的 SSE 回调仍直接 `setQueryData`。`router.nginx.conf` 的安全头与 `nginx.conf` 一样是内联重复，改 CSP 要改两处文件。

## 验证

历史验证记录中，`web-next` 下相关 `pnpm exec vitest run` 通过，覆盖渠道、密钥和设置页等行为。当前导入契约由 `Settings.test.tsx` 检查选文件先预检、重查期间旧结果失效、预检拒绝时禁止提交和允许时需要二次确认。`api.endpoint.test.ts` 检查两次调用的路径与请求体。

`Settings.test.tsx` 还覆盖开关迟到时天数草稿不变，以及重开页面后显示已保存的值。
