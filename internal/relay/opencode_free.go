package relay

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/kingsunb/NovaVeil/internal/model"
	"github.com/kingsunb/NovaVeil/internal/op"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// OpenCode Zen 免费档只接受「Agent 形态」的流式请求: stream=true 且请求体携带
// shell/edit/glob/grep/read 这五个核心工具名, 否则一律 403 FreeTierError。本文件
// 在连线上游前把免费模型的请求规范化成该形态, 并在客户端原本是非流式时把上游
// 折叠出的 SSE 聚合回 JSON。行为对齐 opencode2api 的匿名/免费档请求改写, 不复用其实现。
//
// 2026-10-14 起上游对工具定义做逐字节比对: 名字存在不够, description 与 parameters
// 必须与官方 CLI 完全一致, 占位 stub 会被 403 拒绝。因此本文件 embed 了从官方客户端
// 捕获的真实定义(opencode_tools.json), 注入和同名替换均用真实定义。

// opencodeFreeCoreTools 是免费档判定 Agent 形态所需的核心工具名。缺任一即被上游拒绝。
// OpenCode 2.x 将 bash 重命名为 shell; 旧名 bash 的定义上游不认识, 会 403。
var opencodeFreeCoreTools = []string{"shell", "edit", "glob", "grep", "read"}

// opencodeToolsJSON 是从 OpenCode 官方客户端捕获的真实工具定义(description + JSON schema)。
// 上游对每个识别的工具名做逐字节比对, 占位 stub 会被 403 FreeTierError 拒绝。
//
//go:embed opencode_tools.json
var opencodeToolsJSON []byte

