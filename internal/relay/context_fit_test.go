package relay

import (
	"context"
	"strings"
	"testing"

	"github.com/kingsunb/NovaVeil/internal/model"
	"github.com/kingsunb/NovaVeil/internal/op"
)

func TestEstimateRequestTokens(t *testing.T) {
	cases := []struct {
		name string
		body string
		want int
	}{
		{name: "空请求", body: "", want: 0},
		{name: "ASCII 恰好 4 字符", body: "abcd", want: 1},
		{name: "ASCII 不足 4 字符向下取整", body: "abc", want: 0},
		{name: "ASCII 6 字符向下取整", body: "abcdef", want: 1},
		{name: "非 ASCII 每字 1 token", body: "中文", want: 2},
		{name: "混合宽度相加", body: "ab中文", want: 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := estimateRequestTokens([]byte(tc.body)); got != tc.want {
				t.Fatalf("estimateRequestTokens(%q) = %d, want %d", tc.body, got, tc.want)
			}
		})
	}
}

func TestEstimateRequestTokensTextMatchesBytes(t *testing.T) {
	for _, body := range []string{"", "abcd", "中文", "ab中文", strings.Repeat("word ", 500)} {
		if got, want := estimateRequestTokensText(body), estimateRequestTokens([]byte(body)); got != want {
			t.Fatalf("文本与字节估算不一致(%q): %d != %d", body, got, want)
		}
	}
}

func contextFitDensityChannel(t *testing.T, density float64) model.Channel {
	t.Helper()
	setupFailoverTest(t)
	channel := createIntegrationChannel(t, "context-fit-density", model.ChannelProviderOpenAI, "https://density.example", "density-model")
	t.Cleanup(func() {
		if err := op.ChannelDel(channel.ID, context.Background()); err != nil {
			t.Errorf("清理密度测试渠道失败: %v", err)
		}
	})
	if density > 0 {
		if err := op.TokenDensitySave(context.Background(), channel.ID, "density-model", density, 1, 1, "2026-11-20"); err != nil {
			t.Fatal(err)
		}
	}
	return channel
}

func TestEstimateModelTokensUsesSharedDensity(t *testing.T) {
	channel := contextFitDensityChannel(t, 0)
	body := []byte(strings.Repeat("a", 4000))
	if got := estimateModelTokens(body, channel.ID, channel.BaseURL, "density-model"); got != 563 {
		t.Fatalf("未观测应使用默认密度: %d", got)
	}
	for _, test := range []struct {
		density float64
		tokens  int
	}{{0.5, 500}, {1, 1000}} {
		if err := op.TokenDensitySave(context.Background(), channel.ID, "density-model", test.density, 1, 1, "2026-11-20"); err != nil {
			t.Fatal(err)
		}
		if got := estimateModelTokens(body, channel.ID, channel.BaseURL, "density-model"); got != test.tokens {
			t.Fatalf("密度 %v 应估算 %d token, 实际 %d", test.density, test.tokens, got)
		}
	}
}

func TestEstimateModelTokensScale(t *testing.T) {
	cases := []struct {
		name   string
		tokens int
	}{
		{name: "1K", tokens: 1_000},
		{name: "200K", tokens: 200_000},
		{name: "689K", tokens: 689_106},
		{name: "1M", tokens: 1_000_000},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(strings.Repeat("a", tc.tokens*4))
			if got := scaleBaseTokens(estimateRequestTokens(body), 1); got != tc.tokens {
				t.Fatalf("estimateModelTokens(%s) = %d, want %d", tc.name, got, tc.tokens)
			}
		})
	}
}

func TestContextFitsWindow(t *testing.T) {
	channel := contextFitDensityChannel(t, 1)

	body := []byte(strings.Repeat("a", 4000))
	cases := []struct {
		name   string
		window int
		want   bool
	}{
		{name: "窗口未知视为放行", window: 0, want: true},
		{name: "窗口等于估算", window: 1000, want: true},
		{name: "安全余量内放行", window: 910, want: true},
		{name: "超出安全余量跳过", window: 909, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := contextFitsWindow(body, tc.window, channel.ID, channel.BaseURL, "density-model"); got != tc.want {
				t.Fatalf("contextFitsWindow(window=%d) = %v, want %v", tc.window, got, tc.want)
			}
		})
	}
}

