package relay

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/kingsunb/NovaVeil/internal/op"
	"github.com/kingsunb/NovaVeil/internal/relay/mask"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// maskEngine 进程级脱敏引擎, 内置会话映射表随会话粘合过期回收。
// 开关关闭时 applyRequestMask 跳过正则与还原, 但仍先读取并解析一次配置(见 op.MaskConfigGet)。
var maskEngine = mask.NewEngine(mask.NewSessionStore())

// maskSessionStore 引擎内置会话映射表, 供请求结束后回收映射防止内存泄漏。
var maskSessionStore = maskEngine.SessionStore()

// requestMask 是转发路径的脱敏入口。生产实现是 applyRequestMask;
// 测试可替换, 用来覆盖脱敏失败与 panic 时的定稿和预算释放。
var requestMask = applyRequestMask

// applyRequestMask 对请求体执行脱敏, 返回脱敏后字节、映射表与命中明细。
// 全局开关或分组开关任一关闭时直接原样返回, 映射表为 nil, 命中明细为 nil; 关闭路径仍先读取/解析配置, 仅省去正则与还原开销(文档 01 §二、脱敏 README §八.4)。
// 开关均开但未命中任何敏感信息时同样返回 nil 映射与 nil 明细: 占位符未插入, 响应不会含占位符,
// 还原为 no-op, 调用方据此跳过脱敏标记, 避免对无敏感内容的请求误标"已脱敏"。
// 脱敏异常时返回 error, 调用方须走 fail-closed 拒绝请求, 绝不放行明文(文档 05 §八)。
// 命中明细只属于当前请求这一次 Apply 的结果, 按引擎返回顺序(已按唯一原文去重保序)原样使用(文档 07 §3.1)。
func applyRequestMask(body []byte, sessionKey string, groupMaskEnabled bool) ([]byte, *mask.Mapping, []mask.Match, error) {
	cfg, err := op.MaskConfigGet()
	if err != nil {
		// 配置读取失败按 fail-closed 处理: 若全局开关本就关着则无需阻断, 但无法判定故拒绝。
		return nil, nil, nil, err
	}
	if !cfg.Enabled || !groupMaskEnabled {
		return body, nil, nil, nil // 短路: 任一开关关即跳过, 零正则开销
	}
	terms := make([]mask.CustomTerm, 0, len(cfg.CustomTerms))
	for _, t := range cfg.CustomTerms {
		if v := strings.TrimSpace(t.Value); v != "" {
			terms = append(terms, mask.CustomTerm{Value: v, Category: t.Category, MatchMode: t.MatchMode})
		}
	}
	res, err := maskEngine.Apply(string(body), sessionKey, cfg.BuiltinRuleSwitch, terms)
	if err != nil {
		return nil, nil, nil, err
	}
	// 判定「是否真的脱敏」以命中明细为准, 而非字节是否变化: JSON 请求体经 mapJSONStringValues
	// 重序列化, 即使零命中也可能改变字节(去空格、HTML 转义等), 若按 bytes.Equal 比较会误标
	// 「已脱敏」却无任何命中明细, 并悄悄改写请求体格式(文档 07)。
	// 零命中时原样透传原始字节, 映射表与命中明细均为 nil, 调用方据此跳过脱敏标记与还原器。
	if len(res.Matches) == 0 {
		return body, nil, nil, nil
	}
	return []byte(res.Masked), res.Mapping, res.Matches, nil
}

// 命中明细裁剪上限(文档 07 §3.1 第 5 点硬约束, design §2.3.1)。
// 命中原文是被批准下发的敏感片段, 但必须约束为有界摘要, 避免超大请求体导致
// 命中明细(含原文)随 SSE/落库扩散失控。这些常量作为 relay 层唯一上限来源,
// op 层(错误日志)另有等价常量做 defense-in-depth, 两处数值必须同步。
const (
	maxMaskMatchesPerRequest     = 128       // 单请求命中明细条数上限, 约束 SSE 载荷与 DOM 节点数。
	maxMaskMatchLabelBytes       = 32        // 单条规则 ID 字节上限(内置 ID 最长 14)。
	maxMaskMatchOriginalBytes    = 256       // 单条命中原文字节上限, 足够定位 MAC/USCC/PHONE/EMAIL/密钥片段, 避免整段密文泄漏。
	maxMaskMatchPlaceholderBytes = 64        // 单条占位符字节上限(新格式最长 62)。
	maxMaskMatchesTotalBytes     = 32 * 1024 // 命中明细总字节硬上限。
)

