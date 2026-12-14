package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/tidwall/gjson"

	"github.com/kingsunb/NovaVeil/internal/model"
	"github.com/kingsunb/NovaVeil/internal/op"
	"github.com/kingsunb/NovaVeil/internal/relay/mask"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
)

// TestMaskRoundtrip_CustomTerms 验证自定义敏感词的脱敏→还原完整往返:
// 请求体中的拦截词被替换为占位符, 还原后恢复原文。
func TestMaskRoundtrip_CustomTerms(t *testing.T) {
	engine := mask.NewEngine(mask.NewSessionStore())
	terms := []mask.CustomTerm{
		{Value: "李四", Category: "人名"},
		{Value: "ProjectAlpha", Category: "项目代号"},
	}
	original := `{"model":"gpt-4","messages":[{"role":"user","content":"让李四检查ProjectAlpha的日志"}]}`

	result, err := engine.Apply(original, "session-1", nil, terms)
	if err != nil {
		t.Fatalf("Apply failed: %v", err)
	}
	// 脱敏后不应包含原文拦截词
	if contains(result.Masked, "李四") {
		t.Errorf("masked body still contains custom term '李四': %s", result.Masked)
	}
	if contains(result.Masked, "ProjectAlpha") {
		t.Errorf("masked body still contains custom term 'ProjectAlpha': %s", result.Masked)
	}
	// 应包含占位符
	if !contains(result.Masked, "{{REDACTED_CUSTOM_SENSITIVE_TEXT_") {
		t.Errorf("masked body should contain TERM placeholder: %s", result.Masked)
	}

	// 非流式还原
	restored := restoreNonStream([]byte(result.Masked), result.Mapping)
	if string(restored) != original {
		t.Errorf("roundtrip mismatch:\n  original:  %s\n  restored:  %s", original, restored)
	}
}

// TestMaskRoundtrip_BuiltinRules 验证内置规则(手机号)的脱敏→还原往返。
func TestMaskRoundtrip_BuiltinRules(t *testing.T) {
	engine := mask.NewEngine(mask.NewSessionStore())
	enabled := map[string]bool{"PHONE": true}
	original := `{"content":"联系电话 13800138000 请回拨"}`

	result, err := engine.Apply(original, "s1", enabled, nil)
	if err != nil {
		t.Fatalf("Apply failed: %v", err)
	}
	if contains(result.Masked, "13800138000") {
		t.Errorf("masked body still contains phone number: %s", result.Masked)
	}
	restored := restoreNonStream([]byte(result.Masked), result.Mapping)
	if string(restored) != original {
		t.Errorf("roundtrip mismatch:\n  original:  %s\n  restored:  %s", original, restored)
	}
}

// TestRestoreNonStream_JSONEscapesSpecialCharacters 验证还原原文含引号/反斜杠/换行时仍保持合法 JSON。
func TestRestoreNonStream_JSONEscapesSpecialCharacters(t *testing.T) {
	engine := mask.NewEngine(mask.NewSessionStore())
	originalValue := "he said \"hi\"\\path\n"
	original, err := json.Marshal(map[string]string{"content": originalValue})
	if err != nil {
		t.Fatalf("marshal original: %v", err)
	}
	terms := []mask.CustomTerm{{Value: originalValue, Category: "人名"}}

	result, err := engine.Apply(string(original), "s-json-escape", nil, terms)
	if err != nil {
		t.Fatalf("Apply failed: %v", err)
	}
	if !strings.Contains(result.Masked, "{{REDACTED_CUSTOM_SENSITIVE_TEXT_") {
		t.Fatalf("masked body should contain TERM placeholder: %s", result.Masked)
	}

	restored := restoreNonStream([]byte(result.Masked), result.Mapping)
	if !json.Valid(restored) {
		t.Fatalf("restored body must remain valid JSON: %s", restored)
	}
	var decoded map[string]string
	if err := json.Unmarshal(restored, &decoded); err != nil {
		t.Fatalf("unmarshal restored body: %v", err)
	}
	if decoded["content"] != originalValue {
		t.Fatalf("restored content = %q, want %q", decoded["content"], originalValue)
	}
}

// TestRestoreNonStream_NilMapping 验证映射表为 nil 时原样返回(默认关闭零开销)。
func TestRestoreNonStream_NilMapping(t *testing.T) {
	body := []byte(`{"content":"hello 13800138000"}`)
	out := restoreNonStream(body, nil)
	if string(out) != string(body) {
		t.Errorf("nil mapping should be no-op, got: %s", out)
	}
}

// TestRestoreStreamEvent_NilMapping 验证流式还原映射表为 nil 时原样返回。
func TestRestoreStreamEvent_NilMapping(t *testing.T) {
	data := []byte(`{"choices":[{"delta":{"content":"hello"}}]}`)
	out, err := restoreStreamEvent(data, llm.APIFormatOpenAIChatCompletion, nil)
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != string(data) {
		t.Errorf("nil mapping should be no-op, got: %s", out)
	}
}

