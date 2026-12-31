package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/kingsunb/NovaVeil/internal/helper"
	"github.com/kingsunb/NovaVeil/internal/model"
	"github.com/kingsunb/NovaVeil/internal/op"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer"
	"github.com/looplj/axonhub/llm/transformer/anthropic"
	"github.com/looplj/axonhub/llm/transformer/openai"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// upstreamResponse 是已验证但尚未写给客户端的上游成功响应; events 为 nil 表示非流式响应。
// 透传响应保留上游响应头; 跨协议响应由客户端协议决定响应头。失败一律以 error 返回。
//
// release 是渠道级并发槽位的释放函数: 对流式响应而言, 槽位必须覆盖"上游事件流仍在产出
// 剩余事件"的整个生命周期, 仅在 events 流被客户端消费完毕或转发终止时显式调用一次;
// 对非流式响应也作为可幂等调用的 Close 句柄, 由调用方统一在转发结束点释放以避免遗漏。
// 重复调用 release 是安全的(no-op)。
type upstreamResponse struct {
	body       []byte                                  // 非流式响应的完整正文。
	header     http.Header                             // 同协议透传时需要原样返回的上游响应头。
	events     streams.Stream[*httpclient.StreamEvent] // 流式响应中有效性窗口之后的剩余事件。
	window     []*httpclient.StreamEvent               // 流式有效性窗口内预读并缓冲的事件, 提交时按序写给客户端。
	last       bool                                    // 事件流已在窗口内耗尽, events 中不再有剩余事件。
	terminated bool                                    // 窗口内出现了协议终止事件; 与 last 组合可区分正常终止与提前 EOF。
	usage      *llm.Usage                              // 上游本次可确认的用量。
	release    func()                                  // 归还渠道级并发槽位; 幂等且只释放一次。
	closeOnce  sync.Once                               // Close 可与管理端中止及 handler 收尾并发调用。
}

// Close 释放上游响应持有的渠道并发槽位, 同时关闭事件流(若有)。流式转发期必须在事件流耗尽、
// 客户端断开或终止判定后调用一次; 非流式路径上为幂等的 no-op(已通过 defer 兜底释放)。
// 重复调用安全: release 由 acquire 端保证幂等, events.Close 同样只关闭底层 io。
func (r *upstreamResponse) Close() {
	if r == nil {
		return
	}
	r.closeOnce.Do(func() {
		// 先关事件流使阻塞 Next 及时返回, 再归还并发槽位; 这保证槽位不会在上游连接仍
		// 读取期间被下一请求拿走。两者都只读 immutable 字段, 不与 handler 的消费构成数据竞争。
		if r.events != nil {
			_ = r.events.Close()
		}
		if r.release != nil {
			r.release()
		}
	})
}

// sendPassthrough 以同协议透传方式请求上游, 取得的响应无需转换即可回给客户端。
// randomValue 为请求级一次性解析的随机头值, 同一请求的普通动态头与所有重试复用此值。
// identity 可选, 是本轮上游调用使用的 OpenCode session/project。
// 透传不改写请求体, prompt_cache_key 随正文原样上送。
func sendPassthrough(ctx context.Context, format llm.APIFormat, raw *httpclient.Request, channel model.Channel, outbound transformer.Outbound, streaming bool, randomValue string, identity ...opencodeRequestIdentity) (*upstreamResponse, error) {
	// 渠道整体并发上限: 发起上游前领取槽位并把释放函数交给调用方持有整个生命周期
	// (含流式窗口预读与剩余事件流的逐帧消费); 满载等待期间上下文结束立即以 ctx 错误返回,
	// 不发起任何上游请求。释放语义由 Close 统一收口, 不再依赖 defer, 避免流式分支在
	// 函数返回前过早归还导致后续长流期间槽位丢失。
	releaseConcurrency, err := acquireChannelConcurrency(ctx, channel.ID, channel.MaxConcurrent)
	if err != nil {
		return nil, err
	}

	request, err := buildPassthroughRequest(format, raw, channel, randomValue, identity...)
	if err != nil {
		releaseConcurrency()
		return nil, err
	}
	client, err := helper.ChannelHttpClient(&channel)
	if err != nil {
		releaseConcurrency()
		return nil, err
	}
	if !streaming {
		client = withResponseBodyLimit(client, maxRelayResponseBodyBytes)
	}
	// OpenCode Zen 免费档请求改写: 见 opencode_free.go。改写须在连线上游前完成, 否则
	// 免费档以 403 FreeTierError 拒绝任何非 Agent 形态请求。改写放在 buildPassthroughRequest
	// 之后, 保证 model 名已写入正文且渠道参数/请求头已应用; 折叠仅在客户端非流式且改写
	// 把 stream 置真时触发(此时上游返回 SSE, 需聚合回 JSON)。
	collapsed := false
	// OpenCode 免费档的 Accept 由官方客户端决定(见 opencodeFreeLaneAccept), 需绕过流式透传
	// 的默认 text/event-stream; 其余渠道留空, 行为与改动前完全一致。
	opencodeAccept := ""
	var toolAliases map[string]string
	var officialTools map[string]ocOfficialToolTarget
	var identityAliases *opencodeAliasState
	if isOpencodeFreeModel(channel, bodyModelName(request.Body)) {
		applyOpencodeFreeLaneHeaders(channel, request, bodyModelName(request.Body))
		opencodeAccept = opencodeFreeLaneAccept(channel)
		if isChatFormat(format) {
			request.Body, identityAliases, err = applyOpencodeAlias(request.Body, format)
			if err != nil {
				releaseConcurrency()
				return nil, err
			}
			officialTools = buildOfficialToolTargets(request.Body)
			request.Body, _, toolAliases = shapeOpencodeFreeBody(request.Body, formatToProtocol(format))
			collapsed = !streaming && gjson.GetBytes(request.Body, "stream").Bool()
		}
	}
	if streaming {
		resp, streamErr := sendPassthroughStream(ctx, format, request, client, opencodeAccept)
		if streamErr != nil {
			releaseConcurrency()
			return nil, streamErr
		}
		// 槽位由返回值持有, 调用方在事件流耗尽或转发终止时调用 Close 释放;
		// 失败路径已在 sendPassthroughStream 内部 close events 后返回, 此处无需再释放。
		resp.release = releaseConcurrency
		applyToolAliasRestoreWithOfficial(resp, toolAliases, officialTools)
		return finishOpencodeResponse(resp, format, identityAliases)
	}
	if collapsed {
		resp, err := sendPassthroughStream(ctx, format, request, client, opencodeAccept)
		if err != nil {
			releaseConcurrency()
			return nil, err
		}
		resp.release = releaseConcurrency
		applyToolAliasRestoreWithOfficial(resp, toolAliases, officialTools)
		body, usage, err := collapseOpencodeFreeStream(ctx, format, resp)
		resp.Close()
		if err != nil {
			return nil, err
		}
		if err := validateCollapsedFreeBody(format, body, usage); err != nil {
			return nil, err
		}
		body = restoreToolAliasesInBody(body, toolAliases)
		body = restoreOfficialToolCallsInBody(body, officialTools)
		return finishOpencodeResponse(&upstreamResponse{body: body, usage: usage, release: releaseConcurrency}, format, identityAliases)
	}

	response, err := httpclient.NewHttpClientWithClient(client).Do(ctx, request)
	if err != nil {
		releaseConcurrency()
		var failure *httpclient.Error
		if errors.As(err, &failure) && len(failure.Body) > 0 {
			return nil, fmt.Errorf("%w: %s", err, errBodySnippet(failure.Body))
		}
		return nil, err
	}
	// 非对话类接口(图片/视频/语音/嵌入等)或完全渠道透传: 不解析响应、不校验用量与终止原因,
	// 原样返回上游响应体与头, 由客户端自行处理。响应可能是二进制(如 audio/speech 返回音频流)。
	// 完全渠道透传下, outbound transformer 按渠道类型创建(如 OpenAI), 但响应格式由客户端
	// 协议决定(可能是 Anthropic), 用 OpenAI outbound 解析会失败, 因此也跳过。
	if !isChatFormat(format) || channel.PassThroughBodyEnabled {
		response.Body = restoreToolAliasesInBody(response.Body, toolAliases)
		response.Body = restoreOfficialToolCallsInBody(response.Body, officialTools)
		return finishOpencodeResponse(&upstreamResponse{body: response.Body, header: response.Headers.Clone(), release: releaseConcurrency}, format, identityAliases)
	}
	// 同协议下响应可原样回给客户端, 仍需解析一次以取得用量并识别以 200 下发的失败终态;
	// validateResponse 同时应用终止原因白名单, 异常 finish_reason 的响应在此整轮判无效。
	parsed, err := outbound.TransformResponse(ctx, response)
	if err != nil {
		releaseConcurrency()
		return nil, fmt.Errorf("%w: %s", err, errBodySnippet(response.Body))
	}
	if err := validateResponse(format, parsed); err != nil {
		releaseConcurrency()
		return nil, fmt.Errorf("%w: %s", err, errBodySnippet(response.Body))
	}
	// 输出 token 明确为 0 的响应按无效处理, 在提交前换目标重试;
	// 截断/工具调用等合法空输出终态放行交付。
	if err := validateRoundUsage(parsed.Usage, unifiedFinishReason(parsed)); err != nil {
		releaseConcurrency()
		return nil, fmt.Errorf("%w: %s", err, errBodySnippet(response.Body))
	}
	// 思考-only 空回答轮次(stop 终态但只有推理内容)同样在提交前整轮判无效换目标重试。
	if err := validateRoundAnswer(format, response.Body); err != nil {
		releaseConcurrency()
		return nil, fmt.Errorf("%w: %s", err, errBodySnippet(response.Body))
	}
	// 模型偶尔会生成无法解析的工具参数; 在提交前判整轮无效, 交给既有换目标重试,
	// 而不是把坏 JSON 原样交给客户端。
	if err := validateToolCallArguments(format, response.Body); err != nil {
		releaseConcurrency()
		return nil, fmt.Errorf("%w: %s", err, errBodySnippet(response.Body))
	}
	// response.Body 是本请求的独立读取缓冲, 直接移交所有权, 不再整包克隆一份。
	response.Body = restoreToolAliasesInBody(response.Body, toolAliases)
	response.Body = restoreOfficialToolCallsInBody(response.Body, officialTools)
	return finishOpencodeResponse(&upstreamResponse{body: response.Body, header: response.Headers.Clone(), usage: parsed.Usage, release: releaseConcurrency}, format, identityAliases)
}

