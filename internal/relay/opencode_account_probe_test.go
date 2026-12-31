package relay

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/kingsunb/NovaVeil/internal/db"
	"github.com/kingsunb/NovaVeil/internal/helper"
	"github.com/kingsunb/NovaVeil/internal/model"
	"github.com/kingsunb/NovaVeil/internal/op"
	"github.com/looplj/axonhub/llm"
	"github.com/tidwall/gjson"
)

func probeChatOKBody() []byte {
	return []byte(`{"choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":20,"completion_tokens":1,"total_tokens":21}}`)
}

// ocProbeProjectPattern 是体检项目号的形态: 40 位小写 hex。
var ocProbeProjectPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)

// TestProbeOpencodeAccountsClassifiesAndSeedsPool 验证批量体检的三类结论与池回填:
// 健康→verified 入池优先复用; 403→24h 冷却; 其余非 2xx 归为失败不冷却。

// ocProbePinQuestion 测试内锁定单一体检问题, 保持端到端断言确定性。
func ocProbePinQuestion(t *testing.T) {
	t.Helper()
	questions := ocProbeQuestions
	ocProbeQuestions = []string{defaultTestMessage}
	t.Cleanup(func() { ocProbeQuestions = questions })
}

func TestProbeOpencodeAccountsClassifiesAndSeedsPool(t *testing.T) {
	ocProbePinQuestion(t)
	setupFailoverTest(t)
	probe := newOpencodeProxyProbe(t, func(account string) (int, []byte) {
		if strings.HasSuffix(account, "bad") {
			return http.StatusForbidden, []byte(`{"error":{"message":"FreeTierError"}}`)
		}
		if strings.HasSuffix(account, "down") {
			return http.StatusBadGateway, []byte(`{"error":{"message":"upstream down"}}`)
		}
		return http.StatusOK, probeChatOKBody()
	})
	channel := createOpencodeProxyTestChannel(t, probe.template)

	report, err := ProbeOpencodeAccounts(context.Background(), channel.ID, "",
		[]string{"user_good", "user_good", "user_bad", "user_down"}, 0, 4, 0, "")
	if err != nil {
		t.Fatalf("批量体检失败: %v", err)
	}
	if report.Summary.Total != 3 || report.Summary.Healthy != 1 ||
		report.Summary.Rejected != 1 || report.Summary.Failed != 1 {
		t.Fatalf("汇总异常: %+v", report.Summary)
	}
	byAccount := make(map[string]AccountProbeResult, len(report.Results))
	for _, result := range report.Results {
		byAccount[result.Account] = result
	}
	good, ok := byAccount["user_good"]
	if !ok || good.Outcome != ocProbeOutcomeHealthy || good.Status != http.StatusOK {
		t.Fatalf("user_good 应为 healthy/200: %+v", good)
	}
	bad := byAccount["user_bad"]
	if bad.Outcome != ocProbeOutcomeRejected || bad.Status != http.StatusForbidden {
		t.Fatalf("user_bad 应为 rejected/403: %+v", bad)
	}
	down := byAccount["user_down"]
	if down.Outcome != ocProbeOutcomeError || down.Status != http.StatusBadGateway {
		t.Fatalf("user_down 应为 error/502: %+v", down)
	}

	snapshot := opencodeProxyPoolSnapshot(t, channel.ID)
	goodState, ok := snapshot["user_good"]
	if !ok || !goodState.verified || !goodState.cooldownUntil.IsZero() {
		t.Fatalf("user_good 应 verified 且无冷却: %+v", goodState)
	}
	badState, ok := snapshot["user_bad"]
	if !ok || !time.Now().Before(badState.cooldownUntil) {
		t.Fatalf("user_bad 应进入冷却: %+v", badState)
	}
	if downState, exists := snapshot["user_down"]; exists {
		// 生成账号落账后是池的普通候选: 基础设施失败只影响授信与冷却, 不应被标记 verified。
		if downState.verified || !downState.cooldownUntil.IsZero() {
			t.Fatalf("user_down 不应被授信或冷却: %+v", downState)
		}
	}
}

// 体检单次 429 只计一次
func TestProbeOpencodeAccount429CountsOnce(t *testing.T) {
	ocProbePinQuestion(t)
	setupFailoverTest(t)
	probe := newOpencodeProxyProbe(t, func(string) (int, []byte) {
		return http.StatusTooManyRequests, []byte(`{"error":{"message":"rate limited"}}`)
	})
	channel := createOpencodeProxyTestChannel(t, probe.template)
	t.Cleanup(func() { ocProxyPools.Delete(channel.ID) })

	report, err := ProbeOpencodeAccounts(context.Background(), channel.ID, "", []string{"user_limited"}, 0, 1, 0, "")
	if err != nil {
		t.Fatalf("批量体检失败: %v", err)
	}
	if len(report.Results) != 1 || report.Results[0].Status != http.StatusTooManyRequests || report.Results[0].Outcome != ocProbeOutcomeRejected {
		t.Fatalf("体检结论应为 rejected/429: %+v", report.Results)
	}
	state, ok := opencodeProxyPoolSnapshot(t, channel.ID)["user_limited"]
	if !ok {
		t.Fatal("被限速账号应留在池内")
	}
	if state.rateLimitCount != 1 {
		t.Fatalf("单次体检 429 应只计一次, 实际 %d", state.rateLimitCount)
	}
	assertOpencodeProxyCooldownDuration(t, state.cooldownUntil, ocProxy429FirstCooldown)
	var persisted model.OpencodeProxyAccount
	waitFor(t, 2*time.Second, func() bool {
		rows, loadErr := op.LoadOpencodeProxyAccounts(channel.ID)
		if loadErr != nil {
			return false
		}
		for _, row := range rows {
			if row.Account == "user_limited" {
				persisted = row
				return !row.CooldownUntil.IsZero()
			}
		}
		return false
	})
	if persisted.RateLimitCount != 1 {
		t.Fatalf("落库 429 计数应为 1, 实际 %d", persisted.RateLimitCount)
	}
	assertOpencodeProxyCooldownDuration(t, persisted.CooldownUntil, ocProxy429FirstCooldown)
}

