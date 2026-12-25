package relay

// Responses 空完成与窗口诊断回归测试。

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/kingsunb/NovaVeil/internal/model"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
)

func TestReadStreamWindowCommitsOnResponsesDoneEvents(t *testing.T) {
	inbound := responses.NewInboundTransformer()
	cases := []struct {
		name        string
		contentDone string
	}{
		{"文本完成事件", `{"type":"response.output_text.done","item_id":"msg_1","output_index":0,"content_index":0,"text":"final answer"}`},
		{"推理完成事件", `{"type":"response.reasoning_text.done","item_id":"rs_1","output_index":0,"content_index":0,"text":"think"}`},
		{"推理摘要完成事件", `{"type":"response.reasoning_summary_part.done","item_id":"rs_1","output_index":0,"summary_index":0,"part":{"type":"summary_text","text":"summary"}}`},
		{"拒答完成事件", `{"type":"response.refusal.done","item_id":"msg_1","output_index":0,"content_index":0,"refusal":"cannot comply"}`},
		{"函数参数完成事件", `{"type":"response.function_call_arguments.done","item_id":"fc_1","output_index":0,"arguments":"{\"q\":\"x\"}"}`},
		{"自定义工具输入完成事件", `{"type":"response.custom_tool_call_input.done","item_id":"ctc_1","output_index":0,"input":"{\"q\":1}"}`},
		{"内容分部完成事件", `{"type":"response.content_part.done","item_id":"msg_1","output_index":0,"content_index":0,"part":{"type":"output_text","text":"answer"}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			events := []*httpclient.StreamEvent{
				sseEvent(`{"type":"response.created","response":{"status":"in_progress"}}`),
				sseEvent(`{"type":"response.output_item.added","output_index":0,"item":{"type":"message","status":"in_progress","content":[]}}`),
				sseEvent(tc.contentDone),
				sseEvent(`{"type":"response.completed","response":{"status":"completed","output":[]}}`),
			}
			stream := &fakeStream{events: events}
			window, ended, terminated, err := readStreamWindow(context.Background(), llm.APIFormatOpenAIResponse, inbound, stream)
			if err != nil {
				t.Fatalf("完成事件承载输出不应报错: %v", err)
			}
			if ended || terminated {
				t.Fatal("完成事件承载输出应在该事件提交而非等待终止")
			}
			if len(window) != 3 || window[2] != events[2] {
				t.Fatalf("窗口应止于承载输出的完成事件, 得到 %d 帧", len(window))
			}
		})
	}
}

func TestStreamWindowDiagnosticsAndClassification(t *testing.T) {
	events := []*httpclient.StreamEvent{
		sseEvent(`{"type":"response.created","response":{"status":"in_progress"}}`),
		sseEvent(`{"type":"response.output_item.added","item":{"type":"reasoning","summary":[]}}`),
		sseEvent(`{"type":"response.output_item.added","item":{"type":"custom_tool_call","name":"lookup","input":""}}`),
		sseEvent(`{"type":"response.output_item.added","item":{"type":"reasoning","summary":[]}}`),
		sseEvent(`{"type":"response.completed","response":{"status":"completed","output":[{"type":"reasoning","summary":[]},{"type":"message","content":[]}],"usage":{"input_tokens":123,"output_tokens":45,"total_tokens":168}}}`),
	}
	stream := &fakeStream{events: events}
	window, ended, terminated, err := readStreamWindow(context.Background(), llm.APIFormatOpenAIResponse, responses.NewInboundTransformer(), stream)
	if !errors.Is(err, errEmptyCompletion) || errors.Is(err, errStreamEarlyEof) {
		t.Fatalf("应返回 errEmptyCompletion 而非提前 EOF, 得到 %v", err)
	}
	if window != nil || ended || terminated {
		t.Fatalf("空完成不得产生可提交窗口: %v/%v/%v", window, ended, terminated)
	}
	if ClassifyError(err) != ErrClassEmptyCompletion || classifyRound(err, context.Background(), context.Background()) != ErrClassEmptyCompletion {
		t.Fatalf("空完成分类不符: %s/%s", ClassifyError(err), classifyRound(err, context.Background(), context.Background()))
	}
	var carrier *streamWindowError
	if !errors.As(err, &carrier) {
		t.Fatalf("窗口错误应携带诊断载体, 得到 %T", err)
	}
	diagnostics := carrier.Diagnostics
	wantEvents := []string{"response.created", "response.output_item.added", "response.output_item.added", "response.output_item.added", "response.completed"}
	if !slices.Equal(diagnostics.EventTypes, wantEvents) || diagnostics.EventTypesTruncated {
		t.Fatalf("事件类型序列不符: %v truncated=%v", diagnostics.EventTypes, diagnostics.EventTypesTruncated)
	}
	wantOutputTypes := []string{"reasoning", "custom_tool_call", "message"}
	if !slices.Equal(diagnostics.OutputItemTypes, wantOutputTypes) || diagnostics.OutputItemTypesTruncated {
		t.Fatalf("输出项类型不符: %v truncated=%v", diagnostics.OutputItemTypes, diagnostics.OutputItemTypesTruncated)
	}
	if diagnostics.OutputCount != 2 {
		t.Fatalf("完成快照输出数量 = %d, 期望 2", diagnostics.OutputCount)
	}
	if diagnostics.Usage == nil || diagnostics.Usage.InputTokens != 123 || diagnostics.Usage.OutputTokens != 45 || diagnostics.Usage.TotalTokens != 168 {
		t.Fatalf("终帧用量诊断不符: %+v", diagnostics.Usage)
	}
}

func TestStreamWindowRawEOFDiffersFromEmptyCompletion(t *testing.T) {
	events := []*httpclient.StreamEvent{
		sseEvent(`{"type":"response.created","response":{"status":"in_progress"}}`),
		sseEvent(`{"type":"response.output_item.added","item":{"type":"custom_tool_call","name":"lookup","input":""}}`),
	}
	stream := &fakeStream{events: events}
	_, _, _, err := readStreamWindow(context.Background(), llm.APIFormatOpenAIResponse, responses.NewInboundTransformer(), stream)
	if !errors.Is(err, errStreamEarlyEof) || errors.Is(err, errEmptyCompletion) {
		t.Fatalf("流耗尽无终止事件应保持 errStreamEarlyEof, 得到 %v", err)
	}
	if ClassifyError(err) != ErrClassEarlyEof || classifyRound(err, context.Background(), context.Background()) != ErrClassEarlyEof {
		t.Fatalf("真实提前 EOF 分类不符: %s", ClassifyError(err))
	}
	var carrier *streamWindowError
	if !errors.As(err, &carrier) {
		t.Fatalf("真实 EOF 错误也应携带诊断载体, 得到 %T", err)
	}
	if !slices.Equal(carrier.Diagnostics.EventTypes, []string{"response.created", "response.output_item.added"}) ||
		!slices.Equal(carrier.Diagnostics.OutputItemTypes, []string{"custom_tool_call"}) ||
		carrier.Diagnostics.OutputCount != 0 || carrier.Diagnostics.Usage != nil {
		t.Fatalf("真实 EOF 诊断不符: %+v", carrier.Diagnostics)
	}
}

func TestCollectStreamDiagnosticsBoundsAndRedacts(t *testing.T) {
	first := sseEvent(`{"type":"token=supersecret","item":{"type":"message"}}`)
	longType := strings.Repeat("x", 200)
	longItem := strings.Repeat("中", 80)
	second := sseEvent(fmt.Sprintf(`{"type":%q,"item":{"type":%q}}`, longType, longItem))
	third := sseEvent(fmt.Sprintf(`{"type":"response.output_item.added","item":{"type":%q}}`, longItem))
	diagnostics := collectStreamDiagnostics([]*httpclient.StreamEvent{first, second, third}, nil)
	if len(diagnostics.EventTypes) != 3 || diagnostics.EventTypes[0] != "token=[REDACTED]" {
		t.Fatalf("事件类型应脱敏, 得到 %v", diagnostics.EventTypes)
	}
	if strings.Contains(strings.Join(diagnostics.EventTypes, " "), "supersecret") {
		t.Fatalf("诊断泄漏敏感原文: %v", diagnostics.EventTypes)
	}
	if len(diagnostics.EventTypes[1]) > streamDiagnosticLabelLimit || !utf8.ValidString(diagnostics.EventTypes[1]) {
		t.Fatalf("超长事件类型应按 UTF-8 边界限量, 长度 %d", len(diagnostics.EventTypes[1]))
	}
	if len(diagnostics.OutputItemTypes) != 2 || diagnostics.OutputItemTypes[0] != "message" {
		t.Fatalf("输出项类型不符: %v", diagnostics.OutputItemTypes)
	}
	if len(diagnostics.OutputItemTypes[1]) > streamDiagnosticLabelLimit || !utf8.ValidString(diagnostics.OutputItemTypes[1]) {
		t.Fatalf("超长输出项类型应按 UTF-8 边界限量, 长度 %d", len(diagnostics.OutputItemTypes[1]))
	}

	manyEvents := make([]*httpclient.StreamEvent, 0, streamDiagnosticEventTypeLimit+6)
	for i := 0; i < streamDiagnosticEventTypeLimit+6; i++ {
		manyEvents = append(manyEvents, sseEvent(fmt.Sprintf(`{"type":"event.%d"}`, i)))
	}
	bounded := collectStreamDiagnostics(manyEvents, nil)
	if len(bounded.EventTypes) != streamDiagnosticEventTypeLimit || !bounded.EventTypesTruncated {
		t.Fatalf("超量事件应截断并标记, 实际 %d 项, truncated=%v", len(bounded.EventTypes), bounded.EventTypesTruncated)
	}
	if bounded.EventTypes[0] != "event.0" || bounded.EventTypes[streamDiagnosticEventTypeLimit-2] != "event.62" ||
		bounded.EventTypes[streamDiagnosticEventTypeLimit-1] != "event.69" {
		t.Fatalf("截断应保留头部与最新事件, 得到首=%s 尾=%v", bounded.EventTypes[0], bounded.EventTypes[len(bounded.EventTypes)-2:])
	}

	manyTypes := make([]*httpclient.StreamEvent, 0, streamDiagnosticOutputTypeLimit+8)
	for i := 0; i < streamDiagnosticOutputTypeLimit+8; i++ {
		manyTypes = append(manyTypes, sseEvent(fmt.Sprintf(`{"type":"response.output_item.added","item":{"type":"item.%d"}}`, i)))
	}
	bounded = collectStreamDiagnostics(manyTypes, nil)
	if len(bounded.OutputItemTypes) != streamDiagnosticOutputTypeLimit || !bounded.OutputItemTypesTruncated {
		t.Fatalf("超量输出项类型应截断并标记, 实际 %d 项, truncated=%v", len(bounded.OutputItemTypes), bounded.OutputItemTypesTruncated)
	}
	if bounded.OutputItemTypes[0] != "item.0" || bounded.OutputItemTypes[streamDiagnosticOutputTypeLimit-1] != "item.31" {
		t.Fatalf("输出项类型截断顺序不符: %v", bounded.OutputItemTypes)
	}
}

func TestForwardResponsesEmptyCompletionStopsAtMemberLimit(t *testing.T) {
	setupFailoverTest(t)

	var hits atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		writeUpstreamSSE(t, w, "response.created", `{"type":"response.created","response":{"status":"in_progress"}}`)
		writeUpstreamSSE(t, w, "response.output_item.added", `{"type":"response.output_item.added","output_index":0,"item":{"type":"message","status":"in_progress","content":[]}}`)
		writeUpstreamSSE(t, w, "response.completed", `{"type":"response.completed","response":{"status":"completed","output":[{"type":"message","status":"incomplete","content":[]}],"usage":{"input_tokens":12,"output_tokens":34,"total_tokens":46}}}`)
	}))
	defer upstream.Close()

	channel := createIntegrationChannel(t, "it-empty-completion", model.ChannelProviderOpenAIResponses, upstream.URL, "it-model-empty-completion")
	config := hardeningGroupConfig()
	config.MemberMaxAttempts = 3
	config.MemberRetryIntervalSeconds = 0
	config.AllCooldownRetryBaseSeconds = 0
	group := createIntegrationGroup(t, "it-empty-completion", config, integrationLeafItem(t, channel, "it-model-empty-completion"))

	engine, path := newIntegrationEngine(llm.APIFormatOpenAIResponse)
	body := fmt.Sprintf(`{"model":%q,"input":"hi","stream":true}`, group.Name)
	expectedID := nextRequestID()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	recorder := postRelayJSON(t, engine, path, body, "", ctx)
	if got := hits.Load(); got != emptyCompletionMaxConsecutive {
		t.Fatalf("同一成员连续空完成应止于 %d 次, 实际上游命中 %d 次", emptyCompletionMaxConsecutive, got)
	}
	if recorder.Code != http.StatusBadRequest || !strings.Contains(recorder.Body.String(), errNoAvailableChannels.Error()) {
		t.Fatalf("下游应收到统一的 400 无可用渠道, 实际 %d: %s", recorder.Code, recorder.Body.String())
	}
	state := requestStateOf(t, expectedID)
	if state.Status != StatusFailed || state.Class != ErrClassEmptyCompletion {
		t.Fatalf("请求终态应为 failed/empty_completion, 实际 %s/%s (%s)", state.Status, state.Class, state.Error)
	}
	if len(state.Attempts) != emptyCompletionMaxConsecutive {
		t.Fatalf("尝试轨迹应有 %d 条, 实际 %d", emptyCompletionMaxConsecutive, len(state.Attempts))
	}
	wantEvents := []string{"response.created", "response.output_item.added", "response.completed"}
	for i, attempt := range state.Attempts {
		if attempt.Outcome != AttemptFailed || attempt.ErrClass != ErrClassEmptyCompletion {
			t.Fatalf("第 %d 轮应为 failed/empty_completion, 实际 %s/%s", i+1, attempt.Outcome, attempt.ErrClass)
		}
		diagnostics := attempt.StreamDiagnostics
		if diagnostics == nil {
			t.Fatalf("第 %d 轮缺少结构化诊断", i+1)
		}
		if !slices.Equal(diagnostics.EventTypes, wantEvents) || !slices.Equal(diagnostics.OutputItemTypes, []string{"message"}) {
			t.Fatalf("第 %d 轮诊断结构不符: %+v", i+1, diagnostics)
		}
		if diagnostics.OutputCount != 1 || diagnostics.Usage == nil ||
			diagnostics.Usage.InputTokens != 12 || diagnostics.Usage.OutputTokens != 34 || diagnostics.Usage.TotalTokens != 46 {
			t.Fatalf("第 %d 轮输出数量或用量不符: %+v", i+1, diagnostics)
		}
	}
}