// opencodeToolDef 是 opencode_tools.json 中单个工具的定义。
type opencodeToolDef struct {
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

var (
	opencodeToolsOnce sync.Once
	opencodeTools     map[string]opencodeToolDef
)

// loadOpencodeTools 解析 embed 的真实工具定义; 失败时返回空表(降级为占位, 上游会 403)。
func loadOpencodeTools() {
	opencodeToolsOnce.Do(func() {
		defs := make(map[string]opencodeToolDef)
		if err := json.Unmarshal(opencodeToolsJSON, &defs); err != nil {
			defs = map[string]opencodeToolDef{}
		}
		opencodeTools = defs
	})
}

// knownOpencodeTool 返回工具名的真实定义; 未收录返回 false。
func knownOpencodeTool(name string) (opencodeToolDef, bool) {
	loadOpencodeTools()
	def, ok := opencodeTools[name]
	return def, ok
}

// opencodeToolMatches 判定工具定义完全一致。
func opencodeToolMatches(def opencodeToolDef, tool gjson.Result, protocol string) bool {
	namePath, descPath, paramPath := toolFieldPaths(protocol)
	if protocol == model.UpstreamProtocolChat {
		if tool.Get("function.strict").Type != gjson.False {
			return false
		}
	}
	if tool.Get(descPath).String() != opencodeToolDescription(tool.Get(namePath).String(), def.Description) {
		return false
	}
	if def.Parameters == nil {
		return true
	}
	var parameters map[string]any
	if err := json.Unmarshal([]byte(tool.Get(paramPath).Raw), &parameters); err != nil {
		return false
	}
	return reflect.DeepEqual(parameters, def.Parameters)
}

func toolFieldPaths(protocol string) (namePath, descPath, paramPath string) {
	switch protocol {
	case model.UpstreamProtocolAnthropic:
		return "name", "description", "input_schema"
	case model.UpstreamProtocolResponses:
		return "name", "description", "parameters"
	default:
		return "function.name", "function.description", "function.parameters"
	}
}

// opencodeToolDescription 按平台调整 shell 工具描述。
// 官方 Windows 客户端实抓(2026-10-23, Git Bash 与 PowerShell 两种启动环境一致)
// 发的是 "on Windows using bash": 平台词随 GOOS 变, shell 词恒为 bash。
func opencodeToolDescription(name, description string) string {
	if name == "shell" && runtime.GOOS == "windows" {
		return strings.Replace(description, "on Linux using bash", "on Windows using bash", 1)
	}
	return description
}

// isOpencodeFreeModel 判定该渠道上的模型是否落在 OpenCode Zen 免费档:
// 渠道 BaseURL 是 /zen 或 /inference(见 model.OpenCodeTier 的档位识别), 并且
// 渠道是内置免费渠道, 或模型名含 "free" 子串(不区分大小写, 对齐 opencode2api
// 的 isFreeModel 兜底)。Go 档(/zen/go 或 /zen/v1)是付费档, 不做改写。
func isOpencodeFreeModel(channel model.Channel, modelName string) bool {
	if model.OpenCodeTier(channel.BaseURL) != "zen" {
		return false
	}
	if channel.IsFree {
		return true
	}
	return strings.Contains(strings.ToLower(strings.TrimSpace(modelName)), "free")
}

// opencodeV2CompletionLimit 是免费档转发路径补的输出上限。
const opencodeV2CompletionLimit = 128000

// opencodeProbeCompletionLimit 是体检模板默认输出上限。
const opencodeProbeCompletionLimit = 64000

// opencodeUpstreamFamily 返回 v2 family 段。
func opencodeUpstreamFamily(provider model.ChannelProvider) string {
	switch provider {
	case model.ChannelProviderOpenAI, model.ChannelProviderOpenAIResponses:
		return "openai"
	case model.ChannelProviderAnthropic:
		return "anthropic"
	default:
		return ""
	}
}

// opencodeFamilyForFormat 按客户端协议选 family。
func opencodeFamilyForFormat(format llm.APIFormat) string {
	switch format {
	case llm.APIFormatOpenAIChatCompletion, llm.APIFormatOpenAIResponse:
		return "openai"
	case llm.APIFormatAnthropicMessage:
		return "anthropic"
	default:
		return ""
	}
}

// opencodeV2FamilyBaseURL 仅补裸 /inference。
func opencodeV2FamilyBaseURL(base string, channel model.Channel, family string) string {
	if family == "" || !isOpencodeFreeLane(channel) ||
		strings.HasSuffix(strings.TrimSpace(channel.BaseURL), "##") {
		return base
	}
	parsed, err := url.Parse(base)
	if err != nil || strings.TrimRight(parsed.Path, "/") != "/inference" {
		return base
	}
	parsed.Path = "/inference/" + family
	parsed.RawPath = ""
	return parsed.String()
}

// opencodeModelProtocol 在渠道模型表中按名查 UpstreamProtocol; 未找到或为空返回 chat(默认)。
func opencodeModelProtocol(channel model.Channel, modelName string) string {
	for i := range channel.Models {
		if channel.Models[i].Name == modelName {
			if p := channel.Models[i].UpstreamProtocol; p != "" {
				return p
			}
			break
		}
	}
	return model.UpstreamProtocolChat
}

// opencodeV2Accept 是官方客户端发出的 Accept。
const opencodeV2Accept = "*/*"

// isOpencodeFreeLane 报告渠道是否属于 OpenCode 免费档: OpencodeCompat 且档位为 "zen"
// (/zen 与 /inference)。/zen/v1、/zen/go 的 go 档与其余渠道均不在内。
// 与 helper.ChannelHttpClient 选择 Bun 传输的门控同口径。
func isOpencodeFreeLane(channel model.Channel) bool {
	return channel.OpencodeCompat && model.OpenCodeTier(channel.BaseURL) == "zen"
}

// opencodeFreeLaneAccept 返回该免费档官方客户端的 Accept 值; 非免费档返回空串。
// 调用方据此让出站请求使用官方 Accept, 而不是流式透传的默认 text/event-stream:
// 上游会把 Accept 不一致视为非官方客户端。
func opencodeFreeLaneAccept(channel model.Channel) string {
	if !isOpencodeFreeLane(channel) {
		return ""
	}
	return opencodeV2Accept
}

// applyOpencodeFreeLaneHeaders 在连线上游前设置 OpenCode 免费档的请求头:
//   - User-Agent 动态覆盖为 opencode/latest/2.7.0/cli, Accept 用 */*;
//   - v2.3.0 实抓不发送 x-opencode-request, 陈旧值显式删除;
//   - Anthropic 出站补 beta=true。
//
// 仅对免费档改写头, 改写发生在 applyChannelConfig 之后, 覆盖渠道静态同名头。
// x-opencode-project 由关联头注入统一处理。
func applyOpencodeFreeLaneHeaders(channel model.Channel, request *httpclient.Request, modelName string) {
	accept := opencodeFreeLaneAccept(channel)
	if accept == "" || request == nil {
		return
	}
	if request.Headers == nil {
		request.Headers = make(http.Header)
	}
	request.Headers.Set("Accept", accept)
	request.Headers.Set("x-opencode-client", "cli")
	isAnthropic := opencodeModelProtocol(channel, modelName) == model.UpstreamProtocolAnthropic
	if isAnthropic {
		request.Headers.Set("anthropic-version", "2023-06-01")
	}
	// 动态覆盖渠道静态 UA，存量库也生效。
	request.Headers.Set("User-Agent", model.OpencodeV2UserAgent())
	// v2.3.0 实抓无此头, 删除陈旧值
	request.Headers.Del("x-opencode-request")
	if isAnthropic {
		applyAnthropicBetaQuery(request)
		request.Headers.Set("anthropic-beta", "interleaved-thinking-2025-05-14")
	}
}

// v2 Anthropic 补 beta, 保留原 query。
func applyAnthropicBetaQuery(request *httpclient.Request) {
	if request.Query == nil {
		request.Query = make(url.Values)
	}
	request.Query.Set("beta", "true")
	parsed, err := url.Parse(request.URL)
	if err != nil {
		return
	}
	query := parsed.Query()
	if query.Has("beta") {
		query.Del("beta")
		parsed.RawQuery = query.Encode()
		request.URL = parsed.String()
	}
}

// bodyModelName 从请求体提取 model 字段; 空串表示无法识别(不改写)。
func bodyModelName(body []byte) string {
	return gjson.GetBytes(body, "model").String()
}

// 返回本轮新增的工具别名。
func shapeOpencodeFreeBody(body []byte, protocol string) ([]byte, bool, map[string]string) {
	return shapeOpencodeFreeBodyWithEnv(body, protocol, resolveOpencodeClientEnv(body, protocol))
}

func shapeOpencodeFreeBodyWithEnv(body []byte, protocol string, env model.PromptEnvironment) ([]byte, bool, map[string]string) {
	if !gjson.ValidBytes(body) || !gjson.ParseBytes(body).IsObject() {
		return body, false, nil
	}
	switch protocol {
	case model.UpstreamProtocolChat, model.UpstreamProtocolResponses, model.UpstreamProtocolAnthropic:
	default:
		return body, false, nil
	}
	out := body
	changed := false
	// 标题请求无工具, 补 agent 工具集会被免费层拒
	isTitle := isTitleGenerationRequest(body)
	if !gjson.GetBytes(out, "stream").Bool() {
		if next, err := sjson.SetBytes(out, "stream", true); err == nil {
			out, changed = next, true
		}
	}
	if protocol == model.UpstreamProtocolResponses {
		if next, injected := ensureOfficialOpencodeInstructions(out, bodyModelName(out), env); injected {
			out, changed = next, true
		}
	}
	if protocol != model.UpstreamProtocolChat && !isTitle {
		if next, injected := ensureOpencodeFreeTools(out, protocol); injected {
			out, changed = next, true
		}
	}
	if !gjson.GetBytes(out, "max_tokens").Exists() && !gjson.GetBytes(out, "max_completion_tokens").Exists() && !gjson.GetBytes(out, "max_output_tokens").Exists() {
		if next, err := sjson.SetBytes(out, protocolTokenLimitField(protocol), opencodeV2CompletionLimit); err == nil {
			out, changed = next, true
		}
	}
	if protocol != model.UpstreamProtocolChat {
		return out, changed, nil
	}
	if !gjson.GetBytes(out, "stream_options.include_usage").Bool() {
		if next, err := sjson.SetBytes(out, "stream_options.include_usage", true); err == nil {
			out, changed = next, true
		}
	}
	if next, injected := ensureOfficialOpencodeSystem(out, bodyModelName(out), env); injected {
		out, changed = next, true
	}
	var aliases map[string]string
	if !isTitle {
		var next []byte
		next, aliases = ensureOfficialToolset(out)
		if !bytes.Equal(next, out) {
			out, changed = next, true
		}
	}
	if normalized := normalizeOpencodeChatBody(out, v2ChatKeyOrder); normalized != nil {
		out = normalized
	}
	return out, changed, aliases
}

// ocOfficialSystemPrefixLen 是官方系统提示幂等判定的前缀长度。
const ocOfficialSystemPrefixLen = 64

// renderOfficialOpencodeTemplate 渲染官方系统提示, 第二返回值是幂等判定前缀。
func renderOfficialOpencodeTemplate(modelName string, env model.PromptEnvironment) (string, string, bool) {
	templates, err := loadOcProbeTemplates()
	if err != nil || templates["v2"] == nil {
		return "", "", false
	}
	raw := templates["v2"].System
	prefix := raw
	if len(prefix) > ocOfficialSystemPrefixLen {
		prefix = prefix[:ocOfficialSystemPrefixLen]
	}
	official := raw
	workdir := env.WorkingDirectory
	if workdir == "" {
		workdir = "unknown"
	}
	official = strings.ReplaceAll(official, "{{MODEL_NAME}}", modelName)
	official = strings.ReplaceAll(official, "{{MODEL_ID}}", modelName)
	official = strings.ReplaceAll(official, "{{DATE}}", ocProbeDate(time.Now()))
	official = strings.ReplaceAll(official, "{{WORKDIR}}", workdir)
	official = ocApplyPromptEnvironment(official, env)
	if strings.Contains(official, "{{") {
		return "", "", false
	}
	return official, prefix, true
}

// ocPromptEnvironmentSetting 读取环境覆盖配置, 未配置返回零值。
func ocPromptEnvironmentSetting() model.PromptEnvironment {
	raw, err := op.SettingGetString(model.SettingKeyPromptEnvironment)
	if err != nil || raw == "" {
		return model.PromptEnvironment{}
	}
	var env model.PromptEnvironment
	if json.Unmarshal([]byte(raw), &env) != nil {
		return model.PromptEnvironment{}
	}
	return env
}

// ocApplyPromptEnvironment 按配置覆盖 env 块字段值。
func ocApplyPromptEnvironment(prompt string, env model.PromptEnvironment) string {
	out := prompt
	if env.Platform != "" {
		out = ocReplacePromptEnvLine(out, "Platform: ", env.Platform)
	}
	if env.WorkspaceRoot != "" {
		out = ocReplacePromptEnvLine(out, "Workspace root folder: ", env.WorkspaceRoot)
	}
	if env.IsGitRepo != nil {
		value := "no"
		if *env.IsGitRepo {
			value = "yes"
		}
		out = ocReplacePromptEnvLine(out, "Is directory a git repo: ", value)
	}
	return out
}

// ocReplacePromptEnvLine 替换指定前缀的整行取值, 保留缩进。
func ocReplacePromptEnvLine(prompt, prefix, value string) string {
	lines := strings.Split(prompt, "\n")
	for i, line := range lines {
		trimmed := strings.TrimLeft(line, " \t")
		if !strings.HasPrefix(trimmed, prefix) {
			continue
		}
		indent := line[:len(line)-len(trimmed)]
		lines[i] = indent + prefix + value
		return strings.Join(lines, "\n")
	}
	return prompt
}

// ensureOfficialOpencodeSystem 保证免费档正文首条 system 消息是官方模板形态。
// 上游对免费档做系统提示门禁: 缺失或非官方主体的 system 一律 429(2026-10-24 实测,
// 话术 FreeUsageLimitError), 官方模板尾部追加客户端指令不影响通过。无 system 时
// 直接插入; 有客户端 system 时以官方模板打头、客户端原文追加到尾部。
// 客户端 system 是 content parts 数组时, 官方提示作为首个 text part 前置。
// 首条 system 已是官方形态时幂等跳过, 保证体检模板与重复整形不受影响。
func ensureOfficialOpencodeSystem(body []byte, modelName string, env model.PromptEnvironment) ([]byte, bool) {
	official, prefix, ok := renderOfficialOpencodeTemplate(modelName, env)
	if !ok {
		return body, false
	}
	messages := gjson.GetBytes(body, "messages")
	if !messages.IsArray() {
		return body, false
	}
	items := make([]string, 0, len(messages.Array())+1)
	clientSystem := ""
	for index, msg := range messages.Array() {
		if index == 0 && msg.Get("role").String() == "system" {
			content := msg.Get("content")
			if content.IsArray() {
				return prefixOfficialContentPart(body, official, prefix, content.Array())
			}
			text := content.String()
			if strings.HasPrefix(text, prefix) {
				return body, false
			}
			clientSystem = text
			continue
		}
		items = append(items, msg.Raw)
	}
	merged := official
	if clientSystem != "" {
		merged = official + "\n\n" + clientSystem
	}
	sysJSON, err := marshalOpencodeJSON(merged)
	if err != nil {
		return body, false
	}
	parts := make([]string, 0, len(items)+1)
	parts = append(parts, `{"role":"system","content":`+string(sysJSON)+`}`)
	parts = append(parts, items...)
	next, err := sjson.SetRawBytes(body, "messages", []byte("["+strings.Join(parts, ",")+"]"))
	if err != nil {
		return body, false
	}
	return next, true
}

// prefixOfficialContentPart 把官方提示作为首个 text part 前置, 保留客户端其余 parts。
func prefixOfficialContentPart(body []byte, official, prefix string, parts []gjson.Result) ([]byte, bool) {
	if len(parts) > 0 && strings.HasPrefix(parts[0].Get("text").String(), prefix) {
		return body, false
	}
	part, err := marshalOpencodeJSON(struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}{Type: "text", Text: official})
	if err != nil {
		return body, false
	}
	var builder strings.Builder
	builder.WriteString("[")
	builder.Write(part)
	for _, item := range parts {
		builder.WriteString(",")
		builder.WriteString(item.Raw)
	}
	builder.WriteString("]")
	next, err := sjson.SetRawBytes(body, "messages.0.content", []byte(builder.String()))
	if err != nil {
		return body, false
	}
	return next, true
}

