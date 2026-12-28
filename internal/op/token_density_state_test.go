package op

import (
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/kingsunb/NovaVeil/internal/model"
)

func TestTokenDensitySamplingBoundaries(t *testing.T) {
	now := time.Date(2026, time.November, 20, 12, 0, 0, 0, time.UTC)
	today := now.Format("2006-01-02")
	cases := []struct {
		name     string
		current  model.TokenDensity
		prompt   int64
		base     int
		density  float64
		fixed    float64
		samples  int64
		daily    int
		accepted bool
	}{
		{name: "首次初始化", prompt: 4000, base: 2000, density: 2, samples: 1, daily: 1, accepted: true},
		{name: "忽略小请求", prompt: 4000, base: 1999},
		{name: "忽略零输入", base: 2000},
		{name: "密度下界", prompt: 1, base: 2000, density: 0.25, samples: 1, daily: 1, accepted: true},
		{name: "密度上界", prompt: 100000, base: 2000, density: 16, samples: 1, daily: 1, accepted: true},
		{name: "第十条重置验证计数", current: model.TokenDensity{Density: 1, SampleCount: 9, DailySamples: 9, SampleDay: today}, prompt: 4000, base: 2000, density: 1, samples: 10, daily: 0, accepted: true},
		{name: "每日三条封顶", current: model.TokenDensity{Density: 1, SampleCount: 13, DailySamples: 3, SampleDay: today}, prompt: 4000, base: 2000},
		{name: "跨日重新验证", current: model.TokenDensity{Density: 1, SampleCount: 13, DailySamples: 3, SampleDay: "2026-11-19"}, prompt: 4000, base: 2000, density: 1, samples: 14, daily: 1, accepted: true},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			next, accepted := nextTokenDensity(test.current, test.prompt, test.base, now)
			if accepted != test.accepted {
				t.Fatalf("accepted=%v, want %v", accepted, test.accepted)
			}
			if !accepted {
				if next != test.current {
					t.Fatalf("拒绝观测不应改动状态: %+v", next)
				}
				return
			}
			if next.Density != test.density || next.FixedTokens != test.fixed || next.SampleCount != test.samples || next.DailySamples != test.daily {
				t.Fatalf("观测结果=%+v, want density=%v fixed=%v samples=%d daily=%d", next, test.density, test.fixed, test.samples, test.daily)
			}
			if next.SampleDay != today {
				t.Fatalf("观测日期=%q, want %q", next.SampleDay, today)
			}
			if !model.IsValidTokenDensityFit(next) {
				t.Fatal("接纳的观测必须携带当前格式校验和")
			}
		})
	}
}

func tokenDensityFitSamples(samples [][2]int64) []tokenDensitySample {
	result := make([]tokenDensitySample, 0, len(samples))
	for _, sample := range samples {
		result = append(result, tokenDensitySample{Base: sample[0], Prompt: sample[1]})
	}
	return result
}

func TestTokenDensityFitSplitsFixedOverheadAndBodyDensity(t *testing.T) {
	const fixedOverhead = 10000
	const bodyDensity = 1.0
	row := model.TokenDensity{FitSamples: "[]"}
	for _, base := range []int64{2000, 8000, 20000, 60000, 120000} {
		next, accepted := nextTokenDensity(row, fixedOverhead+bodyDensity*base, int(base), time.Now())
		if !accepted {
			t.Fatalf("基准 %d 的有效观测应被接受", base)
		}
		row = next
	}
	if row.FixedTokens < 9999 || row.FixedTokens > 10001 {
		t.Fatalf("固定开销应接近 %d, got %.1f", fixedOverhead, row.FixedTokens)
	}
	if row.Density < 0.999 || row.Density > 1.001 {
		t.Fatalf("正文密度应接近 %.1f, got %.4f", bodyDensity, row.Density)
	}
	got := EstimateTokensFromFit(193790, row.Density, row.FixedTokens)
	want := 193790 + fixedOverhead
	if diff := got - want; diff < -10 || diff > 10 {
		t.Fatalf("大请求估算偏差过大: got %d, want ~%d", got, want)
	}
}