// 还原失败必须释放上游资源。
func finishOpencodeResponse(resp *upstreamResponse, format llm.APIFormat, state *opencodeAliasState) (*upstreamResponse, error) {
	if err := applyOpencodeIdentityRestore(resp, format, state); err != nil {
		resp.Close()
		return nil, err
	}
	return resp, nil
}

// applyToolAliasRestore 对流式响应按别名表还原工具名: 窗口内已缓冲事件就地
// 改写, 剩余事件流经包装流逐事件还原。空表时零开销直通。
func applyToolAliasRestore(resp *upstreamResponse, aliases map[string]string) {
	if len(aliases) == 0 || resp == nil {
		return
	}
	for _, ev := range resp.window {
		if ev != nil && len(ev.Data) > 0 {
			ev.Data = restoreToolAliasesInEvent(ev.Data, aliases)
		}
	}
	if resp.events != nil {
		resp.events = &toolAliasStream{inner: resp.events, aliases: aliases}
	}
}

// applyToolAliasRestoreWithOfficial 同时还原别名与官方工具名。
func applyToolAliasRestoreWithOfficial(resp *upstreamResponse, aliases map[string]string, official map[string]ocOfficialToolTarget) {
	if resp == nil {
		return
	}
	if len(official) == 0 {
		applyToolAliasRestore(resp, aliases)
		return
	}
	stream := &officialToolStream{inner: resp.events, aliases: aliases, official: official}
	if len(resp.window) > 0 {
		window := make([]*httpclient.StreamEvent, 0, len(resp.window))
		for _, ev := range resp.window {
			if ev == nil {
				continue
			}
			window = append(window, stream.consume(ev)...)
		}
		resp.window = window
	}
	if resp.last {
		resp.window = append(resp.window, stream.flushPending()...)
	}
	resp.events = stream
}

// toolAliasStream 包装事件流, 逐事件还原出站工具别名。
type toolAliasStream struct {
	inner   streams.Stream[*httpclient.StreamEvent]
	aliases map[string]string
}

func (s *toolAliasStream) Next() bool { return s.inner.Next() }
func (s *toolAliasStream) Current() *httpclient.StreamEvent {
	ev := s.inner.Current()
	if ev != nil && len(ev.Data) > 0 {
		ev.Data = restoreToolAliasesInEvent(ev.Data, s.aliases)
	}
	return ev
}
func (s *toolAliasStream) Close() error { return s.inner.Close() }
func (s *toolAliasStream) Err() error   { return s.inner.Err() }

// officialToolStream 缓存 Chat 工具调用分片, 在终止前统一改写并下发。
type officialToolStream struct {
	inner    streams.Stream[*httpclient.StreamEvent]
	aliases  map[string]string
	official map[string]ocOfficialToolTarget
	pending  map[string]*officialToolPending
	order    []string
	queue    []*httpclient.StreamEvent
	current  *httpclient.StreamEvent
	template *httpclient.StreamEvent
	ended    bool
	aborted  bool
	err      error
}

type officialToolPending struct {
	choiceIndex int64
	toolIndex   int64
	id          string
	name        string
	arguments   strings.Builder
}

func (s *officialToolStream) Next() bool {
	if s.err != nil {
		s.current = nil
		return false
	}
	for len(s.queue) == 0 && !s.ended {
		if s.inner != nil && s.inner.Next() {
			s.queue = append(s.queue, s.consume(s.inner.Current())...)
			continue
		}
		s.ended = true
		if s.inner != nil && s.inner.Err() != nil {
			s.aborted = true
		}
		if !s.aborted {
			s.queue = append(s.queue, s.flushPending()...)
		}
	}
	if s.err != nil || len(s.queue) == 0 {
		s.current = nil
		return false
	}
	s.current = s.queue[0]
	s.queue = s.queue[1:]
	return true
}

func (s *officialToolStream) Current() *httpclient.StreamEvent { return s.current }

func (s *officialToolStream) Close() error {
	if s.inner == nil {
		return nil
	}
	return s.inner.Close()
}

func (s *officialToolStream) Err() error {
	if s.err != nil {
		return s.err
	}
	if s.inner == nil {
		return nil
	}
	return s.inner.Err()
}

func (s *officialToolStream) pendingCall(choiceIndex, toolIndex int64) *officialToolPending {
	key := fmt.Sprintf("%d/%d", choiceIndex, toolIndex)
	if s.pending == nil {
		s.pending = make(map[string]*officialToolPending)
	}
	if pending := s.pending[key]; pending != nil {
		return pending
	}
	pending := &officialToolPending{choiceIndex: choiceIndex, toolIndex: toolIndex}
	s.pending[key] = pending
	s.order = append(s.order, key)
	return pending
}

