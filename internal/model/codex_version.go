package model

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

const (
	CodexTemplateVersion    = "0.180.0"
	CodexVersionPlaceholder = "{codex_version}"
	codexTemplateUserAgent  = "codex-tui/" + CodexVersionPlaceholder + " (Windows 10.0.26200; x86_64) WindowsTerminal (codex-tui; " + CodexVersionPlaceholder + ")"
	codexTemplateName       = "codex"
)

var codexSemVerPattern = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)

var codexTemplateVersionPattern = regexp.MustCompile(
	"^" + strings.ReplaceAll(regexp.QuoteMeta(codexTemplateUserAgent), regexp.QuoteMeta(CodexVersionPlaceholder), `((?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*))`) + "$",
)

// SemVer 保存严格三段版本号。
type SemVer struct {
	Major int
	Minor int
	Patch int
}

// ParseSemVer 解析严格三段数字版本号；不接受前缀、预发布标识或前导零。
func ParseSemVer(value string) (SemVer, bool) {
	matches := codexSemVerPattern.FindStringSubmatch(value)
	if len(matches) != 4 {
		return SemVer{}, false
	}
	major, majorErr := strconv.Atoi(matches[1])
	minor, minorErr := strconv.Atoi(matches[2])
	patch, patchErr := strconv.Atoi(matches[3])
	if majorErr != nil || minorErr != nil || patchErr != nil {
		return SemVer{}, false
	}
	return SemVer{Major: major, Minor: minor, Patch: patch}, true
}

// IsValidSemVer 报告是否为严格三段版本号。
func IsValidSemVer(value string) bool {
	_, ok := ParseSemVer(value)
	return ok
}

// CompareSemVer 比较两个版本号；第二个返回值为 false 表示格式非法。
func CompareSemVer(a, b string) (int, bool) {
	versionA, ok := ParseSemVer(a)
	if !ok {
		return 0, false
	}
	versionB, ok := ParseSemVer(b)
	if !ok {
		return 0, false
	}
	if versionA.Major != versionB.Major {
		if versionA.Major < versionB.Major {
			return -1, true
		}
		return 1, true
	}
	if versionA.Minor != versionB.Minor {
		if versionA.Minor < versionB.Minor {
			return -1, true
		}
		return 1, true
	}
	if versionA.Patch != versionB.Patch {
		if versionA.Patch < versionB.Patch {
			return -1, true
		}
		return 1, true
	}
	return 0, true
}

// CodexVersionState 保存 Codex 模板远程版本检测状态。
type CodexVersionState struct {
	LatestVersion  string `json:"latest_version"`
	AppliedVersion string `json:"applied_version"`
	CheckedAt      int64  `json:"checked_at"`
	LastError      string `json:"last_error"`
}

// Validate 校验状态中的版本号与时间戳。
func (s CodexVersionState) Validate() error {
	if s.LatestVersion != "" && !IsValidSemVer(s.LatestVersion) {
		return fmt.Errorf("codex latest_version 必须是三段版本号")
	}
	if s.AppliedVersion != "" && !IsValidSemVer(s.AppliedVersion) {
		return fmt.Errorf("codex applied_version 必须是三段版本号")
	}
	if s.CheckedAt < 0 {
		return fmt.Errorf("codex checked_at 不能为负数")
	}
	return nil
}

func defaultCodexVersionStateJSON() string {
	value, err := json.Marshal(CodexVersionState{})
	if err != nil {
		return `{"latest_version":"","applied_version":"","checked_at":0,"last_error":""}`
	}
	return string(value)
}

// EffectiveCodexVersion 取内置版本与已应用远程版本中的较高者。
func EffectiveCodexVersion(state CodexVersionState) string {
	effective := CodexTemplateVersion
	if cmp, ok := CompareSemVer(state.AppliedVersion, effective); ok && cmp > 0 {
		effective = state.AppliedVersion
	}
	return effective
}

// NormalizeHeaderTemplates 只规范化 codex 模板的旧版 User-Agent。
func NormalizeHeaderTemplates(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return raw, nil
	}
	var templates []HeaderTemplate
	if err := json.Unmarshal([]byte(trimmed), &templates); err != nil {
		return "", fmt.Errorf("请求头模板必须是合法的 JSON 数组")
	}
	changed := false
	for i := range templates {
		if templates[i].Name != codexTemplateName {
			continue
		}
		for j := range templates[i].Headers {
			header := &templates[i].Headers[j]
			if !strings.EqualFold(header.HeaderKey, "user-agent") {
				continue
			}
			matches := codexTemplateVersionPattern.FindStringSubmatch(header.HeaderValue)
			if len(matches) == 3 && matches[1] == matches[2] {
				header.HeaderValue = codexTemplateUserAgent
				changed = true
			}
		}
	}
	if !changed {
		return raw, nil
	}
	out, err := json.Marshal(templates)
	if err != nil {
		return "", fmt.Errorf("序列化请求头模板失败: %w", err)
	}
	return string(out), nil
}

// RenderHeaderTemplates 把模板中的版本占位符替换为当前有效版本。
func RenderHeaderTemplates(raw, version string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return raw, nil
	}
	if version == "" {
		version = CodexTemplateVersion
	}
	if !IsValidSemVer(version) {
		return "", fmt.Errorf("Codex 模板版本格式无效: %q", version)
	}
	var templates []HeaderTemplate
	if err := json.Unmarshal([]byte(trimmed), &templates); err != nil {
		return "", fmt.Errorf("请求头模板必须是合法的 JSON 数组")
	}
	changed := false
	for i := range templates {
		for j := range templates[i].Headers {
			header := &templates[i].Headers[j]
			if !strings.Contains(header.HeaderValue, CodexVersionPlaceholder) {
				continue
			}
			header.HeaderValue = strings.ReplaceAll(header.HeaderValue, CodexVersionPlaceholder, version)
			changed = true
		}
	}
	if !changed {
		return raw, nil
	}
	out, err := json.Marshal(templates)
	if err != nil {
		return "", fmt.Errorf("序列化请求头模板失败: %w", err)
	}
	return string(out), nil
}
