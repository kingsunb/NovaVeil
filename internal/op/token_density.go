package op

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"sort"
	"sync"
	"time"

	"github.com/charmbracelet/log"
	"github.com/kingsunb/NovaVeil/internal/db"
	"github.com/kingsunb/NovaVeil/internal/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// DefaultTokenDensity 冷启动密度。
const DefaultTokenDensity = 4.0 / 7.1

// TokenDensityMinBase 最小样本基准。
const TokenDensityMinBase = 2000

const (
	tokenDensityBootstrapSamples = 10
	tokenDensityDailyLimit       = 3
	tokenDensityMinFitSamples    = 4
	tokenDensitySampleWindow     = 24
	tokenDensityMaxFixedTokens   = 1_000_000
)

type tokenDensitySample struct {
	Base   int64 `json:"base"`
	Prompt int64 `json:"prompt"`
}

type tokenDensityKey struct {
	channelID int
	model     string
}

type tokenDensityEntry struct {
	key      tokenDensityKey
	baseURL  string
	row      model.TokenDensity
	active   bool
	reported bool
}

// TokenDensitySnapshot 绑定观测生命周期。
type TokenDensitySnapshot struct {
	Density     float64
	FixedTokens float64
	entry       *tokenDensityEntry
}

// EstimateTokens 按当前拟合参数估算请求 token。
func (s TokenDensitySnapshot) EstimateTokens(base int) int {
	return EstimateTokensFromFit(base, s.Density, s.FixedTokens)
}

// EstimateTokensFromFit 按密度与固定开销估算请求 token。
func EstimateTokensFromFit(base int, density, fixedTokens float64) int {
	if base <= 0 {
		return 0
	}
	if math.IsNaN(density) || math.IsInf(density, 0) || density <= 0 {
		density = DefaultTokenDensity
	}
	if math.IsNaN(fixedTokens) || fixedTokens < 0 {
		fixedTokens = 0
	} else if math.IsInf(fixedTokens, 1) || fixedTokens > tokenDensityMaxFixedTokens {
		fixedTokens = tokenDensityMaxFixedTokens
	}
	scaled := float64(base)*density + fixedTokens
	maxInt := int(^uint(0) >> 1)
	if math.IsNaN(scaled) || math.IsInf(scaled, 1) || scaled >= float64(maxInt) {
		return maxInt
	}
	if scaled < 1 {
		return 1
	}
	return int(scaled)
}

// Learned 报告密度是否来自真实流量观测。
func (s TokenDensitySnapshot) Learned() bool {
	return s.entry != nil && s.entry.active
}

// SampleCount 返回已观测样本数, 未观测为 0。
func (s TokenDensitySnapshot) SampleCount() int64 {
	if s.entry == nil {
		return 0
	}
	return s.entry.row.SampleCount
}

var (
	tokenDensityMu    sync.Mutex
	tokenDensityCache = make(map[tokenDensityKey]*tokenDensityEntry)
)

// TokenDensitySnapshotGet 读取当前观测凭据。
func TokenDensitySnapshotGet(ctx context.Context, channelID int, baseURL, modelName string) (TokenDensitySnapshot, error) {
	fallback := TokenDensitySnapshot{Density: DefaultTokenDensity}
	if channelID <= 0 || modelName == "" || db.GetDB() == nil {
		return fallback, nil
	}
	tokenDensityMu.Lock()
	defer tokenDensityMu.Unlock()
	key := tokenDensityKey{channelID: channelID, model: modelName}
	if entry, ok := tokenDensityCache[key]; ok {
		if entry.baseURL != baseURL {
			return fallback, nil
		}
		if !entry.active {
			return TokenDensitySnapshot{Density: DefaultTokenDensity, entry: entry}, nil
		}
		return TokenDensitySnapshot{Density: entry.row.Density, FixedTokens: entry.row.FixedTokens, entry: entry}, nil
	}
	var target struct {
		BaseURL string
	}
	err := db.GetDB().WithContext(ctx).Table("channel_models").
		Select("channels.base_url").
		Joins("JOIN channels ON channels.id = channel_models.channel_id").
		Where("channel_models.channel_id = ? AND channel_models.name = ?", channelID, modelName).
		Take(&target).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return fallback, nil
	}
	if err != nil {
		return fallback, err
	}
	if target.BaseURL != baseURL {
		return fallback, nil
	}
	row, found, err := TokenDensityGet(ctx, channelID, modelName)
	if err != nil {
		return fallback, err
	}
	if !found {
		row = model.TokenDensity{ChannelID: channelID, Model: modelName, Density: DefaultTokenDensity}
	}
	samples, samplesErr := decodeTokenDensitySamples(row.FitSamples)
	if samplesErr != nil {
		row = model.TokenDensity{ChannelID: channelID, Model: modelName, Density: DefaultTokenDensity}
		samples = nil
	}
	row.Density = clampTokenDensity(row.Density)
	row.FixedTokens = sanitizeFixedTokens(row.FixedTokens)
	active := row.SampleCount > 0 && (len(samples) == 0 || len(samples) >= tokenDensityMinFitSamples)
	entry := &tokenDensityEntry{key: key, baseURL: baseURL, row: row, active: active}
	tokenDensityCache[key] = entry
	if !active {
		return TokenDensitySnapshot{Density: DefaultTokenDensity, entry: entry}, nil
	}
	return TokenDensitySnapshot{Density: row.Density, FixedTokens: row.FixedTokens, entry: entry}, nil
}