func (s *officialToolStream) consume(ev *httpclient.StreamEvent) []*httpclient.StreamEvent {
	if ev == nil || len(ev.Data) == 0 {
		return []*httpclient.StreamEvent{ev}
	}
	trimmed := strings.TrimSpace(string(ev.Data))
	if trimmed == "[DONE]" {
		out := s.flushPending()
		if s.err != nil {
			return nil
		}
		return append(out, ev)
	}
	if failure := gjson.GetBytes(ev.Data, "error"); failure.Exists() && failure.Type != gjson.Null {
		s.aborted = true
		s.pending = nil
		s.order = nil
		return []*httpclient.StreamEvent{ev}
	}
	choices := gjson.GetBytes(ev.Data, "choices").Array()
	if len(choices) == 0 {
		return []*httpclient.StreamEvent{ev}
	}
	finish := false
	sawTool := false
	sawContent := false
	for ci, choice := range choices {
		choiceIndex := choice.Get("index").Int()
		if !choice.Get("index").Exists() {
			choiceIndex = int64(ci)
		}
		if choice.Get("delta.role").String() != "" {
			sawContent = true
		}
		if choice.Get("delta.content").String() != "" {
			sawContent = true
		}
		if choice.Get("delta.reasoning_content").String() != "" {
			sawContent = true
		}
		if choice.Get("delta.reasoning").String() != "" {
			sawContent = true
		}
		for ti, call := range choice.Get("delta.tool_calls").Array() {
			sawTool = true
			toolIndex := call.Get("index").Int()
			if !call.Get("index").Exists() {
				toolIndex = int64(ti)
			}
			pending := s.pendingCall(choiceIndex, toolIndex)
			if s.template == nil {
				s.template = cloneStreamEvent(ev)
			}
			if id := call.Get("id").String(); id != "" {
				pending.id = id
			}
			if name := call.Get("function.name").String(); name != "" {
				pending.name = mergeOfficialToolName(pending.name, name)
			}
			if args := call.Get("function.arguments").String(); args != "" {
				mergeOfficialToolArguments(&pending.arguments, args)
			}
		}
		if fr := choice.Get("finish_reason"); fr.Exists() && fr.Type != gjson.Null && fr.String() != "" {
			finish = true
		}
	}
	if finish {
		out := s.flushPending()
		if s.err != nil {
			return nil
		}
		return append(out, stripToolCallsFromEvent(ev))
	}
	if sawTool {
		if sawContent {
			return []*httpclient.StreamEvent{stripToolCallsFromEvent(ev)}
		}
		return nil
	}
	return []*httpclient.StreamEvent{ev}
}

func (s *officialToolStream) flushPending() []*httpclient.StreamEvent {
	if len(s.order) == 0 {
		return nil
	}
	out := make([]*httpclient.StreamEvent, 0, len(s.order))
	for _, key := range s.order {
		pending := s.pending[key]
		if pending == nil {
			continue
		}
		name := pending.name
		target, official := s.official[name]
		if alias, ok := s.aliases[name]; ok {
			name = alias
			official = false
		}
		args := pending.arguments.String()
		// 先校验上游原始参数: 官方工具适配用宽松解析改写参数,
		// 放到适配之后检查会让非法 JSON 被洗成合法参数后放行。
		if args != "" && !gjson.Valid(args) {
			s.err = fmt.Errorf("%w: tool %q", errInvalidToolCallArguments, pending.name)
			s.aborted = true
			s.pending = nil
			s.order = nil
			return nil
		}
		if official {
			if target.clientName != "" {
				name = target.clientName
			}
			if args != "" {
				if target.transform != nil {
					args = target.transform(pending.name, args)
				}
				args = adaptOfficialToolArguments(pending.name, args, target)
			}
		}
		if ev := s.syntheticToolCall(pending, name, args); ev != nil {
			out = append(out, ev)
		}
	}
	s.pending = nil
	s.order = nil
	return out
}

func (s *officialToolStream) syntheticToolCall(pending *officialToolPending, name, args string) *httpclient.StreamEvent {
	call := map[string]any{
		"index": pending.toolIndex,
		"type":  "function",
		"function": map[string]any{
			"name":      name,
			"arguments": args,
		},
	}
	if pending.id != "" {
		call["id"] = pending.id
	}
	choice := map[string]any{
		"index":         pending.choiceIndex,
		"delta":         map[string]any{"tool_calls": []any{call}},
		"finish_reason": nil,
	}
	chunk := map[string]any{
		"object":  "chat.completion.chunk",
		"choices": []any{choice},
	}
	if s.template != nil {
		if id := gjson.GetBytes(s.template.Data, "id").String(); id != "" {
			chunk["id"] = id
		}
		if model := gjson.GetBytes(s.template.Data, "model").String(); model != "" {
			chunk["model"] = model
		}
		if created := gjson.GetBytes(s.template.Data, "created"); created.Exists() {
			chunk["created"] = created.Int()
		}
		if object := gjson.GetBytes(s.template.Data, "object").String(); object != "" {
			chunk["object"] = object
		}
	}
	data, err := json.Marshal(chunk)
	if err != nil {
		return nil
	}
	event := &httpclient.StreamEvent{Data: data}
	if s.template != nil {
		*event = *s.template
		event.Data = data
	}
	return event
}

func cloneStreamEvent(ev *httpclient.StreamEvent) *httpclient.StreamEvent {
	if ev == nil {
		return nil
	}
	clone := *ev
	clone.Data = append([]byte(nil), ev.Data...)
	return &clone
}

func mergeOfficialToolName(previous, next string) string {
	if previous == "" {
		return next
	}
	if next == "" {
		return previous
	}
	if strings.HasPrefix(next, previous) {
		return next
	}
	if strings.HasPrefix(previous, next) {
		return previous
	}
	return previous + next
}

func mergeOfficialToolArguments(builder *strings.Builder, next string) {
	if next == "" {
		return
	}
	if builder.Len() == 0 {
		builder.WriteString(next)
		return
	}
	previous := builder.String()
	if next == previous {
		return
	}
	// 仅严格超集按累积重发处理, 避免增量被误吞
	if len(next) > len(previous) && strings.HasPrefix(next, previous) {
		builder.Reset()
		builder.WriteString(next)
		return
	}
	builder.WriteString(next)
}

func stripToolCallsFromEvent(ev *httpclient.StreamEvent) *httpclient.StreamEvent {
	if ev == nil || len(ev.Data) == 0 {
		return ev
	}
	data := ev.Data
	changed := false
	for i, choice := range gjson.GetBytes(data, "choices").Array() {
		if !choice.Get("delta.tool_calls").Exists() {
			continue
		}
		next, err := sjson.DeleteBytes(data, fmt.Sprintf("choices.%d.delta.tool_calls", i))
		if err != nil {
			continue
		}
		data = next
		changed = true
	}
	if !changed {
		return ev
	}
	clone := cloneStreamEvent(ev)
	clone.Data = data
	return clone
}

// stickyEOFStream 保证首次 EOF 后不再触达底层流。
// go-sse 解码器 EOF 后置空内部 scanner, 重复 Next 会空指针。
type stickyEOFStream struct {
	inner streams.Stream[*httpclient.StreamEvent]
	done  bool
}

func (s *stickyEOFStream) Next() bool {
	if s.done {
		return false
	}
	if !s.inner.Next() {
		s.done = true
		return false
	}
	return true
}

func (s *stickyEOFStream) Current() *httpclient.StreamEvent { return s.inner.Current() }
func (s *stickyEOFStream) Close() error                     { return s.inner.Close() }
func (s *stickyEOFStream) Err() error                       { return s.inner.Err() }

// sendPassthroughStream 发起同协议流式请求并预读有效性窗口, 窗口通过验证才算本轮取得可提交响应。
// accept 非空时用它作为出站 Accept(OpenCode 免费档的官方值), 否则用默认 text/event-stream。
func sendPassthroughStream(ctx context.Context, format llm.APIFormat, request *httpclient.Request, client *http.Client, accept string) (*upstreamResponse, error) {
	rawRequest, err := httpclient.BuildHttpRequest(ctx, request)
	if err != nil {
		return nil, err
	}
	// 客户端的 Accept 属于库自管头不会透传, 需显式声明才能让上游按 SSE 返回。
	// OpenCode 免费档由调用方传入官方 Accept(v1/v2 均为 */*),
	// 不能用默认值覆盖——上游会把 Accept 与官方客户端不一致当作指纹差异。
	if accept == "" {
		accept = "text/event-stream"
	}
	rawRequest.Header.Set("Accept", accept)

	// client 由 ChannelHttpClient 取得, 内置 upstreamCheckRedirect: 跨源重定向与 HTTPS→HTTP
	// 降级被拒绝、跳转次数受限。被拒绝的 3xx 在此以 err 返回(Body 已由 net/http 关闭),
	// 不会进入下方 SSE 解码, 也不会被当作成功流式响应透传给客户端。
	response, err := client.Do(rawRequest)
	if err != nil {
		return nil, err
	}
	if response.StatusCode >= http.StatusBadRequest {
		body, readErr := readUpstreamErrorBody(response.Body)
		closeErr := response.Body.Close()
		failure := &httpclient.Error{
			Method:     rawRequest.Method,
			URL:        rawRequest.URL.String(),
			StatusCode: response.StatusCode,
			Status:     response.Status,
			Body:       body,
			Headers:    response.Header.Clone(),
		}
		return nil, errors.Join(fmt.Errorf("%w: %s", failure, errBodySnippet(body)), readErr, closeErr)
	}

	events := httpclient.NewDefaultSSEDecoder(ctx, response.Body)
	window, ended, terminated, err := readStreamWindow(ctx, format, inboundForFormat(format), events)
	if err != nil {
		events.Close()
		return nil, err
	}
	return &upstreamResponse{header: response.Header.Clone(), events: events, window: window, last: ended, terminated: terminated}, nil
}

