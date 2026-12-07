# Agent Note: 上下文预估剔除媒体载荷并按固定值计

Status: implemented

## 问题

图片/音频/视频以 base64 或 data URI 塞在请求体中，而 `estimateRequestTokens` 把整段 JSON 当文本按「ASCII 4 字符 1 token」计数，带来两个后果：

- 预估严重虚高：一张 64 KB 图片的 base64 约 8.7 万字符，被估成约 2.2 万 token，上游真实仅数百到千余 token。
- 密度被污染：`observeTokenDensity` 用同一基准当分母学习密度，图片请求的 `prompt ÷ base` 极小，常被夹到 0.25 下限；攒够样本后，同一「渠道:模型」的纯文本预估也会被拖偏。

## 决定

- `estimateRequestTokens` 与 `estimateRequestTokensText` 先按原字符宽度计数，再用 gjson 在协议规定的内容字段识别媒体块，把媒体载荷（base64 或 URL 字符串）的字节从窄字符计数中扣除，最后每个媒体按固定 `mediaTokenCost = 1000` token 折算回基准（`mediaBaseEquivalent = round(1000 / defaultTokenDensity)`）叠加。
- 识别范围：OpenAI Chat `image_url`、OpenAI Responses `input_image`、Anthropic `image.source.data`、`input_audio`、`audio_url`、`video_url`，以及 Gemini `inline_data` / `inlineData` / `file_data`。只遍历 `messages[].content[]`、`input[]` 与其 `content[]`、`contents[].parts[]`，并展开一层 Anthropic `tool_result.content[]` 和 Responses `function_call_output.output[]`；不递归任意子树。
- 元数据、工具参数定义、示例和未知扩展字段保持文本计数。扫描层数由协议固定，嵌套扩展字段不会增加调用栈或导致逐层重扫；取消后的单次扫描仍受既有请求体字节上限约束。
- 非 JSON 请求体（首字符非 `{` / `[`）保持原字符计数；纯文本 JSON 口径不变。
- 路由过滤、拒绝文案、日志兜底（`sanitizeUsage`）与密度学习共用同一基准，四处随之同步修复。

## 备选方案

- **只剔除 base64、媒体不计 token**：最省事，但会固定低估约 1K，且图片请求观测密度偏高，反而污染密度，未选。
- **解码图片按宽高与模型公式估算**：更接近真实，但要解码大图、按模型分叉公式，开销与复杂度高，未选。
- **引入本地 tokenizer（tiktoken 等）**：各上游分词器不同、依赖重，对「是否明显超限」收益有限，沿用既有否决策略。
- **只改路由预估、不改 `estimateRequestTokensText`**：密度学习仍拿含 base64 的分母，污染继续，未选。
- **全树递归并在固定深度截断**：可以保留未知字段中的媒体识别，但会把任意 schema 样例误计为媒体，且截断会静默漏计；按协议内容字段限定遍历位置。

## 后果

- **收益**：媒体请求预估从数万降到约 1K/张，且不随图片体积变化；图片请求不再把密度拉到下限，纯文本预估不被连带拖偏；四个出口同源修复。
- **代价与已知上限**：每媒体 1000 是粗估，大图或视频可能偏低；仅识别白名单媒体类型、字段与内容位置，新增协议形态需补契约用例；固定值不按模型分辨率差异调整。

## 验证

- `TestEstimateRequestTokens` 系列覆盖媒体载荷大小无关、Gemini 与工具结果内容、2 万层嵌套及非内容字段保持文本计数。
- `BenchmarkEstimateRequestTokensDeepNesting` 以 100 / 1000 / 10000 层嵌套检查扫描开销随输入长度增长。
- 验证命令由用户或 CI 执行：`go test ./internal/relay -run 'Estimate|ContextFit|SanitizeUsage|Density' -count=1`；基准命令：`go test ./internal/relay -run '^$' -bench BenchmarkEstimateRequestTokensDeepNesting -benchmem`。