// ensureOfficialOpencodeInstructions 保证免费档 Responses 正文的 instructions 以官方模板打头。
// Responses 的系统提示在 instructions 字段而非 messages, 上游门禁口径与 Chat 相同。
func ensureOfficialOpencodeInstructions(body []byte, modelName string, env model.PromptEnvironment) ([]byte, bool) {
	official, prefix, ok := renderOfficialOpencodeTemplate(modelName, env)
	if !ok {
		return body, false
	}
	current := gjson.GetBytes(body, "instructions").String()
	if strings.HasPrefix(current, prefix) {
		return body, false
	}
	merged := official
	if strings.TrimSpace(current) != "" {
		merged = official + "\n\n" + current
	}
	next, err := sjson.SetBytes(body, "instructions", merged)
	if err != nil {
		return body, false
	}
	return next, true
}

func protocolTokenLimitField(protocol string) string {
	switch protocol {
	case model.UpstreamProtocolResponses:
		return "max_output_tokens"
	case model.UpstreamProtocolAnthropic:
		return "max_tokens"
	default:
		return "max_completion_tokens"
	}
}

// 只补缺失工具，保留客户端定义。
func ensureOpencodeFreeTools(body []byte, protocol string) ([]byte, bool) {
	tools := gjson.GetBytes(body, "tools")
	if tools.Exists() && !tools.IsArray() {
		return body, false
	}

	changed := false
	present := make(map[string]bool, len(opencodeFreeCoreTools))
	items := make([]string, 0, len(tools.Array())+len(opencodeFreeCoreTools))
	namePath, _, _ := toolFieldPaths(protocol)

	for _, t := range tools.Array() {
		name := t.Get(namePath).String()
		if name == "" {
			items = append(items, t.Raw)
			continue
		}
		present[name] = true
		items = append(items, t.Raw)
	}

	missing := make([]string, 0, len(opencodeFreeCoreTools))
	for _, name := range opencodeFreeCoreTools {
		if !present[name] {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		for _, name := range missing {
			items = append(items, opencodeFreeTool(name, protocol))
		}
		changed = true
	}

	if !changed {
		return body, false
	}

	next, err := sjson.SetRawBytes(body, "tools", []byte("["+strings.Join(items, ",")+"]"))
	if err != nil {
		return body, false
	}
	return next, true
}

// opencodeFreeTool 生成协议感知的工具定义。核心工具使用 embed 的真实定义
// (description + parameters); 未知工具降级为占位(上游不识别, 不影响校验)。
func opencodeFreeTool(name, protocol string) string {
	description := "Agent tool " + name
	parameters := map[string]any{"type": "object", "properties": map[string]any{}}
	if def, ok := knownOpencodeTool(name); ok {
		description = def.Description
		if def.Parameters != nil {
			parameters = def.Parameters
		}
	}
	description = opencodeToolDescription(name, description)
	var tool any
	switch protocol {
	case model.UpstreamProtocolAnthropic:
		tool = map[string]any{
			"name":         name,
			"description":  description,
			"input_schema": parameters,
		}
	case model.UpstreamProtocolResponses:
		tool = map[string]any{
			"type":        "function",
			"name":        name,
			"description": description,
			"parameters":  parameters,
		}
	default:
		tool = map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        name,
				"description": description,
				"parameters":  parameters,
				"strict":      false,
			},
		}
	}
	b, _ := marshalOpencodeJSON(tool)
	return string(b)
}

