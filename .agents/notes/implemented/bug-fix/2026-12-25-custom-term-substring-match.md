# Agent Note: 自定义拦截词增加可选包含匹配

Status: implemented

## 问题

管理员把 `github` 配成自定义拦截词后，输入 `github1222` 测试显示「未命中任何规则」。默认的整词匹配对纯 ASCII 词编译成 `\bgithub\b`：`\b` 是 ASCII 单词边界，数字属于单词字符，`github` 与 `1222` 之间没有边界，因此整条不命中；`GitHub1222` 还因区分大小写漏掉。项目代号、内部术语常带数字后缀或大小写混写，需要一种按词选择的包含匹配，但不能改变现有默认行为。

## 决定

每个自定义拦截词新增 `match_mode` 字段：`""`/`"word"` 为整词匹配（默认，保持原有行为：纯 ASCII 词加 `\b` 边界且区分大小写，中文等非 ASCII 词字面匹配），`"substring"` 为包含匹配（任意位置出现即命中，忽略大小写）。老配置缺少该字段时按整词处理，默认行为零变化。

`internal/model/mask_setting.go` 的 `MaskConfigTerm` 新增字段并校验取值；`internal/relay/mask_integration.go` 与 `internal/server/handlers/mask.go` 把它透传给引擎；`internal/relay/mask/engine.go` 按「匹配方式+原文」编译并缓存正则，同一词改方式会重新编译。前端 `web-next/src/pages/Mask.tsx` 新增「匹配方式」列与新增弹窗下拉，默认整词。

包含匹配词不享整词词的候选优先权，与内置规则同处同起点长匹配优先：短包含词若被无条件优先，`gh` 会把 `ghp_...` 拆成「占位符 + `p_...`」泄露凭据尾段；整词词仍按原有 TERM 优先，保证默认行为不变。

## 备选方案

- **全局一个「包含匹配」开关** — 配置最简单，但同一次配置里无法让部分词整词、部分词包含，管理员只能二选一。
- **统一改成包含匹配** — 能一次解决所有漏匹配，但会改变默认行为与既有测试语义，`cat` 会命中 `category`，与「默认保持原样」的要求冲突。
- **字母边界（前后不紧邻英文字母才算命中）** — 可兼顾 `github1222` 与 `cat/category`，但 Go 的 RE2 不支持前后向断言，需要另写扫描逻辑，改动与测试成本高于收益。

## 后果

- **收益**：默认整词行为完全不变；需要宽松匹配的词可按条开启包含匹配，`github1222`、`GitHub`、`token_2024` 均可命中。
- **代价与已知上限**：包含匹配误伤面更大（`cat` 命中 `category`），由管理员按词自行选择；配置 schema 新增可选字段，备份/导入中的老数据缺省为整词。

## 验证

`TestEngine_CustomTermsWholeWordDefault` 与 `TestEngine_WholeWordTermStaysCaseSensitive` 锁定默认整词、区分大小写；`TestEngine_CustomTermsSubstringMode` 与 `TestEngine_CustomTermsSubstringIgnoreCase` 覆盖包含匹配与忽略大小写；`TestEngine_SubstringTermDoesNotTruncateCredential` 断言短包含词不截断更长凭据；`TestCustomTermTableDropsRemovedTerms` 断言改匹配方式会重新编译。

```sh
go test ./internal/relay/mask -run 'TestEngine_(CustomTerms|WholeWord|Substring)|TestCustomTermTable' -count=1
```