// truncateMaskMatches 把引擎命中明细按条数/字节上限裁剪为状态流的命中明细形状,
// 返回裁剪后的 []MaskMatch 与是否发生截断的布尔标记(文档 07 §3.1 第 5 点、design §2.1.3)。
//
// 决策变更(文档 07): 已批准下发命中原文 original, 连同 label + placeholder 一并透传，
// 但仅透传裁剪后的有界摘要, 超限仅裁剪展示、不改变实际脱敏与还原。
//
// 行为契约:
//   - 空输入返回 (nil, false), 使 RequestState.MaskMatches 在无命中时不进 JSON(omitempty);
//   - 按引擎返回顺序保序遍历; 对每条 label/original/placeholder 分别按 UTF-8 边界截到各自上限;
//   - 累计条数或总字节任一超过上限即停止追加后续并置 truncated=true;
//   - 只读引擎结果, 不触碰 res.Mapping / masked / StreamRestorer, 与「实际替换/还原」解耦。
func truncateMaskMatches(matches []mask.Match) ([]MaskMatch, bool) {
	if len(matches) == 0 {
		return nil, false
	}
	result := make([]MaskMatch, 0, min(len(matches), maxMaskMatchesPerRequest))
	total := 0
	truncated := false
	for _, m := range matches {
		if len(result) >= maxMaskMatchesPerRequest {
			truncated = true
			break
		}
		label := truncateUTF8Bytes(m.Label, maxMaskMatchLabelBytes)
		original := truncateUTF8Bytes(m.Original, maxMaskMatchOriginalBytes)
		placeholder := truncateUTF8Bytes(m.Placeholder, maxMaskMatchPlaceholderBytes)
		itemBytes := len(label) + len(original) + len(placeholder)
		if total+itemBytes > maxMaskMatchesTotalBytes {
			truncated = true
			break
		}
		result = append(result, MaskMatch{Label: label, Original: original, Placeholder: placeholder})
		total += itemBytes
	}
	return result, truncated
}

// restoreNonStream 对非流式响应体执行占位符还原。
// 合法 JSON 按字符串值还原并自动转义; 非 JSON 回退整段替换。映射表为 nil 时原样返回。
func restoreNonStream(body []byte, mapping *mask.Mapping) []byte {
	if mapping == nil {
		return body
	}
	return mask.RestoreJSONBytes(body, mapping)
}

const (
	maxMaskPendingChannels = 256
	maxMaskTemplateBytes   = 16 * 1024
)

type maskStream struct {
	*mask.StreamRestorer
	tails          map[string]maskTail
	sequenceOffset int64
}

type maskTail struct {
	event httpclient.StreamEvent
	path  string
}

type maskDelta struct {
	path  string
	kind  string
	index int
	part  int
}

func newMaskStream(mapping *mask.Mapping) *maskStream {
	return &maskStream{StreamRestorer: mask.NewStreamRestorer(mapping), tails: make(map[string]maskTail)}
}

func streamEventIndex(value gjson.Result, path string) (int, error) {
	var index int
	if value.Type != gjson.Number {
		return 0, fmt.Errorf("%s must be a non-negative integer", path)
	}
	if err := json.Unmarshal([]byte(value.Raw), &index); err != nil || index < 0 {
		return 0, fmt.Errorf("%s must be a non-negative integer", path)
	}
	return index, nil
}

func chatChoiceIndex(choice gjson.Result, pos, count int) (int, error) {
	value := choice.Get("index")
	if !value.Exists() && count == 1 {
		return 0, nil
	}
	return streamEventIndex(value, fmt.Sprintf("choices[%d].index", pos))
}