// TestProbeOpencodeAccountsGenerateAndValidate 验证随机生成模式与入参校验。
func TestProbeOpencodeAccountsGenerateAndValidate(t *testing.T) {
	ocProbePinQuestion(t)
	setupFailoverTest(t)
	probe := newOpencodeProxyProbe(t, func(string) (int, []byte) {
		return http.StatusOK, probeChatOKBody()
	})
	channel := createOpencodeProxyTestChannel(t, probe.template)

	report, err := ProbeOpencodeAccounts(context.Background(), channel.ID, "", nil, 3, 3, 0, "")
	if err != nil {
		t.Fatalf("生成模式体检失败: %v", err)
	}
	if report.Summary.Total != 3 || report.Summary.Healthy != 3 {
		t.Fatalf("生成 3 个账号应全部健康: %+v", report.Summary)
	}
	pattern := regexp.MustCompile(`^opencode[0-9a-f]{8}$`)
	seen := make(map[string]bool, 3)
	for _, result := range report.Results {
		if !pattern.MatchString(result.Account) {
			t.Fatalf("生成账号格式异常: %q", result.Account)
		}
		if seen[result.Account] {
			t.Fatalf("生成账号重复: %q", result.Account)
		}
		seen[result.Account] = true
	}

	if _, err := ProbeOpencodeAccounts(context.Background(), channel.ID, "", []string{"bad account!"}, 0, 0, 0, ""); err == nil {
		t.Fatal("含空格账号应被拒绝")
	}
	if _, err := ProbeOpencodeAccounts(context.Background(), channel.ID, "", make([]string, ocProbeMaxAccounts+1), 0, 0, 0, ""); err == nil {
		t.Fatal("超过单次上限应被拒绝")
	}

	bare := createIntegrationChannel(t, "account-probe-no-proxy", model.ChannelProviderOpenAI, "http://opencode.test/v1", "plain-model")
	if _, err := ProbeOpencodeAccounts(context.Background(), bare.ID, "", nil, 0, 0, 0, ""); err == nil {
		t.Fatal("非 {account} 代理渠道应被拒绝")
	}
}

// TestPrepareAccountProbeKeyedUsesKeyID 验证 keyed 渠道账号固定为 Key.ID, 且忽略生成参数。
func TestPrepareAccountProbeKeyedUsesKeyID(t *testing.T) {
	setupFailoverTest(t)
	probe := newOpencodeProxyProbe(t, func(string) (int, []byte) {
		return http.StatusOK, probeChatOKBody()
	})
	channel := createOpencodeProxyTestChannel(t, probe.template,
		model.ChannelKey{Key: "sk-a"},
		model.ChannelKey{Key: "sk-b"},
	)
	if len(channel.Keys) != 2 {
		t.Fatalf("测试渠道密钥数量异常: %+v", channel.Keys)
	}
	keyA := channel.Keys[0].ID
	keyB := channel.Keys[1].ID
	if err := db.GetDB().Model(&model.Channel{}).Where("id = ?", channel.ID).
		Updates(map[string]any{"keyed": true, "key": ""}).Error; err != nil {
		t.Fatalf("标记 keyed 渠道失败: %v", err)
	}
	if err := op.InitCache(); err != nil {
		t.Fatalf("刷新渠道缓存失败: %v", err)
	}
	plan, err := prepareAccountProbe(context.Background(), channel.ID, keyA, []string{"attacker"}, 5, "")
	if err != nil {
		t.Fatalf("准备 keyed 体检失败: %v", err)
	}
	if len(plan.accounts) != 1 || plan.accounts[0] != keyA {
		t.Fatalf("keyed 账号应固定为 Key.ID: %+v", plan.accounts)
	}
	rowsA, err := op.LoadOpencodeProxyAccountsForKey(channel.ID, keyA)
	if err != nil {
		t.Fatalf("读取 key-a 台账失败: %v", err)
	}
	if len(rowsA) != 1 || rowsA[0].Account != keyA {
		t.Fatalf("key-a 台账应只有固定账号: %+v", rowsA)
	}
	rowsB, err := op.LoadOpencodeProxyAccountsForKey(channel.ID, keyB)
	if err != nil {
		t.Fatalf("读取 key-b 台账失败: %v", err)
	}
	if len(rowsB) != 0 {
		t.Fatalf("未体检的 key-b 不应落账: %+v", rowsB)
	}
}

// 最近体检被拒覆盖旧成功, 冷却后仍不可用。
func TestOcAccountLedgerStateRejectedAfterSuccess(t *testing.T) {
	now := time.Now()
	row := model.OpencodeProxyAccount{
		Account:          "acct",
		LastSuccessAt:    now.Add(-time.Minute),
		LastProbeAt:      now,
		LastProbeOutcome: model.OpencodeAccountOutcomeRejected,
	}
	if got := ocAccountLedgerState(row, now); got != "unusable" {
		t.Fatalf("最近体检被拒应不可用: %s", got)
	}
	row.LastSuccessAt = now.Add(time.Minute)
	row.SuccessCount = 1
	if got := ocAccountLedgerState(row, now); got != "usable" {
		t.Fatalf("体检后成功应恢复可用: %s", got)
	}
}