func TestTokenDensityFitResistsHighLeverageOutlier(t *testing.T) {
	now := time.Date(2026, time.November, 20, 12, 0, 0, 0, time.UTC)
	for _, factor := range []float64{1.2, 2, 6} {
		t.Run(fmt.Sprintf("%.1fx", factor), func(t *testing.T) {
			row := model.TokenDensity{}
			for _, base := range []int64{5000, 10000, 15000, 20000, 30000, 40000, 50000, 60000, 80000, 100000} {
				next, accepted := nextTokenDensity(row, base+10000, int(base), now)
				if !accepted {
					t.Fatalf("正常基准 %d 应被接受", base)
				}
				row = next
			}
			if row.SampleCount != 10 || row.DailySamples != 0 {
				t.Fatalf("校准期结束状态异常: samples=%d daily=%d", row.SampleCount, row.DailySamples)
			}
			poisoned, accepted := nextTokenDensity(row, int64(float64(110000)*factor), 100000, now)
			if !accepted {
				t.Fatal("异常高杠杆观测应进入稳健拟合窗口")
			}
			if poisoned.Density < 0.98 || poisoned.Density > 1.02 {
				t.Fatalf("单条高杠杆异常不应撼动正文密度: got %.4f", poisoned.Density)
			}
			if poisoned.FixedTokens < 9500 || poisoned.FixedTokens > 10500 {
				t.Fatalf("单条高杠杆异常不应撼动固定开销: got %.1f", poisoned.FixedTokens)
			}
			normalEstimate := EstimateTokensFromFit(100000, poisoned.Density, poisoned.FixedTokens)
			if normalEstimate < 109000 || normalEstimate > 111000 {
				t.Fatalf("异常后的正常长请求应仍估算约 110000, got %d", normalEstimate)
			}
			if normalEstimate > int(float64(128000)*1.10) {
				t.Fatalf("异常后的正常长请求不应被 128K 窗口过滤, got %d", normalEstimate)
			}
			recovered, accepted := nextTokenDensity(poisoned, 110000, 100000, now)
			if !accepted {
				t.Fatal("异常后的正常请求应继续被采样")
			}
			if recovered.Density < 0.98 || recovered.Density > 1.02 || recovered.FixedTokens < 9500 || recovered.FixedTokens > 10500 {
				t.Fatalf("后续正常流量不应被异常拉偏: %+v", recovered)
			}
		})
	}
}

func TestTokenDensityFitRecoversAfterBootstrapOutlier(t *testing.T) {
	now := time.Date(2026, time.November, 20, 12, 0, 0, 0, time.UTC)
	row := model.TokenDensity{}
	observations := [][2]int64{{100000, 600000}, {10000, 20000}, {20000, 30000}, {30000, 40000}}
	for i, observation := range observations {
		next, accepted := nextTokenDensity(row, observation[1], int(observation[0]), now)
		if !accepted {
			t.Fatalf("第 %d 条 bootstrap 样本应被接受", i+1)
		}
		row = next
		if i < len(observations)-1 && tokenDensityFitReady(row) {
			t.Fatalf("少于 %d 条样本时不得启用拟合参数", tokenDensityMinFitSamples)
		}
	}
	if !tokenDensityFitReady(row) {
		t.Fatal("达到最小稳健样本数后应启用拟合参数")
	}
	if row.Density < 0.98 || row.Density > 1.02 || row.FixedTokens < 9500 || row.FixedTokens > 10500 {
		t.Fatalf("首条异常样本应在凑齐最小样本后被稳健拟合排除: density=%.4f fixed=%.1f", row.Density, row.FixedTokens)
	}
	negativeIntercept := tokenDensityFitSamples([][2]int64{{10000, 4000}, {20000, 9000}, {30000, 14000}, {40000, 19000}})
	fixed, density := fitTokenDensityFromSamples(negativeIntercept, 1)
	if fixed != 0 || density <= 0 {
		t.Fatalf("负截距应固定开销归零并保留正密度: fixed=%.1f density=%.4f", fixed, density)
	}
}

func TestEstimateTokensFromFitSanitizesInvalidNumbers(t *testing.T) {
	const base = 4000
	if got, want := EstimateTokensFromFit(base, math.NaN(), 100), EstimateTokensFromFit(base, DefaultTokenDensity, 100); got != want {
		t.Fatalf("NaN 密度应回退默认: got %d want %d", got, want)
	}
	for _, density := range []float64{math.Inf(1), math.Inf(-1), -1} {
		if got, want := EstimateTokensFromFit(base, density, 100), EstimateTokensFromFit(base, DefaultTokenDensity, 100); got != want {
			t.Fatalf("非法密度 %v 应回退默认: got %d want %d", density, got, want)
		}
	}
	if got, want := EstimateTokensFromFit(base, 1, math.NaN()), int(float64(base)); got != want {
		t.Fatalf("NaN 固定开销应归零: got %d want %d", got, want)
	}
	if got := EstimateTokensFromFit(base, 1, math.Inf(-1)); got != base {
		t.Fatalf("负无穷固定开销应归零: got %d", got)
	}
	if got, want := EstimateTokensFromFit(base, 1, math.Inf(1)), base+tokenDensityMaxFixedTokens; got != want {
		t.Fatalf("正无穷固定开销应被上限夹取: got %d want %d", got, want)
	}
	maxInt := int(^uint(0) >> 1)
	if got := EstimateTokensFromFit(maxInt, 16, tokenDensityMaxFixedTokens); got != maxInt {
		t.Fatalf("越界估算应饱和到 MaxInt: got %d want %d", got, maxInt)
	}
	if got := EstimateTokensFromFit(0, 1, 100); got != 0 {
		t.Fatalf("非正基准应返回 0: got %d", got)
	}
}
