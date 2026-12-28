# Agent Note: OpenCode 自动体检改为按渠道独立开关

Status: implemented

## 问题

OpenCode 账号自动体检原先由全局设置 `opencode_account_auto_probe` 控制，开启时后台任务每 24 小时扫描全部符合条件的渠道，关闭时全部渠道都停止。管理员只希望部分渠道参与自动体检时，无法按渠道启停：关闭全局会停掉所有渠道，保持开启又会体检不想消耗额度的渠道。账号体检页上的开关紧邻渠道选择框，但实际保存的是全局状态。

## 决定

1. `channels` 表新增 `auto_probe` 布尔列（`model.Channel.AutoProbe`，JSON `auto_probe`，默认 `false`）；渠道更新请求支持单独提交 `auto_probe`，沿用 `op.ChannelUpdate` 落库并刷新渠道缓存，渠道编辑器不暴露也不覆盖该字段。
2. `AutoProbeOpencodeAccounts` 不再读取全局设置；每轮遍历缓存渠道时只处理 `auto_probe=true` 且启用中、免费档且代理含 `{account}`、非 WARP 的渠道。`keyed` 渠道的一个开关覆盖该渠道全部 Key。
3. 移除全局设置键 `opencode_account_auto_probe` 的读写、缓存补种和 `/channel/proxy-accounts/auto-probe` 接口。账号体检页从当前所选渠道的 `auto_probe` 读取开关状态，切换只提交 `{ id, auto_probe }` 到渠道更新接口，并用保存响应更新渠道列表缓存；切换渠道即展示该渠道自己的状态。
4. 迁移 037 将所有存量渠道的 `auto_probe` 置为 `false`，并删除旧全局设置行；新建渠道默认 `false`。升级后所有渠道默认关闭自动体检，由管理员逐个开启。

## 备选方案

- **迁移时沿用旧全局开关值回填存量渠道** — 最强论据是升级后行为与旧状态一致；但产品明确选择升级后全部默认关闭，避免旧全局开启状态让管理员未逐个确认就消耗渠道额度，否掉。
- **在设置表保存开启渠道 ID 的 JSON 列表** — 最强论据是无需给渠道表加列；但渠道删除会留下失效引用，开关也不是渠道自身契约，无法随渠道缓存直接读取，否掉。
- **按 Key 粒度保存开关** — 最强论据是 keyed 渠道每个 Key 可独立控制；但当前需求是渠道级开关，逐 Key 管理增加界面与存储复杂度，且一个渠道内的 Key 共享同一渠道配置，否掉。
- **只改前端让开关看起来按渠道** — 最强论据是无需迁移与改后台；但后台仍会按全局状态扫描全部渠道，无法实现真实按渠道启停，否掉。

## 后果

- 每个渠道可独立开启或关闭自动体检，互不影响；页面状态与后台实际执行范围一致。
- 升级后所有存量渠道自动体检关闭，需要管理员在账号体检页逐个开启；旧全局开关值不再生效。
- 开关按渠道保存，keyed 渠道开启后该渠道的全部 Key 都会参与自动体检。
- 渠道删除时随渠道行一起清理开关，不产生独立配置残留。

## 验证

```sh
go test ./internal/db/migrate -run TestResetOpencodeAccountAutoProbeToPerChannel -v
go test ./internal/relay -run TestAutoProbeOpencodeAccountsOnlyProbesEnabledChannels -v
cd web-next && pnpm vitest run src/pages/ProxyAccounts.test.tsx
```

- 迁移测试验证存量渠道 `auto_probe` 全部关闭且旧全局设置行被删除。
- 后台任务测试验证两个渠道中只有开启 `auto_probe` 的渠道账号被体检，关闭渠道不发起探测。
- 前端测试验证切换渠道展示各自开关状态，开启某个渠道只提交该渠道的 `{ id, auto_probe }`，不影响其他渠道。