// inboundForFormat 按客户端协议构造入站转换器。
func inboundForFormat(format llm.APIFormat) transformer.Inbound {
	switch format {
	case llm.APIFormatOpenAIResponse:
		return responses.NewInboundTransformer()
	case llm.APIFormatAnthropicMessage:
		return anthropic.NewInboundTransformer()
	default:
		return openai.NewInboundTransformer()
	}
}

// conversionMiddleware 保存跨协议 pipeline 单次调用需要应用和取得的状态。
type conversionMiddleware struct {
	pipeline.DummyMiddleware               // 提供本次无需处理的其余 pipeline 中间件方法。
	channel                  model.Channel // 本轮上游请求使用的渠道配置。
	format                   llm.APIFormat // 上游渠道协议, 用于校验统一响应终态。
	randomValue              string        // 请求级一次性解析的随机头值, 同一请求的普通动态头与所有重试复用此值。
	opencodeSession          string        // 请求级 x-opencode-session; 空串表示不覆盖 injectRandomHeaders 的占位。
	opencodeProjectID        string        // 本轮可覆盖 x-opencode-project, 用于代理账号 429 后的身份隔离。
	opencodeFreshSession     bool          // 429 换账号后丢弃旧 parent/child 关联头。
	promptCacheKey           string        // 脱敏后客户端 prompt_cache_key; 空串表示不回写。不写入日志。
	rawBody                  string        // 上游非流式响应或错误的诊断片段(已截断), 转换/校验失败时嵌入错误。
	usage                    *llm.Usage    // 非流式统一响应中确认的用量。
	terminal                 string        // 非流式统一响应的终止原因, 供空输出保险丝区分合法空终态。
	traceEnabled             bool          // 是否捕获转换后请求体(供协议转换追踪); 关闭时不捕获, 零开销。
	convertedRequestBody     []byte        // 转换后的上游请求体快照; 仅 traceEnabled=true 时填充, 供追踪诊断对比。
	toolAliases              map[string]string
	toolSchemas              map[string][]string
	officialTools            map[string]ocOfficialToolTarget
	opencodeEnvironment      model.PromptEnvironment
}

func opencodeToolSchemaSnapshot(body []byte, format llm.APIFormat) map[string][]string {
	namePath, _, schemaPath := toolFieldPaths(formatToProtocol(format))
	schemas := make(map[string][]string)
	for _, tool := range gjson.GetBytes(body, "tools").Array() {
		name := tool.Get(namePath).String()
		schema := tool.Get(schemaPath)
		if name != "" && schema.Exists() {
			schemas[name] = append(schemas[name], schema.Raw)
		}
	}
	return schemas
}

func restoreOpencodeToolSchemas(body []byte, format llm.APIFormat, schemas map[string][]string) ([]byte, error) {
	if len(schemas) == 0 {
		return body, nil
	}
	namePath, _, schemaPath := toolFieldPaths(formatToProtocol(format))
	used := make(map[string]int)
	for i, tool := range gjson.GetBytes(body, "tools").Array() {
		name := tool.Get(namePath).String()
		index := used[name]
		if index >= len(schemas[name]) {
			continue
		}
		used[name]++
		path := "tools." + itoa(i) + "." + schemaPath
		var err error
		body, err = sjson.SetRawBytes(body, path, []byte(schemas[name][index]))
		if err != nil {
			return nil, fmt.Errorf("restore opencode tool schema: %w", err)
		}
	}
	return body, nil
}

// OnInboundLlmRequest 在统一请求进入出站转换前, 把渠道模型输出上限写入 TransformOptions。
// AxonHub llm 19a3c27 起, Anthropic 出站转换的 max_tokens 兜底顺序为:
// 客户端 max_tokens → 客户端 max_completion_tokens → DefaultMaxTokens → 硬编码 8192。
// 中转路径经本钩子补上渠道模型卡输出上限, 使未显式限定输出长度的客户端请求
// 也能继承渠道配置而非硬编码默认值; applyChannelModelLimits 的后置注入仍保留为安全网,
// 用于处理思考预算抬升与其他协议字段语义。同协议透传不经过 pipeline, 不受此处影响。
func (m *conversionMiddleware) OnInboundLlmRequest(_ context.Context, request *llm.Request) (*llm.Request, error) {
	if m.format != llm.APIFormatAnthropicMessage || request.TransformOptions.DefaultMaxTokens != nil {
		return request, nil
	}
	limit, ok := lookupModelLimit(m.channel.ModelLimits, request.Model)
	if !ok || limit.MaxOutput == nil || *limit.MaxOutput <= 0 {
		return request, nil
	}
	maxTokens := int64(*limit.MaxOutput)
	request.TransformOptions.DefaultMaxTokens = &maxTokens
	return request, nil
}

// OnOutboundRawRequest 在转换后的上游请求上应用渠道参数和自定义 Header。
// 目标为 OpenAI Chat 协议时顺带做角色归一化: Responses 协议特有的 developer 角色
// 与会话中途的 system 消息会被大量兼容代理以 Incorrect role / Invalid parameter 拒绝。
// 无密钥渠道在此删除认证头: pipeline 中 FinalizeAuthHeaders 先于本钩子执行, 占位凭据
// 此时已写成 Authorization/X-API-Key 等请求头, 只能在钩子里删除; Auth 一并置 nil,
// 防止构建 HTTP 请求时被二次写入。之后才应用渠道配置, 显式自定义的认证头不受影响。
func (m *conversionMiddleware) OnOutboundRawRequest(_ context.Context, request *httpclient.Request) (*httpclient.Request, error) {
	if m.traceEnabled {
		m.convertedRequestBody = request.Body
	}
	if m.channel.PrimaryKey() == "" {
		request.Auth = nil
		request.Headers.Del("Authorization")
		request.Headers.Del("X-Api-Key")
		request.Headers.Del("X-Goog-Api-Key")
	}
	m.toolAliases = nil
	m.officialTools = nil
	if m.format == llm.APIFormatOpenAIChatCompletion {
		toolChoice := gjson.GetBytes(request.Body, "tool_choice")
		request.Body = normalizeChatRoles(request.Body)
		request.Body = normalizeChatContent(request.Body)
		request.Body = mergeAssistantTurns(request.Body)
		if toolChoice.Exists() && isOpencodeFreeModel(m.channel, bodyModelName(request.Body)) && !gjson.GetBytes(request.Body, "tool_choice").Exists() {
			var err error
			request.Body, err = sjson.SetRawBytes(request.Body, "tool_choice", []byte(toolChoice.Raw))
			if err != nil {
				return nil, fmt.Errorf("preserve opencode tool choice: %w", err)
			}
		}
	}
	var schemaErr error
	request.Body, schemaErr = restoreOpencodeToolSchemas(request.Body, m.format, m.toolSchemas)
	if schemaErr != nil {
		return nil, schemaErr
	}
	if err := applyChannelConfig(m.channel, request, m.randomValue, opencodeRequestIdentity{SessionID: m.opencodeSession, ProjectID: m.opencodeProjectID, FreshSession: m.opencodeFreshSession}); err != nil {
		return nil, err
	}
	// 回写不能绕过免费档字段过滤。
	request.Body = restorePromptCacheKey(request.Body, m.promptCacheKey, m.format)
	if isOpencodeFreeModel(m.channel, bodyModelName(request.Body)) {
		applyOpencodeFreeLaneHeaders(m.channel, request, bodyModelName(request.Body))
		if isChatFormat(m.format) {
			m.officialTools = buildOfficialToolTargets(request.Body)
			request.Body, _, m.toolAliases = shapeOpencodeFreeBodyWithEnv(request.Body, formatToProtocol(m.format), m.opencodeEnvironment)
		}
	}
	return request, nil
}

