package model

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"time"
)

// TokenDensityFitVersion 是两段式拟合持久化格式版本。
const TokenDensityFitVersion = 1

// TokenDensity 渠道模型密度观测。
type TokenDensity struct {
	ID           uint      `json:"id" gorm:"primaryKey"`
	ChannelID    int       `json:"channel_id" gorm:"uniqueIndex:idx_token_density_channel_model;not null"`
	Model        string    `json:"model" gorm:"uniqueIndex:idx_token_density_channel_model;size:191;not null"`
	Density      float64   `json:"density" gorm:"not null"`
	FixedTokens  float64   `json:"fixed_tokens" gorm:"not null;default:0"`
	SampleCount  int64     `json:"sample_count" gorm:"not null;default:0"`
	DailySamples int       `json:"daily_samples" gorm:"not null;default:0"`
	SampleDay    string    `json:"sample_day" gorm:"size:10;not null;default:''"`
	FitSamples   string    `json:"-" gorm:"type:text"`
	FitVersion   int       `json:"-" gorm:"not null;default:0"`
	FitChecksum  string    `json:"-" gorm:"size:64;not null;default:''"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// TableName 固定表名。
func (TokenDensity) TableName() string {
	return "token_densities"
}

type tokenDensityFitPayload struct {
	ChannelID    int
	Model        string
	Density      float64
	FixedTokens  float64
	SampleCount  int64
	DailySamples int
	SampleDay    string
	FitSamples   string
	FitVersion   int
}

// TokenDensityFitChecksum 校验拟合字段与旧版覆盖写入的兼容性。
func TokenDensityFitChecksum(row TokenDensity) string {
	raw, err := json.Marshal(tokenDensityFitPayload{
		ChannelID:    row.ChannelID,
		Model:        row.Model,
		Density:      row.Density,
		FixedTokens:  row.FixedTokens,
		SampleCount:  row.SampleCount,
		DailySamples: row.DailySamples,
		SampleDay:    row.SampleDay,
		FitSamples:   row.FitSamples,
		FitVersion:   row.FitVersion,
	})
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// SealTokenDensityFit 写入当前格式版本与校验和。
func SealTokenDensityFit(row *TokenDensity) {
	row.FitVersion = TokenDensityFitVersion
	row.FitChecksum = TokenDensityFitChecksum(*row)
}

// IsValidTokenDensityFit 报告持久化行是否属于当前拟合格式且未被旧版改写。
func IsValidTokenDensityFit(row TokenDensity) bool {
	return row.FitVersion == TokenDensityFitVersion &&
		row.FitChecksum != "" &&
		row.FitChecksum == TokenDensityFitChecksum(row)
}