func TestContextWindowFitsEstimateSafetyMargin(t *testing.T) {
	cases := []struct {
		name     string
		estimate int
		window   int
		want     bool
	}{
		{"未知窗口放行", 500_000, 0, true},
		{"窗口内放行", 205_740, 210_000, true},
		{"超窗一成内放行", 231_000, 210_000, true},
		{"超窗一成跳过", 231_001, 210_000, false},
	}
	for _, tc := range cases {
		if got := contextWindowFitsEstimate(tc.estimate, tc.window); got != tc.want {
			t.Fatalf("%s: contextWindowFitsEstimate(%d, %d) = %v, want %v", tc.name, tc.estimate, tc.window, got, tc.want)
		}
	}
}

func TestContextFitsWindowDefaultDensityMatchesUpstream(t *testing.T) {
	const baseURL = "https://default-density.example/"
	const modelName = "default-density-model"

	// 语料实测锚定: 约 1,420,000 个 ASCII 字符即上游 200K 实际 token。
	fits := []byte(strings.Repeat("a", 1_420_000))
	if !contextFitsWindow(fits, 200_000, 0, baseURL, modelName) {
		t.Fatal("1,420,000 字符按默认密度应装进 200K 手动窗口")
	}
	withinMargin := []byte(strings.Repeat("a", 1_500_000))
	if !contextFitsWindow(withinMargin, 200_000, 0, baseURL, modelName) {
		t.Fatal("1,500,000 字符估算约 211,267，应在 200K 窗口 110% 安全余量内放行")
	}
	overflow := []byte(strings.Repeat("a", 1_600_000))
	if contextFitsWindow(overflow, 200_000, 0, baseURL, modelName) {
		t.Fatal("1,600,000 字符估算约 225,352，超过 200K 窗口 110% 应判定装不下")
	}
}

func TestEffectiveContextWindowOnlyUsesManualValue(t *testing.T) {
	channelModel := &model.ChannelModel{Name: "manual-only", ContextWindow: 200_000}
	if got := effectiveContextWindow(model.Channel{}, channelModel); got != 0 {
		t.Fatalf("同步窗口不应参与过滤, got %d", got)
	}

	manual := 300_000
	channel := model.Channel{ModelLimits: map[string]model.ChannelModelLimit{
		"manual-only": {ContextWindow: &manual},
	}}
	if got := effectiveContextWindow(channel, channelModel); got != manual {
		t.Fatalf("手动窗口 = %d, want %d", got, manual)
	}
}

