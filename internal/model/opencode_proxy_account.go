package model

import "time"

// OpenCode 免费档渠道账号台账的来源与探测结论。
const (
	// OpencodeAccountSourceGenerated 账号由体检页生成/粘贴录入。
	OpencodeAccountSourceGenerated = "generated"
	// OpencodeAccountSourceTraffic 账号由转发流量学习产生。
	OpencodeAccountSourceTraffic = "traffic"

	// OpencodeAccountOutcomeHealthy 最近一次探测健康(2xx)。
	OpencodeAccountOutcomeHealthy = "healthy"
	// OpencodeAccountOutcomeRejected 最近一次探测被上游拒绝(403/429)。
	OpencodeAccountOutcomeRejected = "rejected"
	// OpencodeAccountOutcomeError 最近一次探测失败(基础设施层, 不代表账号被封)。
	OpencodeAccountOutcomeError = "error"
)

// OpencodeProxyAccount 是 OpenCode 免费档渠道用过的代理账号(出口 IP)。
// 成功与 403/429 冷却是两件事, 被拒账号同样落库; 体检页生成的账号在探测前
// 即以未探测状态落账, 供页面长期展示与筛选。
type OpencodeProxyAccount struct {
	ID            uint      `gorm:"primarykey" json:"id"`
	ChannelID     int       `gorm:"uniqueIndex:idx_oc_proxy_channel_key_account;not null" json:"channel_id"`
	KeyID         string    `gorm:"uniqueIndex:idx_oc_proxy_channel_key_account;size:16;not null;default:''" json:"key_id"`
	Account       string    `gorm:"uniqueIndex:idx_oc_proxy_channel_key_account;size:128;not null" json:"account"`
	LastSuccessAt time.Time `gorm:"not null" json:"last_success_at"`
	CooldownUntil time.Time `json:"cooldown_until"`
	// Source 是账号来源: generated(体检录入)/traffic(转发学习); 空=历史数据, 视同 traffic。
	Source string `json:"source"`
	// LastProbeAt/LastProbeOutcome/LastProbeStatus 是最近一次体检结论; Outcome 为空表示未探测。
	LastProbeAt      time.Time `json:"last_probe_at"`
	LastProbeOutcome string    `json:"last_probe_outcome"`
	LastProbeStatus  int       `json:"last_probe_status"`
	// SuccessCount 是累计成功请求数(真实转发 + 体检); SuccessDays 是有成功请求的
	// UTC 日天数; LastSuccessDay 是最近成功的日键, 用于跨天判定。
	// RealSuccessCount/RealFailureCount 是下游真实转发的成功/失败数; ProbeSuccessCount
	// 是体检探测的成功数; 三者按来源拆分, SuccessCount 仍为两路合计。
	SuccessCount      int64     `json:"success_count"`
	RealSuccessCount  int64     `json:"real_success_count"`
	RealFailureCount  int64     `json:"real_failure_count"`
	ProbeSuccessCount int64     `json:"probe_success_count"`
	SuccessDays       int       `json:"success_days"`
	LastSuccessDay    string    `json:"last_success_day"`
	// 24h 失败翻滚窗口, 计满触发冷却, 随失败落库供重启恢复。
	FailureWindowStart time.Time `json:"failure_window_start"`
	FailureWindowCount int       `json:"failure_window_count"`
	RateLimitDay       string    `gorm:"size:10;not null;default:''" json:"-"`
	RateLimitCount     int       `gorm:"not null;default:0" json:"-"`
	CreatedAt          time.Time `json:"created_at"`
	UpdatedAt          time.Time `json:"updated_at"`
}

// TableName 固定表名, 避免 GORM 复数化差异。
func (OpencodeProxyAccount) TableName() string { return "opencode_proxy_accounts" }