// TestRestoreStreamEvent_OpenAI 验证 OpenAI Chat SSE 事件的占位符还原。
func TestRestoreStreamEvent_OpenAI(t *testing.T) {
	engine := mask.NewEngine(mask.NewSessionStore())
	terms := []mask.CustomTerm{{Value: "张三", Category: "人名"}}

	// 先脱敏一段文本拿到映射表与占位符
	result, err := engine.Apply("张三", "s1", nil, terms)
	if err != nil {
		t.Fatalf("Apply failed: %v", err)
	}
	mapping := result.Mapping
	placeholder := extractPlaceholder(result.Masked)
	if placeholder == "" {
		t.Fatalf("expected a placeholder in masked text: %s", result.Masked)
	}

	// 模拟上游返回的 SSE 事件(含占位符)
	data := []byte(`{"choices":[{"delta":{"content":"建议 ` + placeholder + ` 核对"}}]}`)
	restorer := newMaskStream(mapping)
	out, err := restoreStreamEvent(data, llm.APIFormatOpenAIChatCompletion, restorer)
	if err != nil {
		t.Fatal(err)
	}
	if !contains(string(out), "张三") {
		t.Errorf("restored event should contain original '张三': %s", out)
	}
	if contains(string(out), placeholder) {
		t.Errorf("restored event should not contain placeholder: %s", out)
	}
}

// TestRestoreStreamEvent_Anthropic 验证 Anthropic SSE 事件的占位符还原。
func TestRestoreStreamEvent_Anthropic(t *testing.T) {
	engine := mask.NewEngine(mask.NewSessionStore())
	terms := []mask.CustomTerm{{Value: "王五", Category: "人名"}}

	result, err := engine.Apply("王五", "s1", nil, terms)
	if err != nil {
		t.Fatalf("Apply failed: %v", err)
	}
	mapping := result.Mapping
	placeholder := extractPlaceholder(result.Masked)

	data := []byte(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"联系` + placeholder + `确认"}}`)
	restorer := newMaskStream(mapping)
	out, err := restoreStreamEvent(data, llm.APIFormatAnthropicMessage, restorer)
	if err != nil {
		t.Fatal(err)
	}
	if !contains(string(out), "王五") {
		t.Errorf("restored Anthropic event should contain '王五': %s", out)
	}
}

func TestRestoreStreamEvent_AnthropicToolArguments(t *testing.T) {
	mapping := mask.NewSessionStore().GetOrCreate("")
	original := `phrase "quoted" and \\path`
	placeholder := mapping.Recall(original, "TERM")
	cut := len(placeholder) / 2
	restorer := newMaskStream(mapping)
	var joined strings.Builder
	for _, part := range []string{`{"value":"` + placeholder[:cut], placeholder[cut:] + `"}`} {
		data := []byte(fmt.Sprintf(`{"type":"content_block_delta","index":5,"delta":{"type":"input_json_delta","partial_json":%q}}`, part))
		out, err := restoreStreamEvent(data, llm.APIFormatAnthropicMessage, restorer)
		if err != nil {
			t.Fatal(err)
		}
		joined.WriteString(gjson.GetBytes(out, "delta.partial_json").String())
	}
	arguments := joined.String()
	if !json.Valid([]byte(arguments)) {
		t.Fatalf("restored Anthropic tool arguments must be valid JSON: %s", arguments)
	}
	var decoded struct {
		Value string `json:"value"`
	}
	if err := json.Unmarshal([]byte(arguments), &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Value != original {
		t.Fatalf("restored value = %q, want %q", decoded.Value, original)
	}
}

func TestRestoreStreamEvent_ResponsesChannelsStayIndependent(t *testing.T) {
	mapping := mask.NewSessionStore().GetOrCreate("")
	textPlaceholder := mapping.Recall("回答机密", "TERM")
	argumentOriginal := `secret "quoted" and \\path`
	argumentPlaceholder := mapping.Recall(argumentOriginal, "TERM")
	textCut := len(textPlaceholder) / 2
	argumentCut := len(argumentPlaceholder) / 2
	restorer := newMaskStream(mapping)
	var textOutput, argumentOutput strings.Builder
	frames := []struct {
		kind   string
		output int
		part   int
		chunk  string
		tool   bool
	}{
		{kind: "response.output_text.delta", output: 1, part: 0, chunk: "建议 " + textPlaceholder[:textCut]},
		{kind: "response.function_call_arguments.delta", output: 4, chunk: `{"value":"` + argumentPlaceholder[:argumentCut], tool: true},
		{kind: "response.output_text.delta", output: 1, part: 0, chunk: textPlaceholder[textCut:]},
		{kind: "response.function_call_arguments.delta", output: 4, chunk: argumentPlaceholder[argumentCut:] + `"}`, tool: true},
	}
	for _, frame := range frames {
		var data []byte
		if frame.tool {
			data = []byte(fmt.Sprintf(`{"type":%q,"output_index":%d,"delta":%q}`, frame.kind, frame.output, frame.chunk))
		} else {
			data = []byte(fmt.Sprintf(`{"type":%q,"output_index":%d,"content_index":%d,"delta":%q}`, frame.kind, frame.output, frame.part, frame.chunk))
		}
		out, err := restoreStreamEvent(data, llm.APIFormatOpenAIResponse, restorer)
		if err != nil {
			t.Fatal(err)
		}
		if frame.tool {
			argumentOutput.WriteString(gjson.GetBytes(out, "delta").String())
		} else {
			textOutput.WriteString(gjson.GetBytes(out, "delta").String())
		}
	}
	if textOutput.String() != "建议 回答机密" {
		t.Fatalf("text output = %q", textOutput.String())
	}
	arguments := argumentOutput.String()
	if !json.Valid([]byte(arguments)) {
		t.Fatalf("restored Responses tool arguments must be valid JSON: %s", arguments)
	}
	var decoded struct {
		Value string `json:"value"`
	}
	if err := json.Unmarshal([]byte(arguments), &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Value != argumentOriginal {
		t.Fatalf("restored value = %q, want %q", decoded.Value, argumentOriginal)
	}
}