func TestContextFitState(t *testing.T) {
	cases := []struct {
		name string
		scan contextFitScan
		want string
	}{
		{"skipped", contextFitScan{candidates: 2, skipped: map[int]bool{1: true}, maxWindow: 100}, "skipped"},
		{"unconfigured", contextFitScan{candidates: 1}, "unconfigured"},
		{"fits", contextFitScan{candidates: 1, maxWindow: 100, fitting: 1}, "fits"},
	}
	for _, c := range cases {
		if got := contextFitState(c.scan); got != c.want {
			t.Fatalf("%s: contextFitState = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestObserveRoundContext(t *testing.T) {
	window := 128_000
	channel := model.Channel{ID: 424242, ModelLimits: map[string]model.ChannelModelLimit{
		"observe-model": {ContextWindow: &window},
	}}
	channelModel := &model.ChannelModel{Name: "observe-model"}
	obs := observeRoundContext(channel, channelModel, []byte("hello world"))
	if obs.EffectiveWindow != 128_000 {
		t.Fatalf("生效窗口 = %d, want 128000", obs.EffectiveWindow)
	}
	if obs.EstimatedTokens <= 0 {
		t.Fatalf("预估 token 应大于 0, got %d", obs.EstimatedTokens)
	}
	if obs.DensitySource != "default" {
		t.Fatalf("未观测密度来源应为 default, got %q", obs.DensitySource)
	}
	if obs.FixedTokens != 0 {
		t.Fatalf("未观测固定开销应为 0, got %v", obs.FixedTokens)
	}
}

func TestEstimateRequestTokensMediaPayloadNotCountedAsText(t *testing.T) {
	blob := strings.Repeat("A", 40000)
	cases := []struct {
		name string
		body string
	}{
		{"OpenAI Chat data URI 图片", `{"messages":[{"role":"user","content":[{"type":"text","text":"hi"},{"type":"image_url","image_url":{"url":"data:image/png;base64,` + blob + `"}}]}]}`},
		{"OpenAI Responses input_image", `{"input":[{"role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,` + blob + `"}]}]}`},
		{"Anthropic image source", `{"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + blob + `"}}]}]}`},
		{"OpenAI input_audio", `{"messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"` + blob + `","format":"wav"}}]}]}`},
		{"OpenAI video_url", `{"messages":[{"role":"user","content":[{"type":"video_url","video_url":{"url":"data:video/mp4;base64,` + blob + `"}}]}]}`},
		{"Gemini inline_data", `{"contents":[{"role":"user","parts":[{"inline_data":{"mime_type":"image/png","data":"` + blob + `"}}]}]}`},
		{"Gemini inlineData", `{"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"image/png","data":"` + blob + `"}}]}]}`},
		{"Gemini file_data", `{"contents":[{"role":"user","parts":[{"file_data":{"mime_type":"image/png","file_uri":"https://media.example/` + blob + `"}}]}]}`},
		{"Anthropic tool_result 图片", `{"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_1","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + blob + `"}}]}]}]}`},
		{"Responses 工具输出图片", `{"input":[{"type":"function_call_output","call_id":"call_1","output":[{"type":"input_image","image_url":"data:image/png;base64,` + blob + `"}]}]}`},
	}
	for _, tc := range cases {
		base := estimateRequestTokens([]byte(tc.body))
		if base > mediaBaseEquivalent*2 {
			t.Fatalf("%s: 基准 %d 仍被 base64 撑大(应约 %d)", tc.name, base, mediaBaseEquivalent)
		}
		tokens := scaleBaseTokens(base, defaultTokenDensity)
		if tokens < mediaTokenCost/2 || tokens > mediaTokenCost*2 {
			t.Fatalf("%s: 折算 token %d 不在约 %d 附近", tc.name, tokens, mediaTokenCost)
		}
	}
}

func TestEstimateRequestTokensMediaIndependentOfPayloadSize(t *testing.T) {
	mk := func(n int) []byte {
		return []byte(`{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,` + strings.Repeat("A", n) + `"}}]}]}`)
	}
	small := estimateRequestTokens(mk(1000))
	large := estimateRequestTokens(mk(200000))
	if small != large {
		t.Fatalf("媒体载荷大小不应影响预估: %d != %d", small, large)
	}
}

func TestEstimateRequestTokensTextMatchesBytesWithMedia(t *testing.T) {
	body := `{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,` + strings.Repeat("A", 5000) + `"}}]}]}`
	if got, want := estimateRequestTokensText(body), estimateRequestTokens([]byte(body)); got != want {
		t.Fatalf("含媒体时文本与字节估算不一致: %d != %d", got, want)
	}
}

func TestEstimateRequestTokensIgnoresMediaOutsideContent(t *testing.T) {
	media := `{"type":"image_url","image_url":{"url":"https://example.test/image.png"}}`
	for _, body := range []string{
		`{"metadata":` + media + `,"messages":[{"role":"user","content":"hi"}]}`,
		`{"tools":[{"type":"function","function":{"name":"image","parameters":{"default":` + media + `}}}]}`,
		`{"messages":[{"role":"user","content":[{"type":"text","example":` + media + `,"text":"hi"}]}]}`,
		`{"messages":[{"role":"assistant","tool_calls":[{"function":{"arguments":` + media + `}}]}]}`,
	} {
		want := len(body) / 4
		if got := estimateRequestTokens([]byte(body)); got != want {
			t.Fatalf("非内容字段应按文本计数: got %d, want %d", got, want)
		}
		if got := estimateRequestTokensText(body); got != want {
			t.Fatalf("文本入口不应识别非内容媒体: got %d, want %d", got, want)
		}
	}
}

func TestEstimateRequestTokensDeepNesting(t *testing.T) {
	const depth = 20_000
	nested := strings.Repeat("[", depth) + "0" + strings.Repeat("]", depth)
	for _, body := range []string{
		`{"metadata":` + nested + `,"messages":[{"role":"user","content":"hi"}]}`,
		`{"messages":[{"role":"user","content":[` + nested + `]}]}`,
		`{"messages":[{"role":"user","content":[{"type":"text","text":"hi","extra":` + nested + `}]}]}`,
	} {
		want := len(body) / 4
		if got := estimateRequestTokens([]byte(body)); got != want {
			t.Fatalf("深层非媒体应保持文本口径: got %d, want %d", got, want)
		}
		if got := estimateRequestTokensText(body); got != want {
			t.Fatalf("深层文本入口估算不一致: got %d, want %d", got, want)
		}
	}
}

func BenchmarkEstimateRequestTokensDeepNesting(b *testing.B) {
	for _, depth := range []int{100, 1_000, 10_000} {
		body := []byte(`{"messages":[{"role":"user","content":[` + strings.Repeat("[", depth) + "0" + strings.Repeat("]", depth) + `]}]}`)
		b.Run(itoa(depth), func(b *testing.B) {
			b.SetBytes(int64(len(body)))
			for i := 0; i < b.N; i++ {
				estimateRequestTokens(body)
			}
		})
	}
}