// TestOpencodeAccountLedgerStates 验证台账状态派生、筛选与删除:
// 网络错误同时计入不可用, 之后的真实成功可恢复可用。
func TestOpencodeAccountLedgerStates(t *testing.T) {
	setupFailoverTest(t)
	probe := newOpencodeProxyProbe(t, func(string) (int, []byte) {
		return http.StatusOK, probeChatOKBody()
	})
	channel := createOpencodeProxyTestChannel(t, probe.template)
	now := time.Now()

	if err := op.UpsertOpencodeGeneratedAccounts(channel.ID, []string{"acct_ok", "acct_untested"}); err != nil {
		t.Fatalf("落账失败: %v", err)
	}
	if err := op.SaveOpencodeProbeResult(channel.ID, "acct_ok", model.OpencodeAccountOutcomeHealthy, 200, now); err != nil {
		t.Fatalf("写探测结论失败: %v", err)
	}
	if err := op.SaveOpencodeProxyCooldown(channel.ID, "acct_cooling", now.Add(time.Hour)); err != nil {
		t.Fatalf("写冷却失败: %v", err)
	}
	if err := op.SaveOpencodeProbeResult(channel.ID, "acct_rejected", model.OpencodeAccountOutcomeRejected, 403, now); err != nil {
		t.Fatalf("写探测结论失败: %v", err)
	}
	if err := op.SaveOpencodeProbeResult(channel.ID, "acct_neterr", model.OpencodeAccountOutcomeError, 502, now); err != nil {
		t.Fatalf("写探测结论失败: %v", err)
	}
	if err := op.SaveOpencodeProbeResult(channel.ID, "acct_stale", model.OpencodeAccountOutcomeHealthy, 200, now.Add(-24*time.Hour)); err != nil {
		t.Fatalf("写昨日探测结论失败: %v", err)
	}
	if err := op.SaveOpencodeProbeResult(channel.ID, "acct_today_success", model.OpencodeAccountOutcomeRejected, 403, now.Add(-24*time.Hour)); err != nil {
		t.Fatalf("写昨日探测结论失败: %v", err)
	}
	if err := op.SaveOpencodeProxySuccess(channel.ID, "acct_today_success", now); err != nil {
		t.Fatalf("写今日成功记录失败: %v", err)
	}
	if err := op.SaveOpencodeProxySuccess(channel.ID, "acct_prior_success_neterr", now.Add(-time.Minute)); err != nil {
		t.Fatalf("写网络错误前成功记录失败: %v", err)
	}
	if err := op.SaveOpencodeProbeResult(channel.ID, "acct_prior_success_neterr", model.OpencodeAccountOutcomeError, 0, now); err != nil {
		t.Fatalf("写后续网络错误记录失败: %v", err)
	}
	if err := op.SaveOpencodeProbeResult(channel.ID, "acct_recovered_after_neterr", model.OpencodeAccountOutcomeError, 0, now.Add(-time.Minute)); err != nil {
		t.Fatalf("写网络错误记录失败: %v", err)
	}
	if err := op.SaveOpencodeProxySuccess(channel.ID, "acct_recovered_after_neterr", now); err != nil {
		t.Fatalf("写网络错误后成功记录失败: %v", err)
	}

	ledger, err := ListOpencodeAccountStates(channel.ID, "", "all")
	if err != nil {
		t.Fatalf("读台账失败: %v", err)
	}
	if ledger.Total != 9 || ledger.Usable != 4 || ledger.Unusable != 4 || ledger.Untested != 3 || ledger.ProbeError != 2 {
		t.Fatalf("状态计数异常: %+v", ledger)
	}
	states := make(map[string]string, len(ledger.Items))
	for _, item := range ledger.Items {
		states[item.Account] = item.State
	}
	if states["acct_ok"] != "usable" || states["acct_stale"] != "usable" ||
		states["acct_today_success"] != "usable" || states["acct_recovered_after_neterr"] != "usable" ||
		states["acct_cooling"] != "unusable" || states["acct_rejected"] != "unusable" ||
		states["acct_untested"] != "untested" || states["acct_neterr"] != "error" ||
		states["acct_prior_success_neterr"] != "error" {
		t.Fatalf("状态派生异常: %+v", states)
	}

	filtered, err := ListOpencodeAccountStates(channel.ID, "", "error")
	if err != nil {
		t.Fatalf("筛选失败: %v", err)
	}
	if len(filtered.Items) != 2 || filtered.Items[0].State != "error" || filtered.Items[1].State != "error" {
		t.Fatalf("error 筛选异常: %+v", filtered.Items)
	}

	unusable, err := ListOpencodeAccountStates(channel.ID, "", "unusable")
	if err != nil {
		t.Fatalf("筛选不可用失败: %v", err)
	}
	unusableStates := make(map[string]string, len(unusable.Items))
	for _, item := range unusable.Items {
		unusableStates[item.Account] = item.State
	}
	if len(unusable.Items) != 4 || unusableStates["acct_neterr"] != "error" ||
		unusableStates["acct_prior_success_neterr"] != "error" ||
		unusableStates["acct_rejected"] != "unusable" || unusableStates["acct_cooling"] != "unusable" {
		t.Fatalf("unusable 筛选异常: %+v", unusable.Items)
	}

	untested, err := ListOpencodeAccountStates(channel.ID, "", "untested")
	if err != nil {
		t.Fatalf("筛选失败: %v", err)
	}
	if len(untested.Items) != 3 {
		t.Fatalf("untested 筛选应返回 3 条: %+v", untested.Items)
	}
	for i, account := range []string{"acct_cooling", "acct_stale", "acct_untested"} {
		if untested.Items[i].Account != account {
			t.Fatalf("untested 筛选异常: %+v", untested.Items)
		}
	}

	deleted, err := DeleteOpencodeAccountsFromLedger(channel.ID, "", []string{"acct_untested"})
	if err != nil || deleted != 1 {
		t.Fatalf("删除应移除 1 行: deleted=%d err=%v", deleted, err)
	}
	if ledger2, _ := ListOpencodeAccountStates(channel.ID, "", "all"); ledger2.Total != 8 || ledger2.Untested != 2 {
		t.Fatalf("删除后台账应剩 8 行且今日未测试 2 条: %+v", ledger2)
	}

	// 成功统计: 同一自然日多次成功只累计次数不增天数, 跨自然日天数 +1。
	if err := op.SaveOpencodeProxySuccess(channel.ID, "acct_ok", now); err != nil {
		t.Fatalf("写成功记录失败: %v", err)
	}
	if err := op.SaveOpencodeProxySuccess(channel.ID, "acct_ok", now.Add(time.Minute)); err != nil {
		t.Fatalf("写成功记录失败: %v", err)
	}
	if err := op.SaveOpencodeProxySuccess(channel.ID, "acct_ok", now.Add(25*time.Hour)); err != nil {
		t.Fatalf("写跨天成功记录失败: %v", err)
	}
	rows, err := op.LoadOpencodeProxyAccounts(channel.ID)
	if err != nil {
		t.Fatalf("读台账失败: %v", err)
	}
	for _, row := range rows {
		if row.Account != "acct_ok" {
			continue
		}
		if row.SuccessCount != 3 || row.SuccessDays != 2 {
			t.Fatalf("成功统计异常: count=%d days=%d", row.SuccessCount, row.SuccessDays)
		}
	}
}

// ocProbeExpectedV2Tools 是官方客户端实抓的核心工具名与顺序
// (2026-12-30 按 2.7.0 实抓: 移除 experimental_image_generate 与 webfetch)。
var ocProbeExpectedV2Tools = []string{"edit", "glob", "grep", "question", "read", "shell", "skill", "subagent", "websearch", "write", "execute"}