// StripNonFunctionTools 移除 tools 中类型不是 "function" 的条目(server 内建工具如
// web_search 无法映射到 OpenAI Chat 协议, 严格代理会以 Invalid API parameter 拒绝)。
// 仅在跨协议转换场景调用; 同协议透传保持原样以免破坏原生能力。
func StripNonFunctionTools(body []byte) []byte {
	tools := gjson.GetBytes(body, "tools")
	if !tools.IsArray() {
		return body
	}
	kept := make([]string, 0, len(tools.Array()))
	removed := 0
	for _, t := range tools.Array() {
		if t.Get("type").String() == "function" {
			kept = append(kept, t.Raw)
		} else {
			removed++
		}
	}
	if removed == 0 {
		return body
	}
	builder := "[" + strings.Join(kept, ",") + "]"
	out, err := sjson.SetRawBytes(body, "tools", []byte(builder))
	if err != nil {
		return body
	}
	return out
}

// convertedFieldWhitelist 跨协议转换请求允许保留的顶层字段(对齐 new-api 最小输出):
// thinking/context_management/output_config/metadata/tool_choice/stream_options/
// reasoning_effort 等扩展参数在多数兼容代理上会触发 Invalid API parameter 类拒绝。
var convertedFieldWhitelist = map[string]struct{}{
	"model": {}, "messages": {}, "max_tokens": {}, "temperature": {},
	"top_p": {}, "top_k": {}, "stop": {}, "stream": {}, "tools": {},
}

// normalizeChatRoles 对 chat 消息做两类归一化(返回新切片; 无需调整时原样返回):
//  1. developer 角色: 首条消息映射为 system, 会话中途映射为 user;
//  2. 会话中途的 system 消息折叠进首条 system(无首条则将其移至最前),
//     保证 system 只出现在消息列表开头——多数兼容代理仅接受前导 system。
//
// 实现基于 gjson 扫描与 sjson 精准补丁: 历史实现把全部消息逐条 Unmarshal 成 map
// 再整体重新 Marshal, 长上下文下产生数倍于请求体的瞬时分配; 现在角色修正为单点
// sjson 改写, 折叠/重排以原始 JSON 片段重建数组, 消息内容不重新编码。
func normalizeChatRoles(body []byte) []byte {
	rows := gjson.GetBytes(body, "messages").Array()
	if len(rows) == 0 {
		return body
	}

	developerIdx := make([]int, 0, 2)
	systemIdx := make([]int, 0, 2)
	for i, row := range rows {
		switch row.Get("role").String() {
		case "developer":
			developerIdx = append(developerIdx, i)
		case "system":
			systemIdx = append(systemIdx, i)
		}
	}
	// 快速路径: 无任何 system 角色时不做折叠/重排, 也不应用工具与参数剥离。
	if len(systemIdx) == 0 {
		// developer 角色补丁仍然生效: 首条→system, 会话中途→user。
		// 历史实现在该分支直接返回原始 body, 中途 developer 角色被遗留并触发上游 400,
		// 依赖 400 清洗重试兜底; 这里直接修正, 省去一轮注定失败的上游往返。
		if len(developerIdx) == 0 {
			return body
		}
		out := body
		for _, i := range developerIdx {
			role := "user"
			if i == 0 {
				role = "system"
			}
			next, err := sjson.SetBytes(out, fmt.Sprintf("messages.%d.role", i), role)
			if err != nil {
				return body
			}
			out = next
		}
		return out
	}

	out := body
	// 1) developer 角色精准补丁: 首条→system, 会话中途→user。
	for _, i := range developerIdx {
		role := "user"
		if i == 0 {
			role = "system"
		}
		next, err := sjson.SetBytes(out, fmt.Sprintf("messages.%d.role", i), role)
		if err != nil {
			return body
		}
		out = next
	}

	// 2) system 折叠/前移: 重扫补丁后的消息列表, 以原始片段重建 messages 数组。
	rows = gjson.GetBytes(out, "messages").Array()
	systemIdx = systemIdx[:0]
	for i, row := range rows {
		if row.Get("role").String() == "system" {
			systemIdx = append(systemIdx, i)
		}
	}
	if len(systemIdx) == 0 {
		// developer 补丁不会删除 system, 理论不可达; 保守返回补丁后的 body。
		return out
	}
	first := systemIdx[0]
	canonicalText := messageRawText(rows[first])
	for _, idx := range systemIdx[1:] {
		canonicalText = joinBlocks(canonicalText, messageRawText(rows[idx]))
	}
	firstRaw, err := sjson.Set(rows[first].Raw, "content", canonicalText)
	if err != nil {
		return body
	}
	parts := make([]string, 0, len(rows))
	parts = append(parts, firstRaw)
	for i, row := range rows {
		if i == first {
			continue
		}
		folded := false
		for _, idx := range systemIdx[1:] {
			if i == idx {
				folded = true
				break
			}
		}
		if folded {
			continue
		}
		parts = append(parts, row.Raw)
	}
	next, err := sjson.SetRawBytes(out, "messages", []byte("["+strings.Join(parts, ",")+"]"))
	if err != nil {
		return body
	}
	out = next
	// 转换目标为 OpenAI Chat: 剔除无法映射的内建工具(server 工具), 严格代理会以
	// Invalid API parameter 拒绝; 同协议透传不经过本函数不受影响。
	out = StripNonFunctionTools(out)
	// 剥离白名单之外的顶层扩展参数, 防止严格代理报 Invalid parameter。
	for _, k := range gjson.GetBytes(out, "@keys").Array() {
		key := k.String()
		if _, ok := convertedFieldWhitelist[key]; !ok {
			if o, derr := sjson.DeleteBytes(out, key); derr == nil {
				out = o
			}
		}
	}
	return out
}

// normalizeChatContent 把 null 或缺失的 content 补为空串。
// 严格上游(DashScope/Cloudflare)拒绝 null content。
func normalizeChatContent(body []byte) []byte {
	rows := gjson.GetBytes(body, "messages").Array()
	if len(rows) == 0 {
		return body
	}
	out := body
	for i, row := range rows {
		if row.Get("content").Type != gjson.Null {
			continue
		}
		next, err := sjson.SetBytes(out, fmt.Sprintf("messages.%d.content", i), "")
		if err != nil {
			return body
		}
		out = next
	}
	return out
}

// messageRawText 提取消息 content 的纯文本(基于原始 JSON 片段, 不重新编码消息):
// 字符串原样; 块数组拼接各 text 字段。与历史 map 版 messageText 语义一致。
func messageRawText(row gjson.Result) string {
	content := row.Get("content")
	switch {
	case content.Type == gjson.String:
		return content.Str
	case content.IsArray():
		parts := make([]string, 0, 2)
		for _, block := range content.Array() {
			if t := block.Get("text"); t.Type == gjson.String && t.Str != "" {
				parts = append(parts, t.Str)
			}
		}
		return strings.Join(parts, "\n\n")
	default:
		return ""
	}
}

// joinBlocks 合并两段文本, 空段直接取另一段。
func joinBlocks(a, b string) string {
	switch {
	case a == "":
		return b
	case b == "":
		return a
	default:
		return a + "\n\n" + b
	}
}

// mergeAssistantTurns 合并连续 assistant 消息为同一回合。
// 跨协议转换会把交错文本与工具调用拆成多条。
func mergeAssistantTurns(body []byte) []byte {
	rows := gjson.GetBytes(body, "messages").Array()
	if len(rows) < 2 {
		return body
	}
	items := make([]string, 0, len(rows))
	merged := false
	for _, row := range rows {
		if row.Get("role").String() == "assistant" && len(items) > 0 {
			last := items[len(items)-1]
			if gjson.Get(last, "role").String() == "assistant" {
				if combined, ok := mergeAssistantTurn(last, row.Raw); ok {
					items[len(items)-1] = combined
					merged = true
					continue
				}
			}
		}
		items = append(items, row.Raw)
	}
	if !merged {
		return body
	}
	out, err := sjson.SetRawBytes(body, "messages", []byte("["+strings.Join(items, ",")+"]"))
	if err != nil {
		return body
	}
	return out
}