func chatMaskDeltas(data []byte) ([]maskDelta, error) {
	var fields []maskDelta
	choices := gjson.GetBytes(data, "choices").Array()
	for i, choice := range choices {
		index, err := chatChoiceIndex(choice, i, len(choices))
		if err != nil {
			return nil, err
		}
		base := "choices." + itoa(i) + ".delta."
		delta := choice.Get("delta")
		for _, kind := range []string{"content", "reasoning_content", "reasoning", "refusal", "function_call.arguments"} {
			if delta.Get(kind).Type == gjson.String {
				fields = append(fields, maskDelta{path: base + kind, kind: kind, index: index})
			}
		}
		if content := delta.Get("content"); content.IsArray() {
			blocks := content.Array()
			for j, block := range blocks {
				kind := block.Get("type").String()
				if kind != "text" && kind != "output_text" {
					continue
				}
				part := j
				if block.Get("index").Exists() {
					part, err = streamEventIndex(block.Get("index"), fmt.Sprintf("choices[%d].delta.content[%d].index", i, j))
					if err != nil {
						return nil, err
					}
				}
				fields = append(fields, maskDelta{base + "content." + itoa(j) + ".text", kind, index, part})
			}
		}
		calls := delta.Get("tool_calls")
		if calls.Type == gjson.Null {
			continue
		}
		if !calls.IsArray() {
			return nil, fmt.Errorf("choices[%d].delta.tool_calls must be an array", i)
		}
		for j, call := range calls.Array() {
			part, err := streamEventIndex(call.Get("index"), fmt.Sprintf("choices[%d].delta.tool_calls[%d].index", i, j))
			if err != nil {
				return nil, err
			}
			path := base + "tool_calls." + itoa(j) + ".function.arguments"
			fields = append(fields, maskDelta{path, "tool_calls", index, part})
		}
	}
	return fields, nil
}

func maskStreamDeltas(data []byte, format llm.APIFormat) ([]maskDelta, error) {
	event := gjson.GetBytes(data, "type").String()
	switch format {
	case llm.APIFormatOpenAIChatCompletion:
		return chatMaskDeltas(data)
	case llm.APIFormatAnthropicMessage:
		base := "delta."
		switch event {
		case "content_block_start":
			base = "content_block."
		case "content_block_delta":
		default:
			return nil, nil
		}
		kind := strings.TrimSuffix(gjson.GetBytes(data, base+"type").String(), "_delta")
		field := kind
		switch kind {
		case "text", "thinking":
		case "input_json":
			field = "partial_json"
		default:
			return nil, nil
		}
		index, err := streamEventIndex(gjson.GetBytes(data, "index"), event+".index")
		if err != nil {
			return nil, err
		}
		return []maskDelta{{path: base + field, kind: kind, index: index}}, nil
	case llm.APIFormatOpenAIResponse:
		partKey := ""
		switch event {
		case "response.output_text.delta", "response.reasoning_text.delta", "response.refusal.delta":
			partKey = "content_index"
		case "response.reasoning_summary_text.delta":
			partKey = "summary_index"
		case "response.function_call_arguments.delta", "response.custom_tool_call_input.delta":
		default:
			return nil, nil
		}
		index, err := streamEventIndex(gjson.GetBytes(data, "output_index"), event+".output_index")
		if err != nil {
			return nil, err
		}
		part := 0
		if partKey != "" {
			part, err = streamEventIndex(gjson.GetBytes(data, partKey), event+"."+partKey)
			if err != nil {
				return nil, err
			}
		}
		return []maskDelta{{"delta", event, index, part}}, nil
	}
	return nil, nil
}

func (f maskDelta) key() string {
	return itoa(f.index) + ":" + f.kind + ":" + itoa(f.part)
}

func (f maskDelta) template(data []byte, format llm.APIFormat) (maskTail, error) {
	root := make(map[string]any)
	copyFields := func(names ...string) {
		for _, name := range names {
			if value := gjson.GetBytes(data, name); value.Exists() {
				root[name] = json.RawMessage(value.Raw)
			}
		}
	}
	var eventType, path string
	switch format {
	case llm.APIFormatOpenAIChatCompletion:
		copyFields("id", "object", "created", "model", "system_fingerprint", "service_tier")
		delta := make(map[string]any)
		path = "choices.0.delta." + f.kind
		switch f.kind {
		case "tool_calls":
			delta["tool_calls"] = []any{map[string]int{"index": f.part}}
			path = "choices.0.delta.tool_calls.0.function.arguments"
		case "text", "output_text":
			delta["content"] = []any{map[string]any{"type": f.kind, "index": f.part}}
			path = "choices.0.delta.content.0.text"
		}
		root["choices"] = []any{map[string]any{"index": f.index, "delta": delta}}
	case llm.APIFormatAnthropicMessage:
		eventType = "content_block_delta"
		root["type"], root["index"] = eventType, f.index
		root["delta"] = map[string]string{"type": f.kind + "_delta"}
		path = "delta." + f.kind
		if f.kind == "input_json" {
			path = "delta.partial_json"
		}
	case llm.APIFormatOpenAIResponse:
		eventType, path = f.kind, "delta"
		root["type"] = eventType
		copyFields("item_id", "output_index", "content_index", "summary_index")
	}
	body, err := json.Marshal(root)
	if err != nil {
		return maskTail{}, err
	}
	if len(body)+len(eventType)+len(path) > maxMaskTemplateBytes {
		return maskTail{}, fmt.Errorf("mask delta template exceeds %d bytes", maxMaskTemplateBytes)
	}
	return maskTail{event: httpclient.StreamEvent{Type: eventType, Data: body}, path: path}, nil
}