// topLevelJSONKeys 按出现顺序返回 JSON 对象的顶层键。
func topLevelJSONKeys(t *testing.T, body []byte) []string {
	t.Helper()
	decoder := json.NewDecoder(strings.NewReader(string(body)))
	if _, err := decoder.Token(); err != nil {
		t.Fatalf("解析 JSON 起始符失败: %v", err)
	}
	var keys []string
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			t.Fatalf("解析 JSON 键失败: %v", err)
		}
		keys = append(keys, token.(string))
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			t.Fatalf("解析 JSON 值失败: %v", err)
		}
	}
	return keys
}

// assertClientFormBody 断言体检正文与官方客户端实抓形态一致: 键序、系统提示动态段、
// 全量工具、流式参数与测试消息。
func assertClientFormBody(t *testing.T, body []byte, modelName, displayName string) {
	t.Helper()
	wantKeys := []string{"model", "messages", "tools", "stream", "stream_options", "max_completion_tokens"}
	if keys := topLevelJSONKeys(t, body); strings.Join(keys, ",") != strings.Join(wantKeys, ",") {
		t.Fatalf("键序异常: %v", keys)
	}
	if got := gjson.GetBytes(body, "model").String(); got != modelName {
		t.Fatalf("model 异常: %q", got)
	}
	system := gjson.GetBytes(body, "messages.0.content").String()
	if !strings.Contains(system, "You are an AI agent running in OpenCode") ||
		!strings.Contains(system, "- Name: "+displayName) ||
		!strings.Contains(system, "- Model ID: "+modelName) {
		t.Fatalf("系统提示缺少模型动态段")
	}
	if !regexp.MustCompile(`Today's date: (Sun|Mon|Tue|Wed|Thu|Fri|Sat) (Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec) \d{1,2} \d{4}`).MatchString(system) {
		t.Fatalf("系统提示缺少当日日期: %q", system[len(system)-300:])
	}
	if strings.Contains(system, "{{") {
		t.Fatalf("系统提示存在未替换标记")
	}
	if role := gjson.GetBytes(body, "messages.0.role").String(); role != "system" {
		t.Fatalf("messages.0.role 异常: %q", role)
	}
	if content := gjson.GetBytes(body, "messages.1.content").String(); content != defaultTestMessage {
		t.Fatalf("测试消息异常: %q", content)
	}
	if role := gjson.GetBytes(body, "messages.1.role").String(); role != "user" {
		t.Fatalf("messages.1.role 异常: %q", role)
	}
	wantTools := ocProbeExpectedV2Tools
	var gotTools []string
	for _, tool := range gjson.GetBytes(body, "tools").Array() {
		gotTools = append(gotTools, tool.Get("function.name").String())
	}
	if strings.Join(gotTools, ",") != strings.Join(wantTools, ",") {
		t.Fatalf("工具集异常: %v", gotTools)
	}
	if !gjson.GetBytes(body, "stream").Bool() || !gjson.GetBytes(body, "stream_options.include_usage").Bool() {
		t.Fatalf("流式参数异常")
	}
	if got := gjson.GetBytes(body, "max_completion_tokens").Int(); got != 64000 {
		t.Fatalf("max_completion_tokens 异常: %d", got)
	}
	phrase := "on Linux using bash"
	if runtime.GOOS == "windows" {
		phrase = "on Windows using bash"
	}
	if !strings.Contains(string(body), phrase) {
		t.Fatalf("shell 工具描述平台口径异常")
	}
}

// TestOcProbeRawRequestMatchesRealClient 验证免费档体检请求与官方客户端实抓形态一致。
// 路径带协议族段(官方实抓 POST /inference/openai/v1/...)。
func TestOcProbeRawRequestMatchesRealClient(t *testing.T) {
	// 项目号由体检计划铸好后传入, 固定合法值断言原样透传。
	projectID := strings.Repeat("ab", 20)
	channel := model.Channel{
		Type:           model.ChannelProviderOpenAI,
		BaseURL:        "http://opencode.test/inference",
		IsFree:         true,
		OpencodeCompat: true,
		OpencodeLane:   "v2",
		Models:         []model.ChannelModel{{Name: "probe-free-model"}},
	}
	raw, err := ocProbeRawRequest(llm.APIFormatOpenAIChatCompletion, channel, "probe-free-model", "Probe Free Model", projectID, defaultTestMessage, 0)
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	if raw.Path != "/openai/v1/chat/completions" {
		t.Fatalf("路径异常: %q", raw.Path)
	}
	if got := raw.Headers.Get(opencodeProjectHeader); got != projectID {
		t.Fatalf("项目号应原样透传: %q", got)
	}
	assertClientFormBody(t, raw.Body, "probe-free-model", "Probe Free Model")

	// 非免费模型回退极小请求, 模型级输出上限在免费档透传。
	channel = model.Channel{Type: model.ChannelProviderOpenAI, BaseURL: "http://opencode.test/inference", Models: []model.ChannelModel{{Name: "paid-model", MaxOutput: 12345}}}
	raw, err = ocProbeRawRequest(llm.APIFormatOpenAIChatCompletion, channel, "paid-model", "", strings.Repeat("ab", 20), defaultTestMessage, 12345)
	if err != nil {
		t.Fatalf("付费模型构造失败: %v", err)
	}
	if got := gjson.GetBytes(raw.Body, "messages.#").Int(); got != 1 {
		t.Fatalf("非免费模型应回退极小请求: %d 条消息", got)
	}
	freeChannel := model.Channel{Type: model.ChannelProviderOpenAI, BaseURL: "http://opencode.test/inference", IsFree: true, Models: []model.ChannelModel{{Name: "probe-free-model", MaxOutput: 9999}}}
	raw, err = ocProbeRawRequest(llm.APIFormatOpenAIChatCompletion, freeChannel, "probe-free-model", "", strings.Repeat("ab", 20), defaultTestMessage, 9999)
	if err != nil {
		t.Fatalf("免费模型构造失败: %v", err)
	}
	if got := gjson.GetBytes(raw.Body, "max_completion_tokens").Int(); got != 9999 {
		t.Fatalf("模型级输出上限应透传: %d", got)
	}
}