// mergeAssistantTurn 拼接同一回合的正文与工具调用, 形态冲突时放弃。
func mergeAssistantTurn(previous, next string) (string, bool) {
	content, ok := mergeAssistantContent(gjson.Get(previous, "content"), gjson.Get(next, "content"))
	if !ok {
		return "", false
	}
	out := []byte(previous)
	if content != "" {
		updated, err := sjson.SetRawBytes(out, "content", []byte(content))
		if err != nil {
			return "", false
		}
		out = updated
	}
	// 旧版 function_call 最多一条, 两侧都有则放弃合并
	previousCall := gjson.Get(previous, "function_call")
	nextCall := gjson.Get(next, "function_call")
	if previousCall.Exists() && nextCall.Exists() {
		return "", false
	}
	if !previousCall.Exists() && nextCall.Exists() {
		updated, err := sjson.SetRawBytes(out, "function_call", []byte(nextCall.Raw))
		if err != nil {
			return "", false
		}
		out = updated
	}
	calls := make([]string, 0, 4)
	for _, call := range gjson.Get(previous, "tool_calls").Array() {
		calls = append(calls, call.Raw)
	}
	for _, call := range gjson.Get(next, "tool_calls").Array() {
		calls = append(calls, call.Raw)
	}
	if len(calls) > 0 {
		updated, err := sjson.SetRawBytes(out, "tool_calls", []byte("["+strings.Join(calls, ",")+"]"))
		if err != nil {
			return "", false
		}
		out = updated
	}
	// 推理内容只留一份, 缺的一方补上
	if !gjson.GetBytes(out, "reasoning_content").Exists() {
		if reasoning := gjson.Get(next, "reasoning_content"); reasoning.Exists() {
			updated, err := sjson.SetRawBytes(out, "reasoning_content", []byte(reasoning.Raw))
			if err != nil {
				return "", false
			}
			out = updated
		}
	}
	return string(out), true
}

// mergeAssistantContent 合并两段正文, 形态不一致时报告不可合并。
func mergeAssistantContent(left, right gjson.Result) (string, bool) {
	blank := func(r gjson.Result) bool { return !r.Exists() || r.Type == gjson.Null }
	switch {
	case blank(left) && blank(right):
		return "", true
	case blank(left):
		return right.Raw, true
	case blank(right):
		return left.Raw, true
	case left.Type == gjson.String && right.Type == gjson.String:
		merged, err := json.Marshal(joinBlocks(left.Str, right.Str))
		if err != nil {
			return "", false
		}
		return string(merged), true
	case left.IsArray() && right.IsArray():
		parts := make([]string, 0, len(left.Array())+len(right.Array()))
		for _, block := range left.Array() {
			parts = append(parts, block.Raw)
		}
		for _, block := range right.Array() {
			parts = append(parts, block.Raw)
		}
		return "[" + strings.Join(parts, ",") + "]", true
	default:
		return "", false
	}
}

// OnOutboundRawError 保留上游错误状态码携带的原始正文。
func (m *conversionMiddleware) OnOutboundRawError(_ context.Context, err error) {
	var failure *httpclient.Error
	if errors.As(err, &failure) {
		m.rawBody = errBodySnippet(failure.Body)
	}
}

// OnOutboundRawResponse 保留上游成功响应的诊断片段, 供后续转换或终态校验失败时嵌入错误;
// 只截断保存片段而非整包克隆, 避免成功路径为诊断常驻一份完整响应副本。
func (m *conversionMiddleware) OnOutboundRawResponse(_ context.Context, response *httpclient.Response) (*httpclient.Response, error) {
	m.rawBody = errBodySnippet(response.Body)
	response.Body = restoreToolAliasesInBody(response.Body, m.toolAliases)
	response.Body = restoreOfficialToolCallsInBody(response.Body, m.officialTools)
	return response, nil
}

// OnOutboundRawStream 在转换前还原工具名。
func (m *conversionMiddleware) OnOutboundRawStream(_ context.Context, events streams.Stream[*httpclient.StreamEvent]) (streams.Stream[*httpclient.StreamEvent], error) {
	events = &stickyEOFStream{inner: events}
	if len(m.officialTools) == 0 {
		if len(m.toolAliases) == 0 {
			return events, nil
		}
		return &toolAliasStream{inner: events, aliases: m.toolAliases}, nil
	}
	return &officialToolStream{inner: events, aliases: m.toolAliases, official: m.officialTools}, nil
}

// OnOutboundLlmResponse 取得非流式用量与终止原因, 并在回转客户端协议前校验上游终态与终止原因白名单。
func (m *conversionMiddleware) OnOutboundLlmResponse(_ context.Context, response *llm.Response) (*llm.Response, error) {
	if err := validateResponse(m.format, response); err != nil {
		return nil, err
	}
	m.usage = response.Usage
	m.terminal = unifiedFinishReason(response)
	return response, nil
}