// TestRestoreStreamEvent_NoContentField 验证无文本字段的事件原样返回(如 usage/finish 事件)。
func TestRestoreStreamEvent_NoContentField(t *testing.T) {
	engine := mask.NewEngine(mask.NewSessionStore())
	terms := []mask.CustomTerm{{Value: "赵六", Category: "人名"}}
	result, _ := engine.Apply("赵六", "s1", nil, terms)
	mapping := result.Mapping

	data := []byte(`{"choices":[{"delta":{},"finish_reason":"stop"}]}`)
	restorer := newMaskStream(mapping)
	out, err := restoreStreamEvent(data, llm.APIFormatOpenAIChatCompletion, restorer)
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != string(data) {
		t.Errorf("event without content field should be unchanged: %s", out)
	}
}

func TestRestoreStreamEvent_InterleavedToolIndices(t *testing.T) {
	mapping := mask.NewSessionStore().GetOrCreate("")
	first := mapping.Recall("张三", "TERM")
	second := mapping.Recall("李四", "TERM")
	for _, indices := range [][2]int{{0, 1}, {3, 9}} {
		t.Run(fmt.Sprintf("%d-%d", indices[0], indices[1]), func(t *testing.T) {
			restorer := newMaskStream(mapping)
			fragments := []struct {
				index int
				text  string
			}{
				{indices[0], `{"name":"` + first[:len(first)/2]},
				{indices[1], `{"name":"` + second[:len(second)/2]},
				{indices[1], second[len(second)/2:] + `"}`},
				{indices[0], first[len(first)/2:] + `"}`},
			}
			got := make(map[int]string)
			for _, fragment := range fragments {
				data := []byte(fmt.Sprintf(`{"choices":[{"delta":{"tool_calls":[{"index":%d,"function":{"arguments":%q}}]}}]}`, fragment.index, fragment.text))
				out, err := restoreStreamEvent(data, llm.APIFormatOpenAIChatCompletion, restorer)
				if err != nil {
					t.Fatal(err)
				}
				calls := gjson.GetBytes(out, "choices.0.delta.tool_calls").Array()
				if len(calls) != 1 || int(calls[0].Get("index").Int()) != fragment.index {
					t.Fatalf("tool identity changed: %s", out)
				}
				got[fragment.index] += calls[0].Get("function.arguments").String()
			}
			for index, want := range map[int]string{indices[0]: `{"name":"张三"}`, indices[1]: `{"name":"李四"}`} {
				if got[index] != want {
					t.Fatalf("tool %d arguments = %q, want %q", index, got[index], want)
				}
			}
			if remaining := restorer.PendingChannels(); len(remaining) != 0 {
				t.Fatalf("unexpected pending channels: %v", remaining)
			}
		})
	}
}

func TestRestoreStreamEvent_MixedPendingChannels(t *testing.T) {
	mapping := mask.NewSessionStore().GetOrCreate("")
	placeholder := mapping.Recall("张三", "TERM")
	restorer := newMaskStream(mapping)
	for i, fragment := range []string{placeholder[:len(placeholder)/2], placeholder[len(placeholder)/2:]} {
		data := []byte(fmt.Sprintf(`{"choices":[{"delta":{"content":%q,"reasoning_content":%q,"tool_calls":[{"index":7,"function":{"arguments":%q}}]}}]}`, fragment, fragment, fragment))
		out, err := restoreStreamEvent(data, llm.APIFormatOpenAIChatCompletion, restorer)
		if err != nil {
			t.Fatal(err)
		}
		want := ""
		if i == 1 {
			want = "张三"
		}
		for _, path := range []string{"choices.0.delta.content", "choices.0.delta.reasoning_content", "choices.0.delta.tool_calls.0.function.arguments"} {
			if got := gjson.GetBytes(out, path).String(); got != want {
				t.Fatalf("fragment %d field %s = %q, want %q", i, path, got, want)
			}
		}
	}
}

func TestRestoreStreamEvent_RejectsInvalidToolIndex(t *testing.T) {
	for _, index := range []string{"", `"0"`, "null", "true", "-1", "0.5", "1.0", "1e0", "9223372036854775808"} {
		t.Run(index, func(t *testing.T) {
			field := ""
			if index != "" {
				field = `"index":` + index + ","
			}
			data := []byte(`{"choices":[{"delta":{"tool_calls":[{"index":2,"function":{"arguments":"{{first"}},{` + field + `"function":{"arguments":"{{second"}}]}}]}`)
			restorer := newMaskStream(nil)
			out, err := restoreStreamEvent(data, llm.APIFormatOpenAIChatCompletion, restorer)
			if err == nil || out != nil {
				t.Fatalf("invalid index %q returned data=%s err=%v", index, out, err)
			}
			if !strings.Contains(err.Error(), "tool_calls[1].index") {
				t.Fatalf("error must locate invalid tool index: %v", err)
			}
			if remaining := restorer.PendingChannels(); len(remaining) != 0 {
				t.Fatalf("invalid event changed tool buffers: %v", remaining)
			}
		})
	}
	data := []byte(`{"choices":[{"delta":{"content":"{{pending","tool_calls":[{"function":{"arguments":"bad"}}]}}]}`)
	if _, err := restoreStreamEvent(data, llm.APIFormatOpenAIChatCompletion, newMaskStream(nil)); err == nil {
		t.Fatal("pending content must not bypass tool index validation")
	}
}