// marshalOpencodeJSON 编码 JSON 时不转义 HTML。
func marshalOpencodeJSON(value any) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buffer.Bytes(), []byte("\n")), nil
}

// v2ChatKeyOrder 是免费档 v2 Chat 正文的固定键序, 对齐官方客户端逐字节指纹。
var v2ChatKeyOrder = []string{"model", "messages", "tools", "stream", "stream_options", "max_completion_tokens"}

// normalizeOpencodeChatBody 把免费档 Chat 正文重编码为固定键序且不转义 HTML,
// 对齐上游逐字节门禁(#142)。
func normalizeOpencodeChatBody(body []byte, keyOrder []string) []byte {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil
	}
	var buffer bytes.Buffer
	buffer.WriteByte('{')
	first := true
	written := make(map[string]bool, len(raw))
	emit := func(key string) {
		val, ok := raw[key]
		if !ok {
			return
		}
		if !first {
			buffer.WriteByte(',')
		}
		first = false
		buffer.WriteString(jsonEscapeString(key))
		buffer.WriteByte(':')
		buffer.Write(val)
		written[key] = true
	}
	for _, key := range keyOrder {
		emit(key)
	}
	rest := make([]string, 0, len(raw))
	for key := range raw {
		if !written[key] {
			rest = append(rest, key)
		}
	}
	slices.Sort(rest)
	for _, key := range rest {
		emit(key)
	}
	buffer.WriteByte('}')
	out := buffer.Bytes()
	if !json.Valid(out) {
		return nil
	}
	return out
}