// sendConverted 经 axonhub pipeline 把客户端请求转换成渠道协议后请求上游, 响应再转换回客户端协议。
// randomValue 为请求级一次性解析的随机头值, 同一请求的普通动态头与所有重试复用此值。
// identity 可选, 是本轮上游调用使用的 OpenCode session/project。
// prompt_cache_key 从当前 raw.Body 读取。调用方必须传入脱敏之后的正文, 不得回写脱敏前原文。
func sendConverted(ctx context.Context, format llm.APIFormat, raw *httpclient.Request, channel model.Channel, outbound transformer.Outbound, streaming bool, randomValue string, identity ...opencodeRequestIdentity) (*upstreamResponse, error) {
	// 协议转换追踪: 关闭时仅一次缓存查询即短路, 不创建 ConvTrace, 不捕获转换体, 零开销。
	traceOn := convTraceOn()
	var ct *ConvTrace
	if traceOn {
		ct = beginConvTrace(format, channel, raw.Body)
	}
	convStart := time.Now()

	// 渠道整体并发上限: 发起上游前领取槽位并把释放函数交给 upstreamResponse 持有。
	// 流式响应必须覆盖窗口预读和剩余事件流的完整生命周期; 非流式响应在完整解析后立即释放。
	releaseConcurrency, err := acquireChannelConcurrency(ctx, channel.ID, channel.MaxConcurrent)
	if err != nil {
		return nil, err
	}

	var inbound transformer.Inbound
	switch format {
	case llm.APIFormatOpenAIResponse:
		inbound = responses.NewInboundTransformer()
	case llm.APIFormatAnthropicMessage:
		inbound = anthropic.NewInboundTransformer()
	default:
		inbound = openai.NewInboundTransformer()
	}

	client, err := channelHTTPClient(&channel)
	if err != nil {
		releaseConcurrency()
		return nil, err
	}
	if !streaming {
		client = withResponseBodyLimit(client, maxRelayResponseBodyBytes)
	}
	requestIdentity := opencodeRequestIdentity{}
	if len(identity) > 0 {
		requestIdentity = identity[0]
	}
	middleware := &conversionMiddleware{
		channel:         channel,
		format:          outbound.APIFormat(),
		randomValue:     randomValue,
		opencodeSession:   requestIdentity.SessionID,
		opencodeProjectID: requestIdentity.ProjectID,
		opencodeFreshSession: requestIdentity.FreshSession,
		promptCacheKey:  promptCacheKeyFromClient(raw.Body),
		traceEnabled:    traceOn,
	}
	requestCopy := *raw
	raw = &requestCopy
	var identityAliases *opencodeAliasState
	if isChatFormat(format) && isOpencodeFreeModel(channel, bodyModelName(raw.Body)) {
		middleware.opencodeEnvironment = resolveOpencodeClientEnv(raw.Body, formatToProtocol(format))
		middleware.toolSchemas = opencodeToolSchemaSnapshot(raw.Body, format)
		raw.Body, identityAliases, err = applyOpencodeAlias(raw.Body, format)
		if err != nil {
			releaseConcurrency()
			return nil, err
		}
	}
	processor := pipeline.NewFactory(httpclient.NewHttpClientWithClient(client)).Pipeline(
		inbound,
		outbound,
		pipeline.WithMiddlewares(middleware),
	)
	// OpenCode Zen 免费档非流式折叠: 客户端(Anthropic/Responses)请求非流式、且目标是免费档模型时,
	// 把客户端正文置为流式, 让 pipeline 以流式驱动上游并返回事件流, 稍后聚合回非流式正文。
	// 免费档只接受 Agent 形态的流式请求, 非流式直连必然 403 FreeTierError。
	collapse := !streaming && isChatFormat(outbound.APIFormat()) && isOpencodeFreeModel(channel, bodyModelName(raw.Body))
	if collapse {
		raw.Body, err = sjson.SetBytes(raw.Body, "stream", true)
		if err != nil {
			releaseConcurrency()
			return nil, fmt.Errorf("enable opencode upstream stream: %w", err)
		}
	}
	result, err := processor.Process(ctx, raw)
	if traceOn && ct != nil {
		ct.Elapsed = time.Since(convStart)
		finishConvTrace(ct, middleware.convertedRequestBody, err)
	}
	if err != nil {
		releaseConcurrency()
		if len(middleware.rawBody) > 0 {
			return nil, fmt.Errorf("%w: %s", err, middleware.rawBody)
		}
		return nil, err
	}
	if collapse {
		// 与流式分支相同的窗口预读校验, 再把完整事件流折叠成非流式正文。
		events := result.EventStream
		window, ended, terminated, err := readStreamWindow(ctx, format, inbound, events)
		if err != nil {
			_ = events.Close()
			releaseConcurrency()
			return nil, err
		}
		resp := &upstreamResponse{events: events, window: window, last: ended, terminated: terminated, release: releaseConcurrency}
		applyToolAliasRestore(resp, middleware.toolAliases)
		body, usage, err := collapseOpencodeFreeStream(ctx, format, resp)
		resp.Close()
		if err != nil {
			return nil, err
		}
		if err := validateCollapsedFreeBody(format, body, usage); err != nil {
			return nil, fmt.Errorf("%w: %s", err, middleware.rawBody)
		}
		return finishOpencodeResponse(&upstreamResponse{body: body, usage: usage, release: releaseConcurrency}, format, identityAliases)
	}
	if !streaming {
		// 输出 token 明确为 0 的响应按无效处理, 在提交前换目标重试;
		// 截断/工具调用等合法空输出终态放行交付。
		if err := validateRoundUsage(middleware.usage, middleware.terminal); err != nil {
			releaseConcurrency()
			return nil, fmt.Errorf("%w: %s", err, middleware.rawBody)
		}
		// 思考-only 空回答轮次(stop 终态但只有推理内容)同样在提交前整轮判无效换目标重试。
		if err := validateRoundAnswer(format, result.Response.Body); err != nil {
			releaseConcurrency()
			return nil, fmt.Errorf("%w: %s", err, middleware.rawBody)
		}
		if err := validateToolCallArguments(format, result.Response.Body); err != nil {
			releaseConcurrency()
			return nil, fmt.Errorf("%w: %s", err, middleware.rawBody)
		}
		// pipeline 输出的响应体是本请求的独立缓冲, 直接移交所有权, 不再整包克隆。
		return finishOpencodeResponse(&upstreamResponse{body: result.Response.Body, usage: middleware.usage, release: releaseConcurrency}, format, identityAliases)
	}

	events := result.EventStream
	window, ended, terminated, err := readStreamWindow(ctx, format, inbound, events)
	if err != nil {
		_ = events.Close()
		releaseConcurrency()
		return nil, err
	}
	return finishOpencodeResponse(&upstreamResponse{events: events, window: window, last: ended, terminated: terminated, release: releaseConcurrency}, format, identityAliases)
}

// readStreamWindow 预读流式事件直到出现首个内容承载信号(提交点)或流结束(有效性窗口关闭)。
// 返回的窗口内事件按序写给客户端; ended 为 true 表示事件流已在窗口内耗尽;
// terminated 为 true 表示窗口内出现了协议终止事件。
// 窗口内任一事件携带白名单之外的异常终止原因时返回包装 errAbnormalFinish 的错误:
// 本轮尚未写给客户端, 可安全换目标重试, 异常原因不会到达下游。
// 流耗尽且聚合用量明确为 0 时返回 errZeroOutput, 本轮尚未写给客户端, 可安全换目标重试。
// 流在任何内容信号与协议终止事件之前耗尽(ended 且未 terminated)时返回包装 errStreamEarlyEof 的错误:
// 上游提前 EOF 属于异常中断, 本轮尚未写给客户端, 按可重试失败处理而不是把空流交付给客户端。
// 窗口内出现终止事件但全程无内容信号且无白名单内非空终止原因时:
// Responses 正常完成事件返回 errEmptyCompletion, 属于协议层空完成而非传输 EOF;
// 其他协议转换 pipeline 的 outbound transformer 会向流追加合成终止事件(如 Anthropic 的 DoneResponse / [DONE]) ,
// 上游返回 0 字节 SSE 时该合成事件成为唯一事件, 仍返回 errStreamEarlyEof 以触发一次免费重试。
// 豁免: 上游已发白名单内的非空终止原因(OpenAI Chat 的 finish_reason / Anthropic 的 stop_reason)时,
// 即使无内容也视为合法的空完成(模型主动停止), 不拦截以免对合法空响应误判失败。
// 用量缺失或聚合失败时不做判定, 与"只认明确上报的 0"的口径一致。
// 窗口内累计事件数/字节数超过 streamWindowMaxEvents/streamWindowMaxBytes 时返回
// errStreamWindowBudgetExceeded: 首个内容信号前的结构帧通常只有 1-3 个, 超过固定预算
// 说明上游在持续发送无内容事件(心跳/keepalive/空 ping), 本轮尚未写给客户端, 可安全换目标重试。
// 失败返回的错误携带 streamWindowError 诊断载体, 保留脱敏且限量的事件类型、输出项类型/数量与用量。
func readStreamWindow(ctx context.Context, format llm.APIFormat, inbound transformer.Inbound, events streams.Stream[*httpclient.StreamEvent]) ([]*httpclient.StreamEvent, bool, bool, error) {
	var window []*httpclient.StreamEvent
	var windowedBytes int
	sawContent := false    // 窗口内是否出现过任何内容承载信号(文本增量/工具调用/推理内容)
	sawFinishSeen := false // 窗口内是否出现过白名单内的非空终止原因(finish_reason/stop_reason)
	for events.Next() {
		event := events.Current()
		if event == nil || len(event.Data) == 0 {
			continue
		}
		windowedBytes += len(event.Data)
		if len(window)+1 > streamWindowMaxEvents || windowedBytes > streamWindowMaxBytes {
			return nil, false, false, wrapStreamWindowError(fmt.Errorf("%w: windowed %d events / %d bytes", errStreamWindowBudgetExceeded, len(window)+1, windowedBytes), window, event)
		}
		// 单次解码取得全部判定(终止/错误/异常终止原因/内容信号), 窗口期避免同一事件反复解析。
		verdict := analyzeStreamEvent(format, event)
		if verdict.inspectErr != nil {
			return nil, false, false, wrapStreamWindowError(fmt.Errorf("%w: %s", verdict.inspectErr, errBodySnippet(event.Data)), window, event)
		}
		if verdict.abnormalErr != nil {
			return nil, false, false, wrapStreamWindowError(fmt.Errorf("%w: %s", verdict.abnormalErr, errBodySnippet(event.Data)), window, event)
		}
		window = append(window, event)
		if verdict.hasContent {
			sawContent = true
		}
		if verdict.finishSeen {
			sawFinishSeen = true
		}
		if verdict.terminal {
			// 先检查上游是否明确上报了 0 输出用量(errZeroOutput), 该错误比空完成更具体,
			// 需在合成终止事件拦截之前返回以保留正确的错误分类。
			if uerr := rejectZeroOutput(ctx, format, inbound, window); uerr != nil {
				return nil, false, false, wrapStreamWindowError(uerr, window, nil)
			}
			// 终止事件前未出现任何内容信号且未出现白名单内的非空终止原因:
			// 上游返回了空流(0 字节 SSE), 转换 pipeline 的 outbound transformer 会
			// 追加合成终止事件(如 [DONE]/DoneResponse), 使空流看起来像正常结束。
			// rejectZeroOutput 此时因 usage 为 nil 已放行, 需在此拦截并触发重试或失败,
			// 而不是把空响应当成功交付给客户端。
			// 豁免: 上游已发白名单内的非空终止原因(finish_reason/stop_reason)时, 即使无内容
			// 也视为合法的空完成(模型主动停止), 不拦截以免对合法空响应误判失败。
			if !sawContent && !sawFinishSeen {
				if format == llm.APIFormatOpenAIResponse {
					return nil, false, false, wrapStreamWindowError(fmt.Errorf("%w: terminal event without preceding content, %d windowed event(s)", errEmptyCompletion, len(window)), window, nil)
				}
				tail := errBodySnippet(event.Data)
				return nil, false, false, wrapStreamWindowError(fmt.Errorf("%w: terminal event without preceding content or finish signal, %d windowed event(s), tail: %s", errStreamEarlyEof, len(window), tail), window, nil)
			}
			return window, true, true, nil
		}
		if verdict.hasContent {
			return window, false, false, nil
		}
	}
	if err := events.Err(); err != nil {
		return nil, false, false, wrapStreamWindowError(err, window, nil)
	}
	// 走到这里说明流已耗尽且从未出现内容信号与协议终止事件: 提前 EOF, 整轮判失败。
	// 该形态下不存在"聚合出合法空终止终态"的交付口径, 直接以哨兵错误换目标或免费重试。
	tail := ""
	if len(window) > 0 {
		tail = errBodySnippet(window[len(window)-1].Data)
	}
	return nil, false, false, wrapStreamWindowError(fmt.Errorf("%w: upstream closed the stream after %d windowed event(s), tail: %s", errStreamEarlyEof, len(window), tail), window, nil)
}