func TestForwardMaskedStreamDeliversTailBeforeFinish(t *testing.T) {
	setupFailoverTest(t)
	mapping := mask.NewSessionStore().GetOrCreate("")
	ph := mapping.Recall("机密", "TERM")
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		frames := []string{
			`{"id":"mask-tail","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"answer ` + ph[:5] + `"}}]}`,
			`{"id":"mask-tail","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"` + ph[5:] + ` {{literal"}}]}`,
			`{"id":"mask-tail","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
			"[DONE]",
		}
		if _, err := fmt.Fprint(w, "data: "+strings.Join(frames, "\n\ndata: ")+"\n\n"); err != nil {
			t.Errorf("write stream: %v", err)
		}
	}))
	defer upstream.Close()
	channel := createIntegrationChannel(t, "mask-tail", model.ChannelProviderOpenAI, upstream.URL, "mask-tail-model")
	group := createIntegrationGroup(t, "mask-tail", hardeningGroupConfig(), integrationLeafItem(t, channel, "mask-tail-model"))
	original := requestMask
	requestMask = func(body []byte, _ string, _ bool) ([]byte, *mask.Mapping, []mask.Match, error) {
		return body, mapping, nil, nil
	}
	t.Cleanup(func() { requestMask = original })
	engine, path := newIntegrationEngine(llm.APIFormatOpenAIChatCompletion)
	body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hi"}],"stream":true}`, group.Name)
	id := nextRequestID()
	recorder := postRelayJSON(t, engine, path, body, "", nil)
	var delivered strings.Builder
	finished := false
	for _, frame := range parseSSEFrames(t, recorder.Body.Bytes()) {
		if part := gjson.Get(frame.data, "choices.0.delta.content").String(); part != "" {
			if finished {
				t.Fatal("content after finish")
			}
			delivered.WriteString(part)
		}
		if gjson.Get(frame.data, "choices.0.finish_reason").String() == "stop" {
			finished = true
		}
	}
	if !finished || delivered.String() != "answer 机密 {{literal" {
		t.Fatalf("unexpected stream: %s", recorder.Body.String())
	}
	if got := gjson.Get(ResponseBody(id), "choices.0.message.content").String(); got != delivered.String() {
		t.Fatalf("aggregated=%q delivered=%q", got, delivered.String())
	}
}