// TestOcProbeDefaultModelName 锁定体检默认模型钉死与回退:
// 渠道含 deepseek-v4.1-flash-free 时钉死它, 不含时回退渠道自动选择。
func TestOcAutoProbeModelName(t *testing.T) {
	with := model.Channel{Models: []model.ChannelModel{{Name: "nemotron-3.5-lightning-free"}, {Name: ocProbeAutoModelName}}}
	if got := ocProbeDefaultModelName(with); got != ocProbeAutoModelName {
		t.Fatalf("渠道含钉死模型时应返回它: %q", got)
	}
	without := model.Channel{Models: []model.ChannelModel{{Name: "nemotron-3.5-lightning-free"}}}
	if got := ocProbeDefaultModelName(without); got != "" {
		t.Fatalf("渠道不含钉死模型时应回退自动选择: %q", got)
	}
}

// TestNewOcProbeProjectID 验证项目号铸造: 40 位小写 hex 且跨体检轮次不重复。
func TestNewOcProbeProjectID(t *testing.T) {
	seen := make(map[string]bool, 16)
	for i := 0; i < 16; i++ {
		id, err := newOcProbeProjectID()
		if err != nil {
			t.Fatalf("铸造项目号失败: %v", err)
		}
		if !ocProbeProjectPattern.MatchString(id) {
			t.Fatalf("项目号形态异常: %q", id)
		}
		if seen[id] {
			t.Fatalf("项目号不应重复: %q", id)
		}
		seen[id] = true
	}
}

// TestOcProbeClientBodyShapingIdempotent 验证免费档整形对实抓模板幂等:
// 出站正文不会被整形层二次改写, 与上游逐字节门禁的口径锁定。
func TestOcProbeClientBodyShapingIdempotent(t *testing.T) {
	body, err := ocProbeClientBody("probe-free-model", "", defaultTestMessage, 0)
	if err != nil {
		t.Fatalf("模板构造失败: %v", err)
	}
	if shaped, _, _ := shapeOpencodeFreeBody(body, model.UpstreamProtocolChat); string(shaped) != string(body) {
		t.Fatal("整形不应改写体检模板")
	}
}

// TestProbeOpencodeAccountsSendsClientFormAndUniqueSessions 端到端验证 v2 免费档体检:
// 出站正文为官方客户端完整形态, 会话号逐请求互异, 项目号轮内稳定、跨轮更换。
func TestProbeOpencodeAccountsSendsClientFormAndUniqueSessions(t *testing.T) {
	ocProbePinQuestion(t)
	setupFailoverTest(t)
	probe := newOpencodeProxyProbe(t, func(string) (int, []byte) {
		return http.StatusOK, probeChatOKBody()
	})
	channel := createOpencodeProxyTestChannel(t, probe.template)
	if err := db.GetDB().Model(&model.Channel{}).Where("id = ?", channel.ID).
		Updates(map[string]any{"base_url": "http://opencode.test/inference", "is_free": true}).Error; err != nil {
		t.Fatalf("切换 v2 免费档失败: %v", err)
	}
	if err := op.InitCache(); err != nil {
		t.Fatalf("刷新渠道缓存失败: %v", err)
	}
	channel, err := op.ChannelGet(channel.ID)
	if err != nil {
		t.Fatalf("读取渠道失败: %v", err)
	}
	modelName := channel.Models[0].Name
	if !isOpencodeFreeModel(channel, modelName) {
		t.Fatalf("测试渠道应为免费档: %+v", channel)
	}
	originalCatalog := opencodeProbeCatalog
	opencodeProbeCatalog = func(context.Context, model.Channel) (map[string]helper.OpencodeModelInfo, error) {
		return map[string]helper.OpencodeModelInfo{modelName: {Name: "Probe Free Model"}}, nil
	}
	t.Cleanup(func() { opencodeProbeCatalog = originalCatalog })

	if _, err := ProbeOpencodeAccounts(context.Background(), channel.ID, "",
		[]string{"user_a", "user_b", "user_c"}, 0, 3, 0, modelName); err != nil {
		t.Fatalf("批量体检失败: %v", err)
	}
	requests := probe.proxiedRequests()
	if len(requests) != 3 {
		t.Fatalf("应有 3 条出站请求: %d", len(requests))
	}
	runProject := requests[0].Header.Get("x-opencode-project")
	sessions := make(map[string]bool, 3)
	for _, request := range requests {
		if request.Method != http.MethodPost || request.Path != "/inference/openai/v1/chat/completions" {
			t.Fatalf("出站请求行异常: %s %s", request.Method, request.Path)
		}
		session := request.Header.Get("x-opencode-session")
		if !regexp.MustCompile(`^ses_[0-9a-f]{12}[0-9A-Za-z]{14}$`).MatchString(session) {
			t.Fatalf("会话号形态异常: %q", session)
		}
		if sessions[session] {
			t.Fatalf("会话号重复: %q", session)
		}
		sessions[session] = true
		if request.Header.Get("x-opencode-session-id") != session ||
			request.Header.Get("x-session-affinity") != session ||
			request.Header.Get("X-Session-Id") != session {
			t.Fatalf("会话镜像头异常: %q", session)
		}
		if !strings.HasPrefix(request.Header.Get("User-Agent"), "opencode/") {
			t.Fatalf("User-Agent 异常: %q", request.Header.Get("User-Agent"))
		}
		if request.Header.Get("x-opencode-client") != "cli" {
			t.Fatalf("x-opencode-client 异常: %q", request.Header.Get("x-opencode-client"))
		}
		project := request.Header.Get("x-opencode-project")
		if !ocProbeProjectPattern.MatchString(project) {
			t.Fatalf("项目号形态异常: %q", project)
		}
		if project != runProject {
			t.Fatalf("同轮体检项目号应稳定: %q vs %q", project, runProject)
		}
		if request.Header.Get("traceparent") == "" || request.Header.Get("b3") == "" {
			t.Fatal("v2 免费档应携带追踪头")
		}
		assertClientFormBody(t, request.Body, modelName, "Probe Free Model")
	}

	// 复测同账号应铸新项目号: 免费档按项目身份记账, 固定号会累积误判。
	if _, err := ProbeOpencodeAccounts(context.Background(), channel.ID, "", []string{"user_a"}, 0, 1, 0, modelName); err != nil {
		t.Fatalf("第二轮体检失败: %v", err)
	}
	requests = probe.proxiedRequests()
	if len(requests) != 4 {
		t.Fatalf("第二轮应新增 1 条出站请求: %d", len(requests))
	}
	if next := requests[3].Header.Get("x-opencode-project"); next == runProject {
		t.Fatalf("跨体检项目号应更换: %q", next)
	}
}

