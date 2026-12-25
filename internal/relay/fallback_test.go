package relay

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/openai"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
	"github.com/tidwall/gjson"
)

// fakeStream 用固定事件序列构造 streams.Stream, 指针越界后 Next 返回 false。
type fakeStream struct {
	events []*httpclient.StreamEvent
	index  int
}

func (f *fakeStream) Next() bool {
	f.index++
	return f.index <= len(f.events)
}

func (f *fakeStream) Current() *httpclient.StreamEvent {
	if f.index < 1 || f.index > len(f.events) {
		return nil
	}
	return f.events[f.index-1]
}

func (f *fakeStream) Err() error { return nil }

func (f *fakeStream) Close() error { return nil }

func sseEvent(data string) *httpclient.StreamEvent {
	return &httpclient.StreamEvent{Data: []byte(data)}
}

func TestValidateRoundUsage(t *testing.T) {
	if err := validateRoundUsage(nil, ""); err != nil {
		t.Fatalf("usage 缺失不应触发重试: %v", err)
	}
	if err := validateRoundUsage(&llm.Usage{CompletionTokens: 3}, ""); err != nil {
		t.Fatalf("正常用量不应触发重试: %v", err)
	}
	err := validateRoundUsage(&llm.Usage{PromptTokens: 5}, "")
	if !errors.Is(err, errZeroOutput) {
		t.Fatalf("明确上报输出为 0 应返回 errZeroOutput, 得到: %v", err)
	}
	// 合法空输出终态放行交付, 防止脏数据误杀 max_tokens=1 连通性 ping。
	for _, terminal := range []string{"length", "tool_calls", "function_call", "max_tokens", "tool_use"} {
		if err := validateRoundUsage(&llm.Usage{PromptTokens: 5}, terminal); err != nil {
			t.Fatalf("终态 %q 下 output==0 应放行, 得到: %v", terminal, err)
		}
	}
	// 拿不到终态或终态不在白名单内时维持原判定。
	for _, terminal := range []string{"", "stop", "network_error"} {
		if err := validateRoundUsage(&llm.Usage{PromptTokens: 5}, terminal); !errors.Is(err, errZeroOutput) {
			t.Fatalf("终态 %q 下 output==0 应仍判 errZeroOutput, 得到: %v", terminal, err)
		}
	}
}