// TokenDensityObserve 仅写回有效观测。
func TokenDensityObserve(ctx context.Context, snapshot TokenDensitySnapshot, promptTokens int64, baseTokens int) (bool, error) {
	if snapshot.entry == nil {
		return false, nil
	}
	tokenDensityMu.Lock()
	defer tokenDensityMu.Unlock()
	entry := snapshot.entry
	if tokenDensityCache[entry.key] != entry {
		return false, nil
	}
	next, accepted := nextTokenDensity(entry.row, promptTokens, baseTokens, time.Now())
	if !accepted {
		return false, nil
	}
	if err := tokenDensitySave(ctx, next); err != nil {
		return false, err
	}
	entry.row = next
	entry.active = tokenDensityFitReady(next)
	observed := clampTokenDensity(float64(promptTokens) / float64(baseTokens))
	if !entry.reported {
		entry.reported = true
		log.Infof("token density %d:%s observed=%.4f density=%.4f fixed=%.1f prompt=%d base=%d samples=%d daily=%d", next.ChannelID, next.Model, observed, next.Density, next.FixedTokens, promptTokens, baseTokens, next.SampleCount, next.DailySamples)
	} else {
		log.Debugf("token density %d:%s observed=%.4f density=%.4f fixed=%.1f prompt=%d base=%d samples=%d daily=%d", next.ChannelID, next.Model, observed, next.Density, next.FixedTokens, promptTokens, baseTokens, next.SampleCount, next.DailySamples)
	}
	return true, nil
}

func nextTokenDensity(current model.TokenDensity, promptTokens int64, baseTokens int, now time.Time) (model.TokenDensity, bool) {
	if promptTokens <= 0 || baseTokens < TokenDensityMinBase {
		return current, false
	}
	day := now.Format("2006-01-02")
	daily := current.DailySamples
	if current.SampleDay != day {
		daily = 0
	}
	if current.SampleCount >= tokenDensityBootstrapSamples && daily >= tokenDensityDailyLimit {
		return current, false
	}
	samples, err := decodeTokenDensitySamples(current.FitSamples)
	if err != nil {
		return current, false
	}
	next := current
	x := float64(baseTokens)
	y := float64(promptTokens)
	samples = append(samples, tokenDensitySample{Base: int64(baseTokens), Prompt: promptTokens})
	if len(samples) > tokenDensitySampleWindow {
		samples = samples[len(samples)-tokenDensitySampleWindow:]
	}
	encoded, err := json.Marshal(samples)
	if err != nil {
		return current, false
	}
	next.FitSamples = string(encoded)
	if current.SampleCount == 0 {
		next.Density = clampTokenDensity(y / x)
		next.FixedTokens = 0
	} else if len(samples) >= tokenDensityMinFitSamples {
		next.FixedTokens, next.Density = fitTokenDensityFromSamples(samples, current.Density)
	} else {
		next.Density = clampTokenDensity(current.Density)
		next.FixedTokens = sanitizeFixedTokens(current.FixedTokens)
	}
	sampleCount := current.SampleCount + 1
	if current.SampleCount < tokenDensityBootstrapSamples {
		if sampleCount == tokenDensityBootstrapSamples {
			daily = 0
		} else {
			daily++
		}
	} else {
		daily++
	}
	next.SampleCount = sampleCount
	next.DailySamples = daily
	next.SampleDay = day
	model.SealTokenDensityFit(&next)
	return next, true
}