func restoreStreamEvent(data []byte, format llm.APIFormat, restorer *maskStream) ([]byte, error) {
	if restorer == nil {
		return data, nil
	}
	fields, err := maskStreamDeltas(data, format)
	if err != nil {
		return nil, err
	}
	if len(fields) == 0 {
		switch format {
		case llm.APIFormatOpenAIResponse:
			switch gjson.GetBytes(data, "type").String() {
			case "response.output_text.done", "response.reasoning_text.done", "response.reasoning_summary_text.done",
				"response.function_call_arguments.done", "response.custom_tool_call_input.done", "response.refusal.done",
				"response.output_item.added", "response.output_item.done",
				"response.content_part.added", "response.content_part.done", "response.reasoning_summary_part.added",
				"response.reasoning_summary_part.done", "response.completed", "response.in_progress", "response.created":
				return mask.RestoreJSONBytes(data, restorer.Mapping()), nil
			}
		case llm.APIFormatAnthropicMessage:
			switch gjson.GetBytes(data, "type").String() {
			case "content_block_start", "message_start":
				return mask.RestoreJSONBytes(data, restorer.Mapping()), nil
			}
		}
		return data, nil
	}
	for _, field := range fields {
		value := gjson.GetBytes(data, field.path)
		if value.Type != gjson.String || value.String() == "" {
			continue
		}
		key := field.key()
		var out []byte
		switch field.kind {
		case "tool_calls", "function_call.arguments", "input_json", "response.function_call_arguments.delta":
			out = restorer.PushChannelJSONString(key, []byte(value.String()))
		default:
			out = restorer.PushChannel(key, []byte(value.String()))
		}
		// 末帧自带增量时就地补尾。
		if format == llm.APIFormatOpenAIChatCompletion && restorer.HasPending(key) {
			choice, _, _ := strings.Cut(field.path, ".delta.")
			if gjson.GetBytes(data, choice+".finish_reason").String() != "" {
				out = append(out, restorer.FlushChannel(key)...)
			}
		}
		if restorer.HasPending(key) {
			if _, exists := restorer.tails[key]; !exists && len(restorer.tails) >= maxMaskPendingChannels {
				return nil, fmt.Errorf("mask pending channels exceed %d", maxMaskPendingChannels)
			}
			template, err := field.template(data, format)
			if err != nil {
				return nil, err
			}
			restorer.tails[key] = template
		} else {
			delete(restorer.tails, key)
		}
		if string(out) != value.String() {
			data, err = sjson.SetBytes(data, field.path, string(out))
			if err != nil {
				return nil, err
			}
		}
	}
	return data, nil
}