func TestStreamEventHasContent(t *testing.T) {
	cases := []struct {
		name   string
		format llm.APIFormat
		data   string
		want   bool
	}{
		{"chat 文本增量", llm.APIFormatOpenAIChatCompletion, `{"choices":[{"delta":{"content":"hi"}}]}`, true},
		{"chat 推理增量", llm.APIFormatOpenAIChatCompletion, `{"choices":[{"delta":{"reasoning_content":"think"}}]}`, true},
		{"chat 工具调用", llm.APIFormatOpenAIChatCompletion, `{"choices":[{"delta":{"tool_calls":[{"index":0}]}}]}`, true},
		{"chat 仅 role 帧", llm.APIFormatOpenAIChatCompletion, `{"choices":[{"delta":{"role":"assistant"}}]}`, false},
		{"chat 纯用量帧", llm.APIFormatOpenAIChatCompletion, `{"choices":[],"usage":{"total_tokens":9}}`, false},
		{"anthropic 块开始", llm.APIFormatAnthropicMessage, `{"type":"content_block_start"}`, true},
		{"anthropic 块增量", llm.APIFormatAnthropicMessage, `{"type":"content_block_delta","delta":{"text":"a"}}`, true},
		{"anthropic message_start", llm.APIFormatAnthropicMessage, `{"type":"message_start"}`, false},
		{"anthropic ping", llm.APIFormatAnthropicMessage, `{"type":"ping"}`, false},
		{"responses 文本增量", llm.APIFormatOpenAIResponse, `{"type":"response.output_text.delta","delta":"x"}`, true},
		{"responses item added without item", llm.APIFormatOpenAIResponse, `{"type":"output_item.added","item":{}}`, false},
		{"responses empty message added", llm.APIFormatOpenAIResponse, `{"type":"response.output_item.added","item":{"type":"message","status":"in_progress","content":[]}}`, false},
		{"responses function item added", llm.APIFormatOpenAIResponse, `{"type":"response.output_item.added","item":{"type":"function_call","name":"lookup","arguments":""}}`, false},
		{"responses created", llm.APIFormatOpenAIResponse, `{"type":"response.created"}`, false},
		{"responses output_text done", llm.APIFormatOpenAIResponse, `{"type":"response.output_text.done","text":"answer"}`, true},
		{"responses output_text done empty", llm.APIFormatOpenAIResponse, `{"type":"response.output_text.done","text":""}`, false},
		{"responses reasoning_text done", llm.APIFormatOpenAIResponse, `{"type":"response.reasoning_text.done","text":"think"}`, true},
		{"responses reasoning_summary_text done", llm.APIFormatOpenAIResponse, `{"type":"response.reasoning_summary_text.done","text":"summary"}`, true},
		{"responses refusal done", llm.APIFormatOpenAIResponse, `{"type":"response.refusal.done","refusal":"no"}`, true},
		{"responses function arguments done", llm.APIFormatOpenAIResponse, `{"type":"response.function_call_arguments.done","arguments":"{}"}`, true},
		{"responses function arguments done empty", llm.APIFormatOpenAIResponse, `{"type":"response.function_call_arguments.done","arguments":""}`, false},
		{"responses custom input done", llm.APIFormatOpenAIResponse, `{"type":"response.custom_tool_call_input.done","input":"{}"}`, true},
		{"responses content part done", llm.APIFormatOpenAIResponse, `{"type":"response.content_part.done","part":{"type":"output_text","text":"answer"}}`, true},
		{"responses content part done empty", llm.APIFormatOpenAIResponse, `{"type":"response.content_part.done","part":{"type":"output_text","text":""}}`, false},
		{"responses reasoning summary part done", llm.APIFormatOpenAIResponse, `{"type":"response.reasoning_summary_part.done","part":{"type":"summary_text","text":"summary"}}`, true},
		{"responses bare custom input done", llm.APIFormatOpenAIResponse, `{"type":"custom_tool_call_input.done","input":"{}"}`, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := streamEventHasContent(tc.format, sseEvent(tc.data))
			if got != tc.want {
				t.Fatalf("streamEventHasContent = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestIsTerminalStreamEvent(t *testing.T) {
	if !isTerminalStreamEvent(llm.APIFormatOpenAIChatCompletion, sseEvent("[DONE]")) {
		t.Fatal("chat [DONE] 应识别为终止")
	}
	if isTerminalStreamEvent(llm.APIFormatOpenAIChatCompletion, sseEvent(`{"choices":[{"delta":{"content":"[DONE]"}}]}`)) {
		t.Fatal("正文中的 [DONE] 不是终止")
	}
	if !isTerminalStreamEvent(llm.APIFormatAnthropicMessage, sseEvent(`{"type":"message_stop"}`)) {
		t.Fatal("anthropic message_stop 应识别为终止")
	}
	for _, typ := range []string{"response.completed", "response.failed", "response.incomplete", "response.cancelled"} {
		if !isTerminalStreamEvent(llm.APIFormatOpenAIResponse, sseEvent(`{"type":"`+typ+`"}`)) {
			t.Fatalf("responses %s 应识别为终止", typ)
		}
	}
	if isTerminalStreamEvent(llm.APIFormatOpenAIResponse, sseEvent(`{"type":"response.output_text.delta","delta":"done"}`)) {
		t.Fatal("responses 增量不是终止")
	}
}

func TestMissingStreamSentinel(t *testing.T) {
	chat := missingStreamSentinel(llm.APIFormatOpenAIChatCompletion)
	if chat == nil || string(chat.Data) != "[DONE]" {
		t.Fatalf("Chat 应只补 [DONE]，得到 %v", chat)
	}
	anthropic := missingStreamSentinel(llm.APIFormatAnthropicMessage)
	if anthropic == nil || anthropic.Type != "message_stop" || gjson.GetBytes(anthropic.Data, "type").String() != "message_stop" {
		t.Fatalf("Anthropic 应只补 message_stop，得到 %v", anthropic)
	}
	if frame := missingStreamSentinel(llm.APIFormatOpenAIResponse); frame != nil {
		t.Fatalf("Responses 不应合成成功事件，得到 %v", frame)
	}
}

func TestReadStreamWindowCommitsAtFirstContent(t *testing.T) {
	stream := &fakeStream{events: []*httpclient.StreamEvent{
		sseEvent(`{"choices":[{"delta":{"role":"assistant"}}]}`),
		sseEvent(`{"created":1,"object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"he"}}]}`),
		sseEvent(`{"created":1,"object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"llo"},"finish_reason":"stop"}]}`),
		sseEvent("[DONE]"),
	}}
	window, ended, terminated, err := readStreamWindow(context.Background(), llm.APIFormatOpenAIChatCompletion, openai.NewInboundTransformer(), stream)
	if err != nil {
		t.Fatalf("有效流不应报错: %v", err)
	}
	if ended || terminated {
		t.Fatal("出现内容信号后窗口应立即关闭且不标记终止")
	}
	if len(window) != 2 {
		t.Fatalf("窗口应包含 role 帧和首个内容帧, 得到 %d 帧", len(window))
	}
	// 剩余事件仍可从原流继续读取。
	if !stream.Next() {
		t.Fatal("内容信号之后的事件应留在原流中继续转发")
	}
}

func TestResponsesWindowWaitsForActualOutput(t *testing.T) {
	start := sseEvent(`{"type":"response.output_item.added","item":{"type":"message","status":"in_progress","content":[]}}`)
	empty := sseEvent(`{"type":"response.output_text.delta","delta":""}`)
	failure := sseEvent(`{"type":"response.failed","response":{"status":"failed","error":{"message":"failed"}}}`)
	inbound := responses.NewInboundTransformer()
	stream := &fakeStream{events: []*httpclient.StreamEvent{start, empty, failure}}
	if window, _, _, err := readStreamWindow(context.Background(), llm.APIFormatOpenAIResponse, inbound, stream); err == nil || len(window) != 0 {
		t.Fatalf("空消息后失败不应提交响应: %v, %v", window, err)
	}
	text := sseEvent(`{"type":"response.output_text.delta","delta":"hello"}`)
	stream = &fakeStream{events: []*httpclient.StreamEvent{start, text}}
	if window, _, _, err := readStreamWindow(context.Background(), llm.APIFormatOpenAIResponse, inbound, stream); err != nil || len(window) != 2 {
		t.Fatalf("应保留前导事件直到首个文本增量: %v, %v", window, err)
	}
}

func TestResponsesWindowAcceptsCompleteToolWithoutDelta(t *testing.T) {
	done := sseEvent(`{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","name":"lookup","arguments":"{}","call_id":"call_1"}}`)
	end := sseEvent(`{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":3,"output_tokens":2,"total_tokens":5}}}`)
	inbound := responses.NewInboundTransformer()
	stream := &fakeStream{events: []*httpclient.StreamEvent{done, end}}
	window, _, _, err := readStreamWindow(context.Background(), llm.APIFormatOpenAIResponse, inbound, stream)
	if err != nil || len(window) != 1 || window[0] != done {
		t.Fatalf("complete tool rejected: %v, %v", window, err)
	}
	empty := &fakeStream{events: []*httpclient.StreamEvent{end}}
	if _, _, _, err := readStreamWindow(context.Background(), llm.APIFormatOpenAIResponse, inbound, empty); !errors.Is(err, errEmptyCompletion) {
		t.Fatalf("empty completion error = %v", err)
	}
}

func TestResponsesCompletedSnapshotNeedsActualOutput(t *testing.T) {
	inbound := responses.NewInboundTransformer()
	for _, tc := range []struct {
		item string
		want bool
	}{
		{`{"type":"function_call","name":"lookup","arguments":"{}","call_id":"call_1"}`, true},
		{`{"type":"message","content":[{"type":"output_text","text":"answer"}]}`, true},
		{`{"type":"message","content":[]}`, false},
		{`{"type":"function_call","name":"lookup","arguments":""}`, false},
	} {
		end := sseEvent(`{"type":"response.completed","response":{"status":"completed","output":[` + tc.item + `]}}`)
		stream := &fakeStream{events: []*httpclient.StreamEvent{end}}
		window, ended, terminal, err := readStreamWindow(context.Background(), llm.APIFormatOpenAIResponse, inbound, stream)
		if tc.want {
			if err != nil || len(window) != 1 || !ended || !terminal {
				t.Fatalf("终帧有完整输出应放行 %s，得到 %v/%v/%v/%v", tc.item, window, ended, terminal, err)
			}
		} else if !errors.Is(err, errEmptyCompletion) {
			t.Fatalf("终帧缺少有效输出应拒绝 %s，得到 %v", tc.item, err)
		}
	}
}

func TestResponsesCompletedErrorOverridesOutput(t *testing.T) {
	end := sseEvent(`{"type":"response.completed","response":{"status":"completed","error":{"message":"generation failed"},"output":[{"type":"message","content":[{"type":"output_text","text":"partial"}]}]}}`)
	stream := &fakeStream{events: []*httpclient.StreamEvent{end}}
	window, _, _, err := readStreamWindow(context.Background(), llm.APIFormatOpenAIResponse, responses.NewInboundTransformer(), stream)
	var failure *llm.ResponseError
	if len(window) != 0 || !errors.As(err, &failure) || failure.Detail.Message != "generation failed" {
		t.Fatalf("完成事件带错时应保留错误并允许切换，得到 %v，错误 %v", window, err)
	}
	if !errors.Is(streamEventAbnormalFinish(llm.APIFormatOpenAIResponse, end), errAbnormalFinish) {
		t.Fatal("已开始交付时应拦下带错的完成事件")
	}
}

func TestCompletedSnapshotPreservesAggregatedOutput(t *testing.T) {
	body := []byte(`{"output":[{"type":"message","content":[{"type":"output_text","text":"delivered"}]}]}`)
	event := []byte(`{"type":"response.completed","response":{"output":[{"type":"message","content":[{"type":"output_text","text":"snapshot"}]}]}}`)
	got, err := restoreCompletedOutput(body, event)
	if err != nil || string(got) != string(body) {
		t.Fatalf("终帧不得覆盖已聚合的回答，得到 %s，错误 %v", got, err)
	}
}

func TestCollapsedStreamPreservesOutput(t *testing.T) {
	parts := sseEvent(`{"choices":[{"index":0,"delta":{"content":[{"type":"text","text":"hello"},{"type":"text","text":" world"}]}}]}`)
	resp := &upstreamResponse{last: true, window: []*httpclient.StreamEvent{
		parts,
		sseEvent(`{"choices":[{"index":0,"delta":{"content":"!"},"finish_reason":"stop"}]}`),
		sseEvent("[DONE]"),
	}}
	body, _, err := collapseOpencodeFreeStream(context.Background(), llm.APIFormatOpenAIChatCompletion, resp)
	if err != nil || gjson.GetBytes(body, "choices.0.message.content").String() != "hello world!" ||
		!gjson.GetBytes(parts.Data, "choices.0.delta.content").IsArray() {
		t.Fatalf("文本块与字符串应按序聚合并保留原帧，得到 %s，错误 %v", body, err)
	}
	end := sseEvent(`{"type":"response.completed","response":{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"answer"}]}]}}`)
	resp = &upstreamResponse{last: true, window: []*httpclient.StreamEvent{end}}
	body, _, err = collapseOpencodeFreeStream(context.Background(), llm.APIFormatOpenAIResponse, resp)
	if err != nil || gjson.GetBytes(body, "output.0.content.0.text").String() != "answer" {
		t.Fatalf("完成事件应保留正文，得到 %s，错误 %v", body, err)
	}
}

func TestReadStreamWindowRejectsExplicitZeroOutput(t *testing.T) {
	usageChunk := `{"choices":[],"usage":{"prompt_tokens":5,"completion_tokens":0,"total_tokens":5}}`
	stream := &fakeStream{events: []*httpclient.StreamEvent{
		sseEvent(`{"choices":[{"delta":{"role":"assistant"}}]}`),
		sseEvent(usageChunk),
		sseEvent("[DONE]"),
	}}
	_, _, _, err := readStreamWindow(context.Background(), llm.APIFormatOpenAIChatCompletion, openai.NewInboundTransformer(), stream)
	if !errors.Is(err, errZeroOutput) {
		t.Fatalf("明确上报输出为 0 应返回 errZeroOutput, 得到: %v", err)
	}
}

func TestReadStreamWindowDeliversWhenUsageMissing(t *testing.T) {
	stream := &fakeStream{events: []*httpclient.StreamEvent{
		sseEvent(`{"choices":[{"delta":{"role":"assistant"}}]}`),
		sseEvent(`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`),
		sseEvent("[DONE]"),
	}}
	window, ended, terminated, err := readStreamWindow(context.Background(), llm.APIFormatOpenAIChatCompletion, openai.NewInboundTransformer(), stream)
	if err != nil {
		t.Fatalf("未上报用量的空响应不应触发重试: %v", err)
	}
	if !ended || !terminated {
		t.Fatal("流已在窗口内耗尽且收到终止事件")
	}
	if len(window) == 0 {
		t.Fatal("窗口事件应保留以便交付客户端")
	}
	if strings.Contains(string(window[len(window)-1].Data), "novaveil") {
		t.Fatal("交付路径不应混入合成帧")
	}
}