// fitTokenDensityFromSamples 用重复中位数回归抵抗高杠杆离群样本。
func fitTokenDensityFromSamples(samples []tokenDensitySample, previousDensity float64) (fixed, density float64) {
	if len(samples) == 0 {
		return 0, clampTokenDensity(previousDensity)
	}
	medians := make([]float64, 0, len(samples))
	for i := range samples {
		slopes := make([]float64, 0, len(samples)-1)
		for j := range samples {
			if i == j {
				continue
			}
			dx := float64(samples[j].Base) - float64(samples[i].Base)
			if dx == 0 {
				continue
			}
			dy := float64(samples[j].Prompt) - float64(samples[i].Prompt)
			slopes = append(slopes, dy/dx)
		}
		if len(slopes) > 0 {
			sort.Float64s(slopes)
			medians = append(medians, medianSorted(slopes))
		}
	}
	if len(medians) == 0 {
		density = previousDensity
		if math.IsNaN(density) || math.IsInf(density, 0) || density <= 0 {
			density = DefaultTokenDensity
		}
		density = clampTokenDensity(density)
	} else {
		sort.Float64s(medians)
		density = clampTokenDensity(medianSorted(medians))
	}
	intercepts := make([]float64, len(samples))
	for i, sample := range samples {
		intercepts[i] = float64(sample.Prompt) - density*float64(sample.Base)
	}
	sort.Float64s(intercepts)
	fixed = medianSorted(intercepts)
	if math.IsNaN(fixed) || fixed < 0 {
		fixed = 0
		ratios := make([]float64, len(samples))
		for i, sample := range samples {
			ratios[i] = float64(sample.Prompt) / float64(sample.Base)
		}
		sort.Float64s(ratios)
		density = clampTokenDensity(medianSorted(ratios))
	}
	return sanitizeFixedTokens(fixed), density
}

func medianSorted(values []float64) float64 {
	n := len(values)
	if n == 0 {
		return 0
	}
	if n%2 == 1 {
		return values[n/2]
	}
	lower, upper := values[n/2-1], values[n/2]
	return lower + (upper-lower)/2
}

func sanitizeFixedTokens(fixed float64) float64 {
	if math.IsNaN(fixed) || fixed < 0 {
		return 0
	}
	if math.IsInf(fixed, 1) || fixed > tokenDensityMaxFixedTokens {
		return tokenDensityMaxFixedTokens
	}
	return fixed
}

func decodeTokenDensitySamples(raw string) ([]tokenDensitySample, error) {
	if raw == "" {
		return nil, nil
	}
	var samples []tokenDensitySample
	if err := json.Unmarshal([]byte(raw), &samples); err != nil {
		return nil, err
	}
	for _, sample := range samples {
		if sample.Base <= 0 || sample.Prompt <= 0 {
			return nil, errors.New("invalid token density sample")
		}
	}
	return samples, nil
}

func tokenDensityFitReady(row model.TokenDensity) bool {
	if row.SampleCount <= 0 {
		return false
	}
	samples, err := decodeTokenDensitySamples(row.FitSamples)
	if err != nil {
		return false
	}
	return len(samples) == 0 || len(samples) >= tokenDensityMinFitSamples
}

func clampTokenDensity(density float64) float64 {
	if math.IsNaN(density) || math.IsInf(density, 0) {
		return DefaultTokenDensity
	}
	return max(0.25, min(16, density))
}

func invalidateChannelTokenDensity(channelID int) {
	for key := range tokenDensityCache {
		if key.channelID == channelID {
			delete(tokenDensityCache, key)
		}
	}
}

func invalidateMissingModelTokenDensity(channelID int, models []model.ChannelModel) {
	retained := make(map[string]bool, len(models))
	for _, channelModel := range models {
		retained[channelModel.Name] = true
	}
	for key := range tokenDensityCache {
		if key.channelID == channelID && !retained[key.model] {
			delete(tokenDensityCache, key)
		}
	}
}