// waitForOpencodeAccountCounters 轮询等待账号行落库且三类拆分计数达到期望值。
func waitForOpencodeAccountCounters(t *testing.T, channelID int, account string, realSuccess, realFailure, probeSuccess int64) model.OpencodeProxyAccount {
	t.Helper()
	var persisted model.OpencodeProxyAccount
	waitFor(t, 2*time.Second, func() bool {
		rows, err := op.LoadOpencodeProxyAccounts(channelID)
		if err != nil {
			return false
		}
		for _, row := range rows {
			if row.Account != account {
				continue
			}
			persisted = row
			return row.RealSuccessCount == realSuccess && row.RealFailureCount == realFailure && row.ProbeSuccessCount == probeSuccess
		}
		return false
	})
	return persisted
}

// TestProbeOpencodeAccountsRecordsProbeSuccessCounter 验证体检成功只计体检计数,
// 不与真实转发成功混账。
func TestProbeOpencodeAccountsRecordsProbeSuccessCounter(t *testing.T) {
	ocProbePinQuestion(t)
	setupFailoverTest(t)
	probe := newOpencodeProxyProbe(t, func(account string) (int, []byte) {
		if account == "user_bad" {
			return http.StatusForbidden, []byte(`{"error":{"message":"FreeTierError"}}`)
		}
		return http.StatusOK, probeChatOKBody()
	})
	channel := createOpencodeProxyTestChannel(t, probe.template)

	if _, err := ProbeOpencodeAccounts(context.Background(), channel.ID, "",
		[]string{"user_good", "user_bad"}, 0, 2, 0, ""); err != nil {
		t.Fatalf("批量体检失败: %v", err)
	}
	row := waitForOpencodeAccountCounters(t, channel.ID, "user_good", 0, 0, 1)
	if row.SuccessCount != 1 {
		t.Fatalf("总成功应为 1: %+v", row)
	}
	waitForOpencodeAccountCounters(t, channel.ID, "user_bad", 0, 0, 0)
}

// TestOpencodeLedgerHistoricFilterAndSplitCounters 验证「历史可用」筛选口径
// (累计成功过且不受伪造最近成功时间干扰)、默认排序与成功保留未到期冷却。
func TestOpencodeLedgerHistoricFilterAndSplitCounters(t *testing.T) {
	setupFailoverTest(t)
	probe := newOpencodeProxyProbe(t, func(string) (int, []byte) {
		return http.StatusOK, probeChatOKBody()
	})
	channel := createOpencodeProxyTestChannel(t, probe.template)
	now := time.Now()

	// good_then_cool: 先真实成功再冷却, 是「历史可用」的冷却好号。
	if err := op.SaveOpencodeProxySuccess(channel.ID, "good_then_cool", now); err != nil {
		t.Fatalf("写成功记录失败: %v", err)
	}
	if err := op.SaveOpencodeProxyProbeSuccess(channel.ID, "good_then_cool", now); err != nil {
		t.Fatalf("写体检成功失败: %v", err)
	}
	if err := op.SaveOpencodeProxyRealFailure(channel.ID, "good_then_cool"); err != nil {
		t.Fatalf("写失败记录失败: %v", err)
	}
	if err := op.SaveOpencodeProxyCooldown(channel.ID, "good_then_cool", now.Add(time.Hour)); err != nil {
		t.Fatalf("写冷却失败: %v", err)
	}
	// never_success: 从未成功, 不属于历史可用。
	if err := op.UpsertOpencodeGeneratedAccounts(channel.ID, []string{"never_success"}); err != nil {
		t.Fatalf("落账失败: %v", err)
	}
	// aaa_fabricated: 旧版冷却落库伪造的最近成功时间(计数为 0), 不得计入历史可用。
	if err := db.GetDB().Create(&model.OpencodeProxyAccount{
		ChannelID:     channel.ID,
		Account:       "aaa_fabricated",
		LastSuccessAt: now.Add(-time.Hour),
		CooldownUntil: now.Add(6 * 24 * time.Hour),
		Source:        model.OpencodeAccountSourceTraffic,
	}).Error; err != nil {
		t.Fatalf("写伪造成功行失败: %v", err)
	}
	// hot_account: 成功数最高的好号, 默认排序应置顶。
	if err := db.GetDB().Create(&model.OpencodeProxyAccount{
		ChannelID:         channel.ID,
		Account:           "hot_account",
		LastSuccessAt:     now,
		Source:            model.OpencodeAccountSourceTraffic,
		SuccessCount:      7,
		RealSuccessCount:  5,
		ProbeSuccessCount: 2,
		LastSuccessDay:    now.Format("2006-01-02"),
	}).Error; err != nil {
		t.Fatalf("写高频好号失败: %v", err)
	}

	ledger, err := ListOpencodeAccountStates(channel.ID, "", "historic")
	if err != nil {
		t.Fatalf("读台账失败: %v", err)
	}
	if ledger.Historic != 2 || len(ledger.Items) != 2 {
		t.Fatalf("历史可用应为两个真实成功过账号: %+v", ledger)
	}
	if ledger.Items[0].Account != "hot_account" || ledger.Items[1].Account != "good_then_cool" {
		t.Fatalf("历史可用列表应按成功数降序: %v", ledger.Items)
	}
	item := ledger.Items[1]
	if item.State != "unusable" {
		t.Fatalf("冷却中的历史可用账号当前态应为不可用: %+v", item)
	}
	if item.RealSuccessCount != 1 || item.RealFailureCount != 1 || item.ProbeSuccessCount != 1 || item.SuccessCount != 2 {
		t.Fatalf("拆分计数异常: %+v", item)
	}

	all, err := ListOpencodeAccountStates(channel.ID, "", "all")
	if err != nil {
		t.Fatalf("读台账失败: %v", err)
	}
	if all.Historic != 2 || all.Total != 4 {
		t.Fatalf("汇总计数异常: historic=%d total=%d", all.Historic, all.Total)
	}
	// 默认排序: 真实+体检成功降序, 同数按账号名升序。
	order := make([]string, 0, len(all.Items))
	for _, row := range all.Items {
		order = append(order, row.Account)
	}
	if strings.Join(order, ",") != "hot_account,good_then_cool,aaa_fabricated,never_success" {
		t.Fatalf("默认排序异常: %v", order)
	}

	// 成功保留未到期冷却与不可用态。
	if err := op.SaveOpencodeProxySuccess(channel.ID, "good_then_cool", now); err != nil {
		t.Fatalf("写成功记录失败: %v", err)
	}
	rows, err := op.LoadOpencodeProxyAccounts(channel.ID)
	if err != nil {
		t.Fatalf("读台账失败: %v", err)
	}
	for _, row := range rows {
		if row.Account != "good_then_cool" {
			continue
		}
		if !row.CooldownUntil.After(now) {
			t.Fatalf("成功后不应清除未到期冷却: %+v", row)
		}
		if row.RealSuccessCount != 2 || row.SuccessCount != 3 {
			t.Fatalf("成功计数异常: %+v", row)
		}
	}
	after, err := ListOpencodeAccountStates(channel.ID, "", "all")
	if err != nil {
		t.Fatalf("读台账失败: %v", err)
	}
	for _, row := range after.Items {
		if row.Account == "good_then_cool" && row.State != "unusable" {
			t.Fatalf("冷却保留期间应仍不可用: %+v", row)
		}
	}
}

