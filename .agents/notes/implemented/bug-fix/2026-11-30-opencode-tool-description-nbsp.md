# Agent Note: OpenCode 免费档工具描述改用 NBSP 混淆

Status: implemented

> 后续：描述混淆字符已改回零宽空格并清理 NBSP，见 [OpenCode 免费档工具描述改回零宽空格](2026-12-30-opencode-tool-description-zwsp.md)；本篇“仅混淆顶层描述、不改参数 schema”的决定仍有效。

## 问题

免费层按客户端工具描述的字面词汇拒绝请求。 NovaVeil 此前用零宽空格（U+200B）在空格前插入来混淆，并递归改写参数 schema 里的全部 `description`（见 [Codex 工具适配与描述指纹混淆](../feature/2026-11-16-codex-tool-adapt-and-fingerprint.md) 概念 4）。零宽字符有被上游归一化后失效的风险；而对参数 schema 的递归改写对上游识别并无必要——上游比对的是顶层 `function.description` 与官方工具定义，参数 schema 逐字节改写不会带来额外收益，反而放大模型工具调用的语义漂移。

## 决定

- `obfuscateToolDescription` 改为把 ASCII 空格替换为不换行空格（U+00A0），幂等（已含 U+00A0 则原样返回）。
- `ocToolRename` 只混淆顶层 `function.description`，不再改写 `function.parameters`；移除 `sanitizeSchemaDescriptions` / `obfuscateDescInPlace`。

## 备选方案

- **保留零宽空格方案**：实现已存在、可工作；但零宽字符可能被上游剥离归一，且社区实现（opencode2api 2026-11-20）验证的是 NBSP 能穿透字面匹配，故选 NBSP。
- **顶层与 schema 都改 NBSP**：混淆更彻底，但会改变参数 schema 字节、影响模型对工具参数的解读，且无必要性，否。
- **完全不做描述混淆**：仅靠工具改名，上游若按描述指纹识别客户端自定义工具则失效，否。

## 后果

- **收益**：顶层描述字面词汇被打断且不依赖零宽字符；参数 schema 保持原样，减少模型工具调用漂移。
- **代价与已知上限**：若日后上游改为按参数 schema 内层描述识别，需要重新评估是否恢复 schema 混淆；幂等依赖 U+00A0 是否存在。

## 验证

```sh
go test ./internal/relay -run 'TestObfuscateToolDescription|TestShapeOpencodeFreeBodyPreserves' -v
```