// TokenDensityView 密度展示行。
type TokenDensityView struct {
	ChannelID   int       `json:"channel_id"`
	ChannelName string    `json:"channel_name"`
	Model       string    `json:"model"`
	Density     float64   `json:"density"`
	FixedTokens float64   `json:"fixed_tokens"`
	SampleCount int64     `json:"sample_count"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// TokenDensityGet 读取密度。
func TokenDensityGet(ctx context.Context, channelID int, modelName string) (model.TokenDensity, bool, error) {
	if db.GetDB() == nil {
		return model.TokenDensity{}, false, nil
	}
	var row model.TokenDensity
	err := db.GetDB().WithContext(ctx).
		Where("channel_id = ? AND model = ?", channelID, modelName).
		First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return model.TokenDensity{}, false, nil
	}
	if err != nil {
		return model.TokenDensity{}, false, err
	}
	if !model.IsValidTokenDensityFit(row) {
		return model.TokenDensity{}, false, nil
	}
	return row, true, nil
}

// TokenDensitySave 写入密度。
func TokenDensitySave(ctx context.Context, channelID int, modelName string, density float64, sampleCount int64, dailySamples int, sampleDay string) error {
	tokenDensityMu.Lock()
	defer tokenDensityMu.Unlock()
	row := model.TokenDensity{
		ChannelID:    channelID,
		Model:        modelName,
		Density:      density,
		SampleCount:  sampleCount,
		DailySamples: dailySamples,
		SampleDay:    sampleDay,
	}
	if err := tokenDensitySave(ctx, row); err != nil {
		return err
	}
	delete(tokenDensityCache, tokenDensityKey{channelID: channelID, model: modelName})
	return nil
}

func tokenDensitySave(ctx context.Context, next model.TokenDensity) error {
	if db.GetDB() == nil {
		return nil
	}
	row := model.TokenDensity{
		ChannelID:     next.ChannelID,
		Model:         next.Model,
		Density:       next.Density,
		FixedTokens:   next.FixedTokens,
		SampleCount:   next.SampleCount,
		DailySamples:  next.DailySamples,
		SampleDay:     next.SampleDay,
		FitSamples:    next.FitSamples,
		FitVersion:    next.FitVersion,
		FitChecksum:   next.FitChecksum,
		UpdatedAt:     time.Now(),
	}
	model.SealTokenDensityFit(&row)
	return db.GetDB().WithContext(ctx).Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "channel_id"}, {Name: "model"}},
		DoUpdates: clause.Assignments(map[string]any{
			"density":         row.Density,
			"fixed_tokens":    row.FixedTokens,
			"sample_count":    row.SampleCount,
			"daily_samples":   row.DailySamples,
			"sample_day":      row.SampleDay,
			"fit_samples":     row.FitSamples,
			"fit_version":     row.FitVersion,
			"fit_checksum":    row.FitChecksum,
			"updated_at":      row.UpdatedAt,
		}),
	}).Create(&row).Error
}

// TokenDensityList 列出密度。
func TokenDensityList(ctx context.Context) ([]TokenDensityView, error) {
	if db.GetDB() == nil {
		return []TokenDensityView{}, nil
	}
	var rows []struct {
		ChannelID    int
		ChannelName  string
		Model        string
		Density      float64
		FixedTokens  float64
		SampleCount  int64
		DailySamples int
		SampleDay    string
		FitSamples   string
		FitVersion   int
		FitChecksum  string
		UpdatedAt    time.Time
	}
	err := db.GetDB().WithContext(ctx).
		Table("token_densities").
		Select("token_densities.channel_id, channels.name AS channel_name, token_densities.model, token_densities.density, token_densities.fixed_tokens, token_densities.sample_count, token_densities.daily_samples, token_densities.sample_day, token_densities.fit_samples, token_densities.fit_version, token_densities.fit_checksum, token_densities.updated_at").
		Joins("LEFT JOIN channels ON channels.id = token_densities.channel_id").
		Order("token_densities.channel_id, token_densities.model").
		Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	views := make([]TokenDensityView, 0, len(rows))
	for _, row := range rows {
		if !model.IsValidTokenDensityFit(model.TokenDensity{
			ChannelID:    row.ChannelID,
			Model:        row.Model,
			Density:      row.Density,
			FixedTokens:  row.FixedTokens,
			SampleCount:  row.SampleCount,
			DailySamples: row.DailySamples,
			SampleDay:    row.SampleDay,
			FitSamples:   row.FitSamples,
			FitVersion:   row.FitVersion,
			FitChecksum:  row.FitChecksum,
		}) {
			continue
		}
		views = append(views, TokenDensityView{
			ChannelID:   row.ChannelID,
			ChannelName: row.ChannelName,
			Model:       row.Model,
			Density:     row.Density,
			FixedTokens: row.FixedTokens,
			SampleCount: row.SampleCount,
			UpdatedAt:   row.UpdatedAt,
		})
	}
	return views, nil
}

// TokenDensityDelete 删除密度。
func TokenDensityDelete(ctx context.Context, channelID int, modelName string) error {
	if db.GetDB() == nil {
		return nil
	}
	tokenDensityMu.Lock()
	defer tokenDensityMu.Unlock()
	if err := db.GetDB().WithContext(ctx).
		Where("channel_id = ? AND model = ?", channelID, modelName).
		Delete(&model.TokenDensity{}).Error; err != nil {
		return err
	}
	delete(tokenDensityCache, tokenDensityKey{channelID: channelID, model: modelName})
	return nil
}

// TokenDensityClear 清空密度。
func TokenDensityClear(ctx context.Context) error {
	if db.GetDB() == nil {
		return nil
	}
	tokenDensityMu.Lock()
	defer tokenDensityMu.Unlock()
	if err := db.GetDB().WithContext(ctx).
		Where("1 = 1").
		Delete(&model.TokenDensity{}).Error; err != nil {
		return err
	}
	clear(tokenDensityCache)
	return nil
}
