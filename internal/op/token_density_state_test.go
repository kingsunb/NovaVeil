package op

import (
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
		{name: "第十条重置验证计数", current: model.TokenDensity{Density: 1, SampleCount: 9, DailySamples: 9, SampleDay: today}, prompt: 4000, base: 2000, density: 2, samples: 10, daily: 0, accepted: true},
		{name: "每日三条封顶", current: model.TokenDensity{Density: 1, SampleCount: 13, DailySamples: 3, SampleDay: today}, prompt: 4000, base: 2000},
		{name: "跨日重新验证", current: model.TokenDensity{Density: 1, SampleCount: 13, DailySamples: 3, SampleDay: "2026-11-19"}, prompt: 4000, base: 2000, density: 2, samples: 14, daily: 1, accepted: true},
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
		})
	}
}

func tokenDensityFitRow(samples [][2]float64, previousDensity float64) model.TokenDensity {
	row := model.TokenDensity{Density: previousDensity}
	for _, sample := range samples {
		x, y := sample[0], sample[1]
		row.FitWeight++
		row.FitBase += x
		row.FitPrompt += y
		row.FitBaseSq += x * x
		row.FitBasePrompt += x * y
	}
	row.FixedTokens, row.Density = fitTokenDensity(row, previousDensity)
	return row
}

func TestTokenDensityFitSplitsFixedOverheadAndBodyDensity(t *testing.T) {
	const fixedOverhead = 10000
	const bodyDensity = 1.0
	var samples [][2]float64
	for _, base := range []float64{2000, 8000, 20000, 60000, 120000} {
		samples = append(samples, [2]float64{base, fixedOverhead + bodyDensity*base})
	}
	row := tokenDensityFitRow(samples, 6)
	if row.Density < 0.8 || row.Density > 1.2 {
		t.Fatalf("正文密度应接近 %.1f, got %.4f", bodyDensity, row.Density)
	}
	if row.FixedTokens < 5000 || row.FixedTokens > 15000 {
		t.Fatalf("固定开销应接近 %d, got %.1f", fixedOverhead, row.FixedTokens)
	}
	got := EstimateTokensFromFit(193790, row.Density, row.FixedTokens)
	want := int(float64(193790)*bodyDensity + fixedOverhead)
	if diff := got - want; diff < -5000 || diff > 5000 {
		t.Fatalf("大请求估算偏差过大: got %d, want ~%d", got, want)
	}
}

func TestTokenDensityFitResistsSingleOutlierJump(t *testing.T) {
	now := time.Date(2026, time.November, 20, 12, 0, 0, 0, time.UTC)
	var samples [][2]float64
	for _, base := range []float64{5000, 10000, 15000, 20000, 30000, 40000, 50000, 60000, 80000, 100000} {
		samples = append(samples, [2]float64{base, 10000 + base})
	}
	current := tokenDensityFitRow(samples, 1)
	current.SampleCount = int64(len(samples))
	current.DailySamples = 0
	current.SampleDay = now.Format("2006-01-02")
	next, accepted := nextTokenDensity(current, 60000, 20000, now)
	if !accepted {
		t.Fatal("有效观测应被接受")
	}
	if next.Density < 0.85 || next.Density > 1.1 {
		t.Fatalf("单条高密度样本不应整值跳变: density=%.4f", next.Density)
	}
	if next.FixedTokens < 12000 || next.FixedTokens > 18000 {
		t.Fatalf("单条高密度样本不应显著撼动固定开销: fixed=%.1f", next.FixedTokens)
	}
}
