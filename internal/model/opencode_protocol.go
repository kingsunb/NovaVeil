package model

import (
	"errors"
	"strings"
)

// 渠道模型的上游原生协议。空字符串表示沿用渠道类型，与未引入该字段时的行为一致。
const (
	UpstreamProtocolChat      = "chat"
	UpstreamProtocolResponses = "responses"
	UpstreamProtocolAnthropic = "anthropic"
)

// CanonicalUpstreamProtocol 校验并规范化模型行上的上游协议。
// 只接受空字符串、chat、responses、anthropic；前后空白会被去掉。
func CanonicalUpstreamProtocol(raw string) (string, error) {
	switch strings.TrimSpace(raw) {
	case "":
		return "", nil
	case UpstreamProtocolChat, UpstreamProtocolResponses, UpstreamProtocolAnthropic:
		return strings.TrimSpace(raw), nil
	default:
		return "", errInvalidUpstreamProtocol
	}
}

// errInvalidUpstreamProtocol 是协议取值超出允许集合时的错误。
var errInvalidUpstreamProtocol = errors.New("上游协议只允许空、chat、responses、anthropic")

// OpenCodeTier 按渠道 BaseURL 区分 OpenCode 的 Zen 与 Go 档。
// 无法识别时返回空字符串。Go 必须先于 Zen 判断，因为 /zen/go 和 /zen/v1 同时包含 /zen。
//
// 端点演变：opencode v2 官方客户端(packages/ai/src/providers/opencode-zen.ts)用
// https://opencode.ai/zen/v1 作为统一推理端点(免费/付费靠 apiKey 区分)。第三方
// opencode2api(2026-10-14)观察到免费流量迁移至 https://opencode.ai/inference。
// NovaVeil 内置免费档用 /inference，付费档用 /zen/v1；旧端点 /zen 与 /zen/go
// 保留识别以兼容已落库的自定义渠道。
func OpenCodeTier(baseURL string) string {
	value := strings.ToLower(strings.TrimSpace(baseURL))
	switch {
	case strings.Contains(value, "/zen/go"), strings.Contains(value, "/zen/v1"):
		return "go"
	case strings.Contains(value, "/zen"), strings.Contains(value, "/inference"):
		return "zen"
	default:
		return ""
	}
}

// OpencodeZenSeedProtocols 是从 models.opencode.ai 的 opencode 提供方核实过的
// Zen 出厂手工模型协议。绝大多数免费模型继承提供方 @ai-sdk/openai-compatible，
// 对应 Chat Completions；muse-spark contributor 免费模型在模型级
// provider.npm=@ai-sdk/openai，出站必须走 Responses API，否则会被上游以
// tools[0] missing required field name 拒绝。未列入的名字不猜测。
var OpencodeZenSeedProtocols = map[string]string{
	"deepseek-v4-flash-free":          UpstreamProtocolChat,
	"mimo-v2.5-free":                  UpstreamProtocolChat,
	"hy3-free":                        UpstreamProtocolChat,
	"nemotron-3-ultra-free":           UpstreamProtocolChat,
	"nemotron-3.5-lightning-free":     UpstreamProtocolChat,
	"laguna-s-2.1-free":               UpstreamProtocolChat,
	"muse-spark-1.2-contributor-free": UpstreamProtocolResponses,
	"muse-spark-1.3-contributor-free": UpstreamProtocolResponses,
}

// OpencodeSeedProtocols 返回该 BaseURL 档位上已核实的出厂协议副本。
// Go 档出厂没有手工模型，公开目录里也没有与 Zen 六个名字相同的条目，因此返回 nil。
func OpencodeSeedProtocols(baseURL string) map[string]string {
	if OpenCodeTier(baseURL) != "zen" {
		return nil
	}
	out := make(map[string]string, len(OpencodeZenSeedProtocols))
	for name, protocol := range OpencodeZenSeedProtocols {
		out[name] = protocol
	}
	return out
}

// OpenCode 免费档官方客户端指纹版本；取 2026-12-30 官方 @opencode/cli 2.7.0 二进制内嵌 UA。
const opencodeV2ClientVersion = "2.7.0"

// OpencodeV2UserAgent 返回官方 v2 客户端的 User-Agent。
func OpencodeV2UserAgent() string {
	return "opencode/latest/" + opencodeV2ClientVersion + "/cli"
}