// TestOpencodeRelayPrefersVerifiedAccountAndCountsRealTraffic 端到端确认下游真实
// 请求优先选已验证(健康)账号, 且成功按真实转发口径计数。
func TestOpencodeRelayPrefersVerifiedAccountAndCountsRealTraffic(t *testing.T) {
	setupFailoverTest(t)
	probe := newOpencodeProxyProbe(t, func(string) (int, []byte) {
		return http.StatusOK, chatCompletionBody("chatcmpl-verified-first", "ok-verified-first", 3, 5)
	})
	channel := createOpencodeProxyTestChannel(t, probe.template)
	pool := &ocProxyPool{loaded: true, accounts: map[string]*ocProxyAccount{
		"verified-good":    {account: "verified-good", lastSuccessAt: time.Now(), verified: true},
		"unverified-fresh": {account: "unverified-fresh"},
	}}
	ocProxyPools.Store(channel.ID, pool)
	t.Cleanup(func() { ocProxyPools.Delete(channel.ID) })
	group := createIntegrationGroup(t, "opencode-verified-first", opencodeProxyTestConfig(), integrationLeafItem(t, channel, channel.Models[0].Name))

	recorder := postOpencodeProxyRequest(t, group, nil)
	if recorder.Code != http.StatusOK {
		t.Fatalf("请求应成功, 实际 %d: %s", recorder.Code, recorder.Body.String())
	}
	if seen := probe.seenAccounts(); len(seen) != 1 || seen[0] != "verified-good" {
		t.Fatalf("下游请求应先选已验证健康账号, 实际 %v", seen)
	}
	waitForOpencodeAccountCounters(t, channel.ID, "verified-good", 1, 0, 0)
}

// TestOpencodeAutoProbeDueAccounts 验证到期选择: 未探测立即到期, 周期内跳过, 上限截断。
func TestOpencodeAutoProbeDueAccounts(t *testing.T) {
	now := time.Now()
	rows := []model.OpencodeProxyAccount{
		{Account: "fresh", LastProbeAt: now.Add(-time.Hour)},
		{Account: "untested"},
		{Account: "stale", LastProbeAt: now.Add(-25 * time.Hour)},
	}
	due := ocAutoProbeDueAccounts(rows, now, 24*time.Hour)
	if len(due) != 2 || due[0] != "untested" || due[1] != "stale" {
		t.Fatalf("到期选择异常: %v", due)
	}
	many := make([]model.OpencodeProxyAccount, 0, ocAutoProbeMaxPerChannel+5)
	for i := 0; i < ocAutoProbeMaxPerChannel+5; i++ {
		many = append(many, model.OpencodeProxyAccount{Account: fmt.Sprintf("acct_%03d", i)})
	}
	if got := ocAutoProbeDueAccounts(many, now, 24*time.Hour); len(got) != ocAutoProbeMaxPerChannel {
		t.Fatalf("应按上限截断: %d", len(got))
	}
}

// TestAutoProbeOpencodeAccountsOnlyProbesEnabledChannels 只体检开启自动体检的渠道。
func TestAutoProbeOpencodeAccountsOnlyProbesEnabledChannels(t *testing.T) {
	ocProbePinQuestion(t)
	setupFailoverTest(t)
	originalCatalog := opencodeProbeCatalog
	opencodeProbeCatalog = func(context.Context, model.Channel) (map[string]helper.OpencodeModelInfo, error) {
		return map[string]helper.OpencodeModelInfo{}, nil
	}
	t.Cleanup(func() { opencodeProbeCatalog = originalCatalog })
	probe := newOpencodeProxyProbe(t, func(string) (int, []byte) {
		return http.StatusOK, probeChatOKBody()
	})
	enabledChannel := createOpencodeProxyTestChannel(t, probe.template)
	disabledChannel := createOpencodeProxyTestChannel(t, probe.template)
	enabled := true
	if _, err := op.ChannelUpdate(&model.ChannelUpdateRequest{ID: enabledChannel.ID, AutoProbe: &enabled}, context.Background()); err != nil {
		t.Fatalf("开启渠道自动体检失败: %v", err)
	}
	if err := op.UpsertOpencodeGeneratedAccounts(enabledChannel.ID, []string{"auto-probe-enabled"}); err != nil {
		t.Fatalf("写开启渠道台账失败: %v", err)
	}
	if err := op.UpsertOpencodeGeneratedAccounts(disabledChannel.ID, []string{"auto-probe-disabled"}); err != nil {
		t.Fatalf("写关闭渠道台账失败: %v", err)
	}

	if err := AutoProbeOpencodeAccounts(context.Background()); err != nil {
		t.Fatalf("自动体检失败: %v", err)
	}

	seen := probe.seenAccounts()
	if len(seen) != 1 || seen[0] != "auto-probe-enabled" {
		t.Fatalf("应只体检开启自动体检的渠道账号, 实际 %v", seen)
	}
	disabledRows, err := op.LoadOpencodeProxyAccounts(disabledChannel.ID)
	if err != nil || len(disabledRows) != 1 {
		t.Fatalf("读取关闭渠道台账失败: rows=%+v err=%v", disabledRows, err)
	}
	if !disabledRows[0].LastProbeAt.IsZero() || disabledRows[0].LastProbeOutcome != "" {
		t.Fatalf("关闭自动体检的渠道不应被体检: %+v", disabledRows[0])
	}
	enabledRows, err := op.LoadOpencodeProxyAccounts(enabledChannel.ID)
	if err != nil || len(enabledRows) != 1 {
		t.Fatalf("读取开启渠道台账失败: rows=%+v err=%v", enabledRows, err)
	}
	if enabledRows[0].LastProbeOutcome != model.OpencodeAccountOutcomeHealthy {
		t.Fatalf("开启自动体检的渠道应完成体检: %+v", enabledRows[0])
	}

	disabled := false
	if _, err := op.ChannelUpdate(&model.ChannelUpdateRequest{ID: enabledChannel.ID, AutoProbe: &disabled}, context.Background()); err != nil {
		t.Fatalf("关闭渠道自动体检失败: %v", err)
	}
	updated, err := op.ChannelGet(enabledChannel.ID)
	if err != nil || updated.AutoProbe {
		t.Fatalf("关闭后渠道缓存应同步为 false: channel=%+v err=%v", updated, err)
	}
}