func closingMaskChannels(data []byte, format llm.APIFormat) ([]string, error) {
	switch format {
	case llm.APIFormatOpenAIChatCompletion:
		var closing []string
		choices := gjson.GetBytes(data, "choices").Array()
		for i, choice := range choices {
			if choice.Get("finish_reason").String() != "" {
				index, err := chatChoiceIndex(choice, i, len(choices))
				if err != nil {
					return nil, err
				}
				closing = append(closing, itoa(index)+":")
			}
		}
		return closing, nil
	case llm.APIFormatAnthropicMessage:
		switch gjson.GetBytes(data, "type").String() {
		case "content_block_stop":
			index, err := streamEventIndex(gjson.GetBytes(data, "index"), "content_block_stop.index")
			if err != nil {
				return nil, err
			}
			return []string{itoa(index) + ":"}, nil
		case "message_delta":
			if gjson.GetBytes(data, "delta.stop_reason").String() != "" {
				return []string{""}, nil
			}
		}
	case llm.APIFormatOpenAIResponse:
		event := gjson.GetBytes(data, "type").String()
		kind := strings.TrimSuffix(event, ".done")
		switch event {
		case "response.output_item.done", "response.function_call_arguments.done", "response.custom_tool_call_input.done", "response.output_text.done",
			"response.reasoning_text.done", "response.reasoning_summary_text.done", "response.refusal.done":
		case "response.content_part.done", "response.reasoning_summary_part.done":
			kind = "response." + gjson.GetBytes(data, "part.type").String()
			if kind == "response.summary_text" {
				kind = "response.reasoning_summary_text"
			}
		default:
			return nil, nil
		}
		index, err := streamEventIndex(gjson.GetBytes(data, "output_index"), event+".output_index")
		if err != nil {
			return nil, err
		}
		if event == "response.output_item.done" {
			return []string{itoa(index) + ":"}, nil
		}
		f := maskDelta{index: index, kind: kind + ".delta"}
		if kind != "response.function_call_arguments" && kind != "response.custom_tool_call_input" {
			partKey := "content_index"
			if kind == "response.reasoning_summary_text" {
				partKey = "summary_index"
			}
			f.part, err = streamEventIndex(gjson.GetBytes(data, partKey), event+"."+partKey)
			if err != nil {
				return nil, err
			}
		}
		return []string{f.key() + ":"}, nil
	}
	return nil, nil
}

func (s *maskStream) flush(prefixes []string) ([]*httpclient.StreamEvent, error) {
	if len(prefixes) == 0 || len(s.tails) == 0 {
		return nil, nil
	}
	var keys []string
	for key := range s.tails {
		for _, prefix := range prefixes {
			if strings.HasPrefix(key+":", prefix) {
				keys = append(keys, key)
				break
			}
		}
	}
	sort.Strings(keys)
	var frames []*httpclient.StreamEvent
	for _, key := range keys {
		tail := s.tails[key]
		data, err := sjson.SetBytes(tail.event.Data, tail.path, string(s.FlushChannel(key)))
		if err != nil {
			return nil, err
		}
		tail.event.Data = data
		frames = append(frames, &tail.event)
		delete(s.tails, key)
	}
	return frames, nil
}

func (s *maskStream) restore(event *httpclient.StreamEvent, format llm.APIFormat, terminal bool) ([]*httpclient.StreamEvent, error) {
	data, err := restoreStreamEvent(event.Data, format, s)
	if err != nil {
		return nil, err
	}
	var prefixes []string
	if terminal {
		prefixes = []string{""}
	} else if len(s.tails) > 0 {
		prefixes, err = closingMaskChannels(data, format)
		if err != nil {
			return nil, err
		}
	}
	frames, err := s.flush(prefixes)
	if err != nil {
		return nil, err
	}
	current := *event
	current.Data = data
	frames = append(frames, &current)
	if format == llm.APIFormatOpenAIResponse && (len(frames) > 1 || s.sequenceOffset != 0) {
		if seq := gjson.GetBytes(data, "sequence_number"); seq.Exists() {
			var n int64
			if seq.Type != gjson.Number || json.Unmarshal([]byte(seq.Raw), &n) != nil || n < 0 ||
				n > math.MaxInt64-s.sequenceOffset-int64(len(frames)-1) {
				return nil, fmt.Errorf("invalid response sequence_number")
			}
			for i, frame := range frames {
				frame.Data, err = sjson.SetBytes(frame.Data, "sequence_number", n+s.sequenceOffset+int64(i))
				if err != nil {
					return nil, err
				}
			}
		}
		s.sequenceOffset += int64(len(frames) - 1)
	}
	return frames, nil
}

// itoa 轻 int → string, 避免 fmt.Sprintf 开销。
func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var buf [20]byte
	pos := len(buf)
	neg := i < 0
	if neg {
		i = -i
	}
	for i > 0 {
		pos--
		buf[pos] = byte('0' + i%10)
		i /= 10
	}
	if neg {
		pos--
		buf[pos] = '-'
	}
	return string(buf[pos:])
}

// pruneMaskSessions 回收超过 TTL 未访问的脱敏会话映射。
func pruneMaskSessions() {
	maskSessionStore.PruneExpired(time.Now())
}
