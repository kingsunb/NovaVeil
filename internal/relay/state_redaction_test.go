package relay

import (
	"errors"
	"strings"
	"testing"

	"github.com/kingsunb/NovaVeil/internal/model"
)

func TestConversationOmitsRequestBeforeMask(t *testing.T) {
	setupFailoverTest(t)
	stubFailureRing(t)
	previous := captureConversation
	var captured []model.ConversationRecord
	captureConversation = func(record model.ConversationRecord) {
		captured = append(captured, record)
	}
	t.Cleanup(func() { captureConversation = previous })

	const raw = `{"messages":[{"role":"user","content":"secret-before-mask"}]}`
	failed := newRequestState("conv-before-mask", raw, "", "", "")
	failed.markFailed(errors.New("mask config invalid"), "", nil)
	if len(captured) != 1 || captured[0].RawRequest != "" {
		t.Fatalf("脱敏前失败不应留存请求体: %+v", captured)
	}
	if failed.body != "" {
		t.Fatalf("脱敏前失败的状态不应保留原始请求体: %q", failed.body)
	}

	const masked = `{"messages":[{"role":"user","content":"{{REDACTED_API_KEY_aaaaaa}}"}]}`
	finished := newRequestState("conv-after-mask", raw, "", "", "")
	finished.applyMaskResult(masked, nil, false)
	finished.markSucceeded("{}", nil)
	if len(captured) != 2 || captured[1].RawRequest != masked {
		t.Fatalf("脱敏后应留存占位符请求体: %+v", captured)
	}
	if strings.Contains(captured[1].RawRequest, "secret-before-mask") {
		t.Fatalf("对话留存不应包含原始明文: %q", captured[1].RawRequest)
	}
}

func TestMarkFailedKeepsRawErrorForAdmin(t *testing.T) {
	setupFailoverTest(t)
	stubFailureRing(t)

	request := newRequestState("redact-group", "{}", "", "", "")
	mu.Lock()
	delete(requests, request.ID)
	mu.Unlock()

	err := errors.New(`upstream 401: Authorization: Bearer sk-live-secret api_key=plain-secret`)
	request.markFailed(err, "", nil)
	if request.Class != ClassifyError(err) {
		t.Fatalf("分类应基于原始错误, got %q", request.Class)
	}
	if !strings.Contains(request.Error, "sk-live-secret") || !strings.Contains(request.Error, "plain-secret") {
		t.Fatalf("后台失败原文应保留完整错误: %s", request.Error)
	}
}

func TestMarkCanceledKeepsRawErrorForAdmin(t *testing.T) {
	setupFailoverTest(t)

	request := newRequestState("redact-cancel-group", "{}", "", "", "")
	mu.Lock()
	delete(requests, request.ID)
	mu.Unlock()

	request.markCanceled(errors.New("client closed: token=plain-secret"), "", nil)
	if !strings.Contains(request.Error, "plain-secret") {
		t.Fatalf("后台取消原文应保留完整错误: %s", request.Error)
	}
}

func TestFinishRoundKeepsRawErrorForAdmin(t *testing.T) {
	request := newRequestState("redact-round-group", "{}", "", "", "")
	mu.Lock()
	delete(requests, request.ID)
	mu.Unlock()

	request.finishRound(AttemptFailed, ErrClassUpstream, "Authorization: Bearer sk-round-secret")
	if !strings.Contains(request.Error, "sk-round-secret") {
		t.Fatalf("后台中间态原文应保留完整错误: %s", request.Error)
	}
}

func TestDownstreamErrorTextRedacts(t *testing.T) {
	got := downstreamErrorText(errors.New(`upstream 401: Authorization: Bearer sk-live-secret api_key=plain-secret`))
	if strings.Contains(got, "sk-live-secret") || strings.Contains(got, "plain-secret") {
		t.Fatalf("下游错误文本仍含敏感值: %s", got)
	}
	if !strings.Contains(got, "[REDACTED]") {
		t.Fatalf("下游错误文本应保留脱敏占位: %s", got)
	}
}