// markOpencodeProxyTestChannelKeyed 把测试渠道标记为 keyed 并刷新缓存。
func markOpencodeProxyTestChannelKeyed(t *testing.T, channelID int) {
	t.Helper()
	if err := db.GetDB().Model(&model.Channel{}).Where("id = ?", channelID).Update("keyed", true).Error; err != nil {
		t.Fatalf("标记 keyed 渠道失败: %v", err)
	}
	if err := op.InitCache(); err != nil {
		t.Fatalf("刷新渠道缓存失败: %v", err)
	}
}

// keyedPoolVerified 返回指定 Key 池内账号是否已完成体检回填。
func keyedPoolVerified(pool *ocProxyPool, account string) bool {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	state, ok := pool.accounts[account]
	return ok && state.verified
}

// TestProbeOpencodeAccountsIsolatesKeyedPoolsAndLedger 验证 keyed 渠道按 Key 隔离账号池与台账。
func TestProbeOpencodeAccountsIsolatesKeyedPoolsAndLedger(t *testing.T) {
	ocProbePinQuestion(t)
	setupFailoverTest(t)
	probe := newOpencodeProxyProbe(t, func(string) (int, []byte) {
		return http.StatusOK, probeChatOKBody()
	})
	channel := createOpencodeProxyTestChannel(t, probe.template,
		model.ChannelKey{ID: "key-a", Key: "secret-a"},
		model.ChannelKey{ID: "key-b", Key: "secret-b"},
	)
	markOpencodeProxyTestChannelKeyed(t, channel.ID)
	channel, err := op.ChannelGet(channel.ID)
	if err != nil {
		t.Fatalf("读取 keyed 渠道失败: %v", err)
	}
	keyIDs := make(map[string]string, len(channel.Keys))
	for _, key := range channel.Keys {
		keyIDs[key.Key] = key.ID
	}
	keyA, keyB := keyIDs["secret-a"], keyIDs["secret-b"]
	if keyA == "" || keyB == "" {
		t.Fatalf("读取测试 Key ID 失败: %+v", channel.Keys)
	}
	t.Cleanup(func() {
		ocProxyKeyPools.Delete(ocProxyPoolKey{channelID: channel.ID, keyID: keyA})
		ocProxyKeyPools.Delete(ocProxyPoolKey{channelID: channel.ID, keyID: keyB})
	})

	if _, err := ProbeOpencodeAccounts(context.Background(), channel.ID, "", []string{"acct_shared"}, 0, 1, 0, ""); err == nil {
		t.Fatal("keyed 渠道缺少 Key 应被拒绝")
	}
	if _, err := ProbeOpencodeAccounts(context.Background(), channel.ID, "missing", []string{"acct_shared"}, 0, 1, 0, ""); err == nil {
		t.Fatal("不存在的 Key 应被拒绝")
	}

	keyList := []string{keyA, keyB}
	for _, keyID := range keyList {
		if _, err := ProbeOpencodeAccounts(context.Background(), channel.ID, keyID, []string{"acct_shared"}, 0, 1, 0, ""); err != nil {
			t.Fatalf("%s 体检失败: %v", keyID, err)
		}
	}

	for _, keyID := range keyList {
		ledger, err := ListOpencodeAccountStates(channel.ID, keyID, "all")
		if err != nil {
			t.Fatalf("%s 读台账失败: %v", keyID, err)
		}
		if ledger.KeyID != keyID || ledger.Total != 1 || len(ledger.Items) != 1 {
			t.Fatalf("%s 台账应仅含本 Key 账号: %+v", keyID, ledger)
		}
		if item := ledger.Items[0]; item.Account != keyID || item.KeyID != keyID {
			t.Fatalf("%s 台账条目 Key 隔离异常: %+v", keyID, item)
		}
		rows, err := op.LoadOpencodeProxyAccountsForKey(channel.ID, keyID)
		if err != nil || len(rows) != 1 || rows[0].Account != keyID || rows[0].KeyID != keyID {
			t.Fatalf("%s 账号池落库异常: rows=%+v err=%v", keyID, rows, err)
		}
		if !keyedPoolVerified(ocProxyPoolForKey(channel.ID, keyID), keyID) {
			t.Fatalf("%s 体检成功应回填本 Key 账号池", keyID)
		}
	}
	if legacy := opencodeProxyPoolSnapshot(t, channel.ID); legacy != nil {
		if _, ok := legacy["acct_shared"]; ok {
			t.Fatal("keyed 体检不应写入旧单 Key 账号池")
		}
	}

	waitFor(t, 2*time.Second, func() bool {
		rows, err := op.LoadOpencodeProxyAccountsForKey(channel.ID, keyA)
		return err == nil && len(rows) == 1 && rows[0].ProbeSuccessCount == 1
	})
	deleted, err := DeleteOpencodeAccountsFromLedger(channel.ID, keyA, []string{keyA})
	if err != nil || deleted != 1 {
		t.Fatalf("删除 key-a 账号失败: deleted=%d err=%v", deleted, err)
	}
	if ledgerA, err := ListOpencodeAccountStates(channel.ID, keyA, "all"); err != nil || ledgerA.Total != 0 {
		t.Fatalf("key-a 删除后台账应为空: %+v err=%v", ledgerA, err)
	}
	if ledgerB, err := ListOpencodeAccountStates(channel.ID, keyB, "all"); err != nil || ledgerB.Total != 1 {
		t.Fatalf("key-b 账号不应被删除: %+v err=%v", ledgerB, err)
	}
}