const (
	streamDiagnosticEventTypeLimit  = 64
	streamDiagnosticOutputTypeLimit = 32
	streamDiagnosticLabelLimit      = 64
	streamDiagnosticRawLabelLimit   = 96
)

type streamWindowError struct {
	err         error
	Diagnostics StreamDiagnostics
}

func (e *streamWindowError) Error() string { return e.err.Error() }

func (e *streamWindowError) Unwrap() error { return e.err }

func streamDiagnosticLabel(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	raw = truncateUTF8Bytes(raw, streamDiagnosticRawLabelLimit)
	raw = op.RedactSensitiveText(raw)
	return truncateUTF8Bytes(raw, streamDiagnosticLabelLimit)
}

func collectStreamDiagnostics(window []*httpclient.StreamEvent, current *httpclient.StreamEvent) StreamDiagnostics {
	var diagnostics StreamDiagnostics
	outputTypes := make(map[string]struct{})
	addOutputType := func(raw string) {
		label := streamDiagnosticLabel(raw)
		if label == "" {
			return
		}
		if _, seen := outputTypes[label]; seen {
			return
		}
		if len(diagnostics.OutputItemTypes) >= streamDiagnosticOutputTypeLimit {
			diagnostics.OutputItemTypesTruncated = true
			return
		}
		outputTypes[label] = struct{}{}
		diagnostics.OutputItemTypes = append(diagnostics.OutputItemTypes, label)
	}
	consume := func(event *httpclient.StreamEvent) {
		if event == nil || len(event.Data) == 0 {
			return
		}
		eventType := gjson.GetBytes(event.Data, "type").String()
		if eventType == "" {
			eventType = event.Type
		}
		label := streamDiagnosticLabel(eventType)
		if label == "" {
			label = "<empty>"
		}
		if len(diagnostics.EventTypes) < streamDiagnosticEventTypeLimit {
			diagnostics.EventTypes = append(diagnostics.EventTypes, label)
		} else {
			diagnostics.EventTypesTruncated = true
			diagnostics.EventTypes[streamDiagnosticEventTypeLimit-1] = label
		}
		switch eventType {
		case "response.output_item.added", "response.output_item.done", "output_item.added", "output_item.done":
			addOutputType(gjson.GetBytes(event.Data, "item.type").String())
		case "response.completed":
			if output := gjson.GetBytes(event.Data, "response.output"); output.IsArray() {
				items := output.Array()
				diagnostics.OutputCount = len(items)
				for _, item := range items {
					addOutputType(item.Get("type").String())
				}
			}
		}
		// 任意事件携带的 item.type 都纳入诊断, 不只限官方 output_item 事件。
		if itemType := gjson.GetBytes(event.Data, "item.type").String(); itemType != "" {
			addOutputType(itemType)
		}
		if usage := gjson.GetBytes(event.Data, "response.usage"); usage.Exists() && usage.IsObject() {
			diagnostics.Usage = &StreamUsageDiagnostics{
				InputTokens:  usage.Get("input_tokens").Int(),
				OutputTokens: usage.Get("output_tokens").Int(),
				TotalTokens:  usage.Get("total_tokens").Int(),
			}
		}
	}
	for _, event := range window {
		consume(event)
	}
	consume(current)
	return diagnostics
}

func wrapStreamWindowError(err error, window []*httpclient.StreamEvent, current *httpclient.StreamEvent) error {
	if err == nil {
		return nil
	}
	return &streamWindowError{err: err, Diagnostics: collectStreamDiagnostics(window, current)}
}

// errBodySnippetLimit 错误文本中允许嵌入的上游报文片段上限(字节):
// 错误会进入请求状态 r.Error 并随状态流广播给全部观察者, 完整响应体(可达数 MB)
// 一旦嵌入会以 MB 级字符串在内存与 SSE 扇出中反复复制, 截断到诊断够用的片段即可。
const errBodySnippetLimit = 8 * 1024

// streamWindowMaxEvents / streamWindowMaxBytes 是有效性窗口预读阶段的安全预算:
// 首个内容信号出现前的结构帧通常只有 1-3 个(message_start/content_block_start 等),
// 超过该预算说明上游在持续发送无内容事件(心跳/keepalive/空 ping), 本轮尚未写给客户端,
// 可安全换目标重试。预算足够宽松以容纳任意正常协议的前导帧序列, 只拦截异常/恶意上游。
const (
	streamWindowMaxEvents = 4096
	streamWindowMaxBytes  = 8 * 1024 * 1024 // 8 MiB
)

// readUpstreamErrorBody 只保留有限诊断内容，避免异常上游用超大错误体占满 relay 内存。
// 多读一个字节用于判断是否发生截断；错误文本最终仍由 errBodySnippet 做 UTF-8 截断。
func readUpstreamErrorBody(body io.Reader) ([]byte, error) {
	limited := io.LimitReader(body, errBodySnippetLimit+1)
	data, err := io.ReadAll(limited)
	if len(data) > errBodySnippetLimit {
		data = append(data[:errBodySnippetLimit], []byte("...[truncated]")...)
	}
	return data, err
}

// errBodySnippet 把上游报文截断为诊断片段(UTF-8 边界安全), 供错误文本嵌入。
func errBodySnippet(data []byte) string {
	return truncateUTF8Bytes(string(data), errBodySnippetLimit)
}

// rejectZeroOutput 在有效性窗口内出现协议终止事件后判定是否为零输出响应:
// 仅当上游明确上报 output==0 且聚合出的终止原因不在合法空输出终态白名单内时判无效。
func rejectZeroOutput(ctx context.Context, format llm.APIFormat, inbound transformer.Inbound, window []*httpclient.StreamEvent) error {
	if len(window) == 0 {
		return errors.New("upstream stream ended without events")
	}
	body, meta, err := inbound.AggregateStreamChunks(context.WithoutCancel(ctx), window)
	if err != nil {
		// 聚合失败无法证明输出为零, 不触发重试。
		return nil
	}
	if uerr := validateRoundUsage(meta.Usage, gjson.GetBytes(body, "choices.0.finish_reason").String()); uerr != nil {
		return fmt.Errorf("%w: %s", uerr, errBodySnippet(window[len(window)-1].Data))
	}
	return nil
}