func TestForwardMaskedStreamRejectsInvalidToolIndex(t *testing.T) {
	setupFailoverTest(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		frames := []string{
			`{"id":"mask-index","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"ready {{pending"}}]}`,
			`{"id":"mask-index","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"tool_calls":[{"function":{"arguments":"invalid-tool"}}]}}]}`,
			`{"id":"mask-index","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
			"[DONE]",
		}
		if _, err := fmt.Fprint(w, "data: "+strings.Join(frames, "\n\ndata: ")+"\n\n"); err != nil {
			t.Errorf("write upstream stream: %v", err)
		}
	}))
	defer upstream.Close()
	channel := createIntegrationChannel(t, "mask-index", model.ChannelProviderOpenAI, upstream.URL, "mask-index-model")
	group := createIntegrationGroup(t, "mask-index", hardeningGroupConfig(), integrationLeafItem(t, channel, "mask-index-model"))
	mapping := mask.NewSessionStore().GetOrCreate("")
	original := requestMask
	requestMask = func(body []byte, _ string, _ bool) ([]byte, *mask.Mapping, []mask.Match, error) {
		return body, mapping, nil, nil
	}
	t.Cleanup(func() { requestMask = original })
	engine, path := newIntegrationEngine(llm.APIFormatOpenAIChatCompletion)
	body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hi"}],"stream":true}`, group.Name)
	expectedID := nextRequestID()
	recorder := postRelayJSON(t, engine, path, body, "", nil)
	if recorder.Code != http.StatusOK {
		t.Fatalf("committed stream status = %d: %s", recorder.Code, recorder.Body.String())
	}
	frames := parseSSEFrames(t, recorder.Body.Bytes())
	if len(frames) != 1 || gjson.Get(frames[0].data, "choices.0.delta.content").String() != "ready " {
		t.Fatalf("invalid frame and pending flush must be withheld: %+v", frames)
	}
	state := requestStateOf(t, expectedID)
	if state.Status != StatusFailed || !strings.Contains(state.Error, "tool_calls[0].index") {
		t.Fatalf("invalid tool identity must fail stream: %s %q", state.Status, state.Error)
	}
}

func TestFlushStreamRestorerWrapsChannels(t *testing.T) {
	r := newMaskStream(nil)
	data := []byte(`{"id":"test","choices":[{"index":3,"delta":{"content":"text {{a","reasoning_content":"think {{b","reasoning":"{{c","function_call":{"arguments":"{{d"},"tool_calls":[{"index":0,"function":{"arguments":"{{e"}},{"index":7,"function":{"arguments":"{{f"}}]}}]}`)
	if _, err := restoreStreamEvent(data, llm.APIFormatOpenAIChatCompletion, r); err != nil {
		t.Fatal(err)
	}
	finish := &httpclient.StreamEvent{Data: []byte(`{"choices":[{"index":3,"delta":{},"finish_reason":"stop"}]}`)}
	frames, err := r.restore(finish, llm.APIFormatOpenAIChatCompletion, false)
	if err != nil || len(frames) != 7 || !bytes.Equal(frames[6].Data, finish.Data) {
		t.Fatalf("expected six deltas before finish, frames=%d err=%v", len(frames), err)
	}
	want := map[string]string{
		"content": "{{a", "reasoning_content": "{{b", "reasoning": "{{c", "function_call.arguments": "{{d",
		"tool-0": "{{e", "tool-7": "{{f",
	}
	for _, frame := range frames[:6] {
		choice := gjson.GetBytes(frame.Data, "choices.0")
		if choice.Get("index").Int() != 3 || choice.Get("finish_reason").Exists() || gjson.GetBytes(frame.Data, "id").String() != "test" {
			t.Fatalf("bad choice metadata: %s", frame.Data)
		}
		delta := choice.Get("delta")
		if calls := delta.Get("tool_calls").Array(); len(calls) != 0 {
			key := "tool-" + calls[0].Get("index").Raw
			if len(calls) != 1 || want[key] == "" || calls[0].Get("function.arguments").String() != want[key] {
				t.Fatalf("misrouted tool arguments: %s", frame.Data)
			}
			delete(want, key)
			continue
		}
		for key, text := range want {
			if delta.Get(key).String() == text {
				delete(want, key)
			}
		}
	}
	if len(want) != 0 || len(r.PendingChannels()) != 0 {
		t.Fatalf("missing deltas %v, still pending %v", want, r.PendingChannels())
	}
	done, err := r.restore(&httpclient.StreamEvent{Data: []byte("[DONE]")}, llm.APIFormatOpenAIChatCompletion, true)
	if err != nil || len(done) != 1 {
		t.Fatalf("repeated flush: %v, err=%v", done, err)
	}
}

func TestRestoreStreamEvent_InterleavedTextFields(t *testing.T) {
	mapping := mask.NewSessionStore().GetOrCreate("")
	ph := mapping.Recall("机密", "TERM")
	cases := []struct {
		format llm.APIFormat
		frame  string
		path   string
	}{
		{llm.APIFormatOpenAIChatCompletion, `{"choices":[{"index":%d,"delta":{"content":%q}}]}`, "choices.0.delta.content"},
		{llm.APIFormatOpenAIChatCompletion, `{"choices":[{"index":%d,"delta":{"reasoning":%q}}]}`, "choices.0.delta.reasoning"},
		{llm.APIFormatAnthropicMessage, `{"type":"content_block_delta","index":%d,"delta":{"type":"thinking_delta","thinking":%q}}`, "delta.thinking"},
		{llm.APIFormatOpenAIResponse, `{"type":"response.reasoning_summary_text.delta","output_index":1,"summary_index":%d,"delta":%q}`, "delta"},
		{llm.APIFormatOpenAIResponse, `{"type":"response.reasoning_text.delta","output_index":1,"content_index":%d,"delta":%q}`, "delta"},
	}
	for _, tc := range cases {
		r := newMaskStream(mapping)
		for i := range ph {
			for _, index := range []int{1, 11} {
				data := []byte(fmt.Sprintf(tc.frame, index, ph[i:i+1]))
				out, err := restoreStreamEvent(data, tc.format, r)
				if err != nil {
					t.Fatal(err)
				}
				want := ""
				if i == len(ph)-1 {
					want = "机密"
				}
				if got := gjson.GetBytes(out, tc.path).String(); got != want {
					t.Fatalf("input=%s got=%q want=%q", data, got, want)
				}
			}
		}
	}
}

func TestFlushStreamRestorerBeforeBlockStop(t *testing.T) {
	r := newMaskStream(nil)
	push := func(format llm.APIFormat, frame string, terminal bool) []*httpclient.StreamEvent {
		t.Helper()
		events, err := r.restore(&httpclient.StreamEvent{Data: []byte(frame)}, format, terminal)
		if err != nil {
			t.Fatal(err)
		}
		return events
	}
	anthropic := llm.APIFormatAnthropicMessage
	push(anthropic, `{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{{arg"}}`, false)
	push(anthropic, `{"type":"content_block_start","index":3,"content_block":{"type":"text","text":"{{literal"}}`, false)
	frames := push(anthropic, `{"type":"content_block_stop","index":3}`, false)
	if len(frames) != 2 || frames[0].Type != "content_block_delta" || gjson.GetBytes(frames[0].Data, "delta.text").String() != "{{literal" ||
		gjson.GetBytes(frames[0].Data, "index").Int() != 3 {
		t.Fatalf("wrong block flush: %+v", frames)
	}
	frames = push(anthropic, `{"type":"message_stop"}`, true)
	if len(frames) != 2 || gjson.GetBytes(frames[0].Data, "delta.partial_json").String() != "{{arg" ||
		gjson.GetBytes(frames[0].Data, "index").Int() != 2 {
		t.Fatalf("wrong tool flush: %+v", frames)
	}

	r = newMaskStream(nil)
	responses := llm.APIFormatOpenAIResponse
	push(responses, `{"type":"response.output_text.delta","item_id":"item","output_index":4,"content_index":8,"delta":"end {","sequence_number":5}`, false)
	frames = push(responses, `{"type":"response.output_text.done","output_index":4,"content_index":8,"text":"end {","sequence_number":6}`, false)
	if len(frames) != 2 || frames[0].Type != "response.output_text.delta" || gjson.GetBytes(frames[0].Data, "delta").String() != "{" ||
		gjson.GetBytes(frames[0].Data, "item_id").String() != "item" || gjson.GetBytes(frames[0].Data, "content_index").Int() != 8 {
		t.Fatalf("invalid output_text tail: %+v", frames)
	}
	frames = append(frames, push(responses, `{"type":"response.completed","sequence_number":7,"response":{"status":"completed"}}`, true)...)
	for i, frame := range frames {
		if gjson.GetBytes(frame.Data, "sequence_number").Int() != int64(6+i) {
			t.Fatalf("unexpected event sequence: %s", frame.Data)
		}
	}
}

func TestRestoreStreamEvent_FinishWithContent(t *testing.T) {
	r := newMaskStream(nil)
	data := []byte(`{"choices":[{"index":0,"delta":{"content":"last {"},"finish_reason":"stop"}]}`)
	events, err := r.restore(&httpclient.StreamEvent{Data: data}, llm.APIFormatOpenAIChatCompletion, false)
	if err != nil || len(events) != 1 || gjson.GetBytes(events[0].Data, "choices.0.delta.content").String() != "last {" {
		t.Fatalf("finish reordered content: %v err=%v", events, err)
	}
}

func TestRestoreStreamEvent_ResponsesArgumentSnapshotsMatchDeltas(t *testing.T) {
	original := "值\"\\\n\x00\x0b"
	mapping := mask.NewSessionStore().GetOrCreate("")
	ph := mapping.Recall(original, "TERM")
	args := `{"value":"` + ph + `"}`
	r := newMaskStream(mapping)
	format := llm.APIFormatOpenAIResponse
	var joined strings.Builder
	for _, part := range []string{args[:15], args[15:]} {
		data := []byte(fmt.Sprintf(`{"type":"response.function_call_arguments.delta","output_index":3,"delta":%q}`, part))
		out, err := restoreStreamEvent(data, format, r)
		if err != nil {
			t.Fatal(err)
		}
		joined.WriteString(gjson.GetBytes(out, "delta").String())
	}
	var decoded map[string]string
	if err := json.Unmarshal([]byte(joined.String()), &decoded); err != nil || decoded["value"] != original {
		t.Fatalf("invalid tool input %q: %v", joined.String(), err)
	}
	for _, tc := range []struct{ frame, path string }{
		{`{"type":"response.function_call_arguments.done","output_index":3,"arguments":%q}`, "arguments"},
		{`{"type":"response.output_item.done","output_index":3,"item":{"type":"function_call","arguments":%q}}`, "item.arguments"},
		{`{"type":"response.completed","response":{"output":[{"type":"function_call","arguments":%q}]}}`, "response.output.0.arguments"},
	} {
		out, err := restoreStreamEvent([]byte(fmt.Sprintf(tc.frame, args)), format, r)
		if err != nil || gjson.GetBytes(out, tc.path).String() != joined.String() {
			t.Fatalf("snapshot differs: %s err=%v", out, err)
		}
	}
}

func TestRestoreStreamEvent_PendingLimits(t *testing.T) {
	r := newMaskStream(nil)
	push := func(index int, text string) error {
		data := []byte(fmt.Sprintf(`{"choices":[{"index":%d,"delta":{"content":%q}}]}`, index, text))
		_, err := restoreStreamEvent(data, llm.APIFormatOpenAIChatCompletion, r)
		return err
	}
	for i := range maxMaskPendingChannels {
		if err := push(i, "{{"); err != nil {
			t.Fatal(err)
		}
	}
	if err := push(0, "literal"); err != nil {
		t.Fatal(err)
	}
	if err := push(0, "}}"); err != nil {
		t.Fatal(err)
	}
	if err := push(maxMaskPendingChannels, "{"); err != nil {
		t.Fatal(err)
	}
	if err := push(maxMaskPendingChannels+1, "{"); err == nil {
		t.Fatal("accepted too many pending channels")
	}

	data := []byte(fmt.Sprintf(`{"id":%q,"choices":[{"delta":{"content":"{"}}]}`, strings.Repeat("a", maxMaskTemplateBytes)))
	if out, err := restoreStreamEvent(data, llm.APIFormatOpenAIChatCompletion, newMaskStream(nil)); err == nil || out != nil {
		t.Fatal("accepted oversized delta template")
	}
}

func TestRestoreStreamEvent_RejectsInvalidBlockIndex(t *testing.T) {
	for _, tc := range []struct {
		format llm.APIFormat
		frame  string
	}{
		{llm.APIFormatAnthropicMessage, `{"type":"content_block_delta","delta":{"type":"input_json_delta","partial_json":"{{x"}}`},
		{llm.APIFormatOpenAIResponse, `{"type":"response.function_call_arguments.delta","output_index":-1,"delta":"{{x"}`},
		{llm.APIFormatOpenAIResponse, `{"type":"response.output_text.delta","output_index":0,"content_index":0.5,"delta":"{{x"}`},
		{llm.APIFormatOpenAIChatCompletion, `{"choices":[{"index":0,"delta":{"content":"{{x"}},{"delta":{"content":"{{x"}}]}`},
	} {
		r := newMaskStream(nil)
		if out, err := restoreStreamEvent([]byte(tc.frame), tc.format, r); err == nil || out != nil || len(r.PendingChannels()) != 0 {
			t.Fatalf("invalid frame accepted: %s", tc.frame)
		}
	}
}

// TestMaskSessionConsistency 验证同一会话内同一拦截词映射为同一占位符(多轮一致性)。
func TestMaskSessionConsistency(t *testing.T) {
	engine := mask.NewEngine(mask.NewSessionStore())
	terms := []mask.CustomTerm{{Value: "李四", Category: "人名"}}

	r1, _ := engine.Apply("告诉李四", "session-42", nil, terms)
	r2, _ := engine.Apply("回复李四", "session-42", nil, terms)

	p1 := extractPlaceholder(r1.Masked)
	p2 := extractPlaceholder(r2.Masked)
	if p1 == "" || p2 == "" {
		t.Fatalf("expected placeholders, got p1=%q p2=%q", p1, p2)
	}
	if p1 != p2 {
		t.Errorf("same term in same session should map to same placeholder: %q vs %q", p1, p2)
	}
}

// TestMaskDisabled_NoTerms 验证无自定义词且无启用规则时原样返回。
func TestMaskDisabled_NoTerms(t *testing.T) {
	engine := mask.NewEngine(mask.NewSessionStore())
	original := "hello world 13800138000"
	result, err := engine.Apply(original, "s1", nil, nil)
	if err != nil {
		t.Fatalf("Apply failed: %v", err)
	}
	if result.Masked != original {
		t.Errorf("with no rules and no terms, body should be unchanged: %s", result.Masked)
	}
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (indexOf(s, sub) >= 0)
}

func indexOf(s, sub string) int {
	for i := 0; i <= len(s)-len(sub); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

func extractPlaceholder(s string) string {
	return mask.PlaceholderRe.FindString(s)
}

// TestApplyRequestMaskContract 验证 applyRequestMask 的映射表返回契约:
//   - 无敏感信息命中 → nil 映射(不误标"已脱敏");
//   - 命中敏感信息   → 非 nil 映射 + 还原往返恢复原文;
//   - 分组开关关闭   → nil 映射(零开销短路)。
//
// 复用 failover 集成测试的 setupFailoverTest(integrationOnce) 初始化共享 DB,
// 不另开临时数据库: 避免替换全局 DB 后关闭导致后续集成测试 "database is closed",
// 也避免 SQLite mmap 地址空间泄漏触发 SQLITE_CANTOPEN。
func TestApplyRequestMaskContract(t *testing.T) {
	setupFailoverTest(t)
	if err := op.InitCache(); err != nil {
		t.Fatalf("InitCache: %v", err)
	}
	baseline, err := op.MaskConfigRead(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	next := baseline
	next.MaskConfig = model.MaskConfig{
		Enabled:           true,
		BuiltinRuleSwitch: map[string]bool{},
		CustomTerms:       []model.MaskConfigTerm{{Value: "机密项目", Category: "项目代号"}},
	}
	saved, err := op.MaskConfigSet(t.Context(), next)
	if err != nil {
		t.Fatalf("MaskConfigSet: %v", err)
	}
	t.Cleanup(func() {
		baseline.Revision = saved.Revision
		if _, err := op.MaskConfigSet(context.Background(), baseline); err != nil {
			t.Errorf("restore mask config: %v", err)
		}
	})

	t.Run("no match returns nil mapping", func(t *testing.T) {
		body := []byte(`{"model":"gpt-4","messages":[{"role":"user","content":"今天天气真好"}]}`)
		masked, mapping, matches, err := applyRequestMask(body, "sess-no-match", true)
		if err != nil {
			t.Fatalf("applyRequestMask: %v", err)
		}
		if mapping != nil {
			t.Errorf("无敏感信息命中时映射表应为 nil, 避免 Masked 误标; got non-nil mapping, masked=%s", masked)
		}
		if !bytes.Equal(masked, body) {
			t.Errorf("无命中时请求体应原样返回, got: %s", masked)
		}
		if matches != nil {
			t.Errorf("无命中时命中明细应为 nil, got: %v", matches)
		}
	})

	t.Run("zero-hit non-compact JSON returns original bytes and nil mapping", func(t *testing.T) {
		// 修复回归: JSON 请求体即使零命中, mapJSONStringValues 重序列化也会改变字节
		// (去空格、HTML 转义), 旧实现按 bytes.Equal 判定会误标「已脱敏」且命中明细为空,
		// 并悄悄改写请求体格式。
		for i, raw := range []string{
			`{"model": "gpt-4", "messages": [{"role": "user", "content": "今天天气真好"}]}`,
			`{"content":"<tag> & 今天天气真好"}`,
		} {
			body := []byte(raw)
			masked, mapping, matches, err := applyRequestMask(body, fmt.Sprintf("sess-zero-hit-json-%d", i), true)
			if err != nil {
				t.Fatalf("case %d applyRequestMask: %v", i, err)
			}
			if mapping != nil {
				t.Errorf("case %d 零命中 JSON 不应返回映射表(避免误标已脱敏), masked=%s", i, masked)
			}
			if !bytes.Equal(masked, body) {
				t.Errorf("case %d 零命中 JSON 应原样返回原始字节, got:\n  in : %s\n  out: %s", i, body, masked)
			}
			if matches != nil {
				t.Errorf("case %d 零命中 JSON 命中明细应为 nil, got: %v", i, matches)
			}
		}
	})

	t.Run("hit returns non-nil mapping", func(t *testing.T) {
		body := []byte(`{"model":"gpt-4","messages":[{"role":"user","content":"请检查机密项目的进度"}]}`)
		masked, mapping, matches, err := applyRequestMask(body, "sess-hit", true)
		if err != nil {
			t.Fatalf("applyRequestMask: %v", err)
		}
		if mapping == nil {
			t.Fatalf("命中敏感信息时映射表应非 nil, masked=%s", masked)
		}
		if bytes.Equal(masked, body) {
			t.Errorf("命中时请求体应被替换, 不应与原文相同")
		}
		if len(matches) == 0 {
			t.Errorf("命中时命中明细应非空")
		}
		restored := restoreNonStream(masked, mapping)
		if !bytes.Equal(restored, body) {
			t.Errorf("还原后应恢复原文, got: %s", restored)
		}
	})

	t.Run("group switch off returns nil mapping", func(t *testing.T) {
		body := []byte(`{"content":"请检查机密项目的进度"}`)
		_, mapping, matches, err := applyRequestMask(body, "sess-group-off", false)
		if err != nil {
			t.Fatalf("applyRequestMask: %v", err)
		}
		if mapping != nil {
			t.Errorf("分组开关关闭时映射表应为 nil")
		}
		if matches != nil {
			t.Errorf("分组开关关闭时命中明细应为 nil")
		}
	})
}

// TestTruncateMaskMatches 验证命中明细裁剪纯函数(文档 07 §3.1 第 5 点、design §2.1.3):
//   - 空输入返回 (nil, false);
//   - 正常命中原样透传且 truncated=false、保序;
//   - 条数超 128 截断并置 true;
//   - 单字段字节超上限按 UTF-8 边界截断, 无残缺多字节字符;
//   - 总字节超 32KB 截断。
func TestTruncateMaskMatches(t *testing.T) {
	t.Run("empty input returns nil and false", func(t *testing.T) {
		for name, in := range map[string][]mask.Match{
			"nil":   nil,
			"empty": {},
		} {
			got, truncated := truncateMaskMatches(in)
			if got != nil || truncated {
				t.Fatalf("%s 输入应返回 (nil,false), got (%v, %v)", name, got, truncated)
			}
		}
	})

	t.Run("normal matches passed through untruncated in order", func(t *testing.T) {
		in := []mask.Match{
			{Label: "PHONE", Original: "13800138000", Placeholder: "{{PHONE_abcd12}}"},
			{Label: "EMAIL", Original: "a@example.com", Placeholder: "{{EMAIL_ef3456}}"},
			{Label: "TERM", Original: "内部代号A", Placeholder: "{{REDACTED_CUSTOM_SENSITIVE_TEXT_qw3rty}}"},
		}
		got, truncated := truncateMaskMatches(in)
		if truncated {
			t.Fatalf("未超限输入不应置 truncated=true")
		}
		if len(got) != len(in) {
			t.Fatalf("输出条数 = %d, want %d", len(got), len(in))
		}
		for i := range in {
			if got[i].Label != in[i].Label || got[i].Original != in[i].Original || got[i].Placeholder != in[i].Placeholder {
				t.Fatalf("第 %d 条未透传保序: got %+v, want %+v", i, got[i], in[i])
			}
		}
	})

	t.Run("more than 128 matches truncated", func(t *testing.T) {
		in := make([]mask.Match, maxMaskMatchesPerRequest+1)
		for i := range in {
			in[i] = mask.Match{Label: "PHONE", Original: "13800138000", Placeholder: "{{PHONE_x}}"}
		}
		got, truncated := truncateMaskMatches(in)
		if !truncated {
			t.Fatalf("%d 条应置 truncated=true", maxMaskMatchesPerRequest+1)
		}
		if len(got) != maxMaskMatchesPerRequest {
			t.Fatalf("条数超限应截到 %d, got %d", maxMaskMatchesPerRequest, len(got))
		}
	})

	t.Run("field bytes truncated at UTF-8 boundary without broken rune", func(t *testing.T) {
		longLabel := strings.Repeat("中", 20)        // 60 字节, 超 32 字节上限, 边界落在多字节字符内。
		longOriginal := strings.Repeat("o", 300)    // 超 256 字节上限。
		longPlaceholder := strings.Repeat("p", 100) // 超 64 字节上限。
		got, truncated := truncateMaskMatches([]mask.Match{{Label: longLabel, Original: longOriginal, Placeholder: longPlaceholder}})
		// 字段级截断不置整体截断标记; truncated 仅由条数/总字节超限触发(design §2.1.3 活动图)。
		if truncated {
			t.Fatalf("单条字段截断不应置整体 truncated=true")
		}
		if len(got) != 1 {
			t.Fatalf("应保留 1 条, got %d", len(got))
		}
		if got[0].Label != strings.Repeat("中", 10) {
			t.Fatalf("label = %q, want 10 个完整\"中\"", got[0].Label)
		}
		if !utf8.ValidString(got[0].Label) {
			t.Fatalf("label 截断破坏 UTF-8: %q", got[0].Label)
		}
		if len(got[0].Label) > maxMaskMatchLabelBytes {
			t.Fatalf("label 未截断: %d bytes", len(got[0].Label))
		}
		if len(got[0].Original) != maxMaskMatchOriginalBytes || !utf8.ValidString(got[0].Original) {
			t.Fatalf("original 截断异常: len=%d want=%d", len(got[0].Original), maxMaskMatchOriginalBytes)
		}
		if len(got[0].Placeholder) != maxMaskMatchPlaceholderBytes {
			t.Fatalf("placeholder 未截断: %d bytes", len(got[0].Placeholder))
		}
	})

	t.Run("total bytes exceed 32KB truncated before count limit", func(t *testing.T) {
		// 每条 itemBytes = 32(label) + 256(original) + 64(placeholder) = 352 字节,
		// 在条数上限 128 之前即因总字节超 32KB 中断。
		label := strings.Repeat("l", maxMaskMatchLabelBytes)
		original := strings.Repeat("o", maxMaskMatchOriginalBytes)
		placeholder := strings.Repeat("p", maxMaskMatchPlaceholderBytes)
		in := make([]mask.Match, maxMaskMatchesPerRequest)
		for i := range in {
			in[i] = mask.Match{Label: label, Original: original, Placeholder: placeholder}
		}
		got, truncated := truncateMaskMatches(in)
		if !truncated {
			t.Fatal("总字节超 32KB 应置 truncated=true")
		}
		if len(got) >= maxMaskMatchesPerRequest {
			t.Fatalf("应在条数上限之前因总字节截断, 实际条数 %d", len(got))
		}
		total := 0
		for _, m := range got {
			total += len(m.Label) + len(m.Original) + len(m.Placeholder)
		}
		if total > maxMaskMatchesTotalBytes {
			t.Fatalf("裁剪后总字节 %d 仍超上限 %d", total, maxMaskMatchesTotalBytes)
		}
	})
}