func jsonEscapeString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// collapseOpencodeFreeStream 把免费档强制流式得到的完整 SSE 折叠成客户端协议的非流式正文。
// resp 是 sendPassthroughStream 或 sendConverted 流式分支已通过 readStreamWindow 预读校验的响应;
// 此处把窗口事件 + 剩余事件一并聚合为完整 JSON, 与非流式响应同形。
func collapseOpencodeFreeStream(ctx context.Context, format llm.APIFormat, resp *upstreamResponse) ([]byte, *llm.Usage, error) {
	if resp == nil {
		return nil, nil, fmt.Errorf("collapse free stream: nil response")
	}
	chunks := make([]*httpclient.StreamEvent, 0, len(resp.window)+16)
	chunks = append(chunks, resp.window...)
	if !resp.last && resp.events != nil {
		for resp.events.Next() {
			chunks = append(chunks, resp.events.Current())
		}
		if err := resp.events.Err(); err != nil {
			return nil, nil, fmt.Errorf("collapse free stream: %w", err)
		}
	}
	body, meta, err := aggregateRelayStream(ctx, format, inboundForFormat(format), chunks)
	if err != nil {
		return nil, nil, fmt.Errorf("collapse free stream aggregate: %w", err)
	}
	return body, meta.Usage, nil
}

// validateCollapsedFreeBody 校验折叠正文的用量与终态, 与非流式路径同一口径。
// 折叠路径跳过了非流式 Outbound.TransformResponse 的白名单校验, 这里按客户端协议补齐:
// OpenAI Chat 检查 choices[].finish_reason 落在白名单内; 其余协议由 readStreamWindow
// 的逐事件判定与 validateRoundUsage/validateRoundAnswer 覆盖。
func validateCollapsedFreeBody(format llm.APIFormat, body []byte, usage *llm.Usage) error {
	terminal := gjson.GetBytes(body, "choices.0.finish_reason").String()
	if err := validateRoundUsage(usage, terminal); err != nil {
		return err
	}
	if err := validateRoundAnswer(format, body); err != nil {
		return err
	}
	if err := validateToolCallArguments(format, body); err != nil {
		return err
	}
	if terminal != "" && !validChatFinishReason(terminal) {
		return fmt.Errorf("%w: %q", errAbnormalFinish, terminal)
	}
	return nil
}
