package relay

import (
	"encoding/xml"
	"strings"
	"unicode"

	"github.com/tidwall/gjson"

	"github.com/kingsunb/NovaVeil/internal/model"
)

// resolveOpencodeClientEnv 解析客户端环境声明并合并后台覆盖。
func resolveOpencodeClientEnv(body []byte, protocol string) model.PromptEnvironment {
	return mergeOpencodePromptEnv(ocPromptEnvironmentSetting(), parseOpencodeClientEnv(body, protocol))
}

// mergeOpencodePromptEnv 后台显式值优先, 客户端声明只补空位。
func mergeOpencodePromptEnv(base, fill model.PromptEnvironment) model.PromptEnvironment {
	out := base
	if out.WorkingDirectory == "" {
		out.WorkingDirectory = fill.WorkingDirectory
	}
	if out.WorkspaceRoot == "" {
		out.WorkspaceRoot = fill.WorkspaceRoot
	}
	if out.Platform == "" {
		out.Platform = fill.Platform
	}
	if out.IsGitRepo == nil && fill.IsGitRepo != nil {
		value := *fill.IsGitRepo
		out.IsGitRepo = &value
	}
	return out
}

// parseOpencodeClientEnv 从客户端原始请求提取 <env> 与 Codex 环境声明。
func parseOpencodeClientEnv(body []byte, protocol string) model.PromptEnvironment {
	var env model.PromptEnvironment
	addEnv := func(content gjson.Result) {
		for _, text := range opencodeEnvTexts(content) {
			env = mergeOpencodePromptEnv(env, parseOpencodeEnvBlock(text))
		}
	}
	addCodex := func(content gjson.Result) {
		for _, text := range opencodeEnvTexts(content) {
			env = mergeOpencodePromptEnv(env, parseCodexEnvBlock(text))
		}
	}
	switch protocol {
	case model.UpstreamProtocolChat:
		for _, msg := range gjson.GetBytes(body, "messages").Array() {
			switch msg.Get("role").String() {
			case "system", "developer":
				addEnv(msg.Get("content"))
			}
		}
	case model.UpstreamProtocolAnthropic:
		addEnv(gjson.GetBytes(body, "system"))
	case model.UpstreamProtocolResponses:
		addEnv(gjson.GetBytes(body, "instructions"))
		if input := gjson.GetBytes(body, "input"); input.Type == gjson.String {
			env = mergeOpencodePromptEnv(env, parseCodexEnvBlock(input.String()))
		}
		for _, msg := range gjson.GetBytes(body, "input").Array() {
			switch msg.Get("role").String() {
			case "system", "developer":
				addEnv(msg.Get("content"))
			case "user":
				addCodex(msg.Get("content"))
			}
		}
	}
	return env
}

// opencodeEnvTexts 提取 direct text / input_text 分块的正文。
func opencodeEnvTexts(content gjson.Result) []string {
	if content.Type == gjson.String {
		return []string{content.String()}
	}
	var texts []string
	for _, block := range content.Array() {
		switch block.Get("type").String() {
		case "text", "input_text":
			if text := block.Get("text").String(); text != "" {
				texts = append(texts, text)
			}
		}
	}
	return texts
}

// parseOpencodeEnvBlock 解析 <env> 块内的四行环境字段。
func parseOpencodeEnvBlock(text string) model.PromptEnvironment {
	var env model.PromptEnvironment
	inside := false
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		switch line {
		case "<env>":
			inside = true
			continue
		case "</env>":
			return env
		}
		if !inside {
			continue
		}
		label, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		applyOpencodeEnvField(&env, strings.TrimSpace(label), strings.TrimSpace(value))
	}
	return env
}

// codexEnvironmentContext 是 Codex 客户端 <environment_context> 的字段集。
type codexEnvironmentContext struct {
	Cwd           string `xml:"cwd"`
	WorkspaceRoot string `xml:"workspace_root"`
	Platform      string `xml:"platform"`
	IsGitRepo     string `xml:"is_git_repo"`
}

// parseCodexEnvBlock 解析 Codex 独立环境消息。
func parseCodexEnvBlock(text string) model.PromptEnvironment {
	var env model.PromptEnvironment
	trimmed := strings.TrimSpace(text)
	if !strings.HasPrefix(trimmed, "<environment_context>") {
		return env
	}
	var ctx codexEnvironmentContext
	if xml.Unmarshal([]byte(trimmed), &ctx) != nil {
		return env
	}
	applyOpencodeEnvField(&env, "Working directory", ctx.Cwd)
	applyOpencodeEnvField(&env, "Workspace root folder", ctx.WorkspaceRoot)
	applyOpencodeEnvField(&env, "Platform", ctx.Platform)
	applyOpencodeEnvField(&env, "Is directory a git repo", ctx.IsGitRepo)
	return env
}

// applyOpencodeEnvField 按标签写入单个字段, 非法值忽略。
func applyOpencodeEnvField(env *model.PromptEnvironment, label, value string) {
	value = strings.TrimSpace(value)
	if value == "" || strings.EqualFold(value, "unknown") {
		return
	}
	pathValue, ok := sanitizeOpencodeEnvValue(value)
	switch label {
	case "Working directory":
		if ok {
			env.WorkingDirectory = pathValue
		}
	case "Workspace root folder":
		if ok {
			env.WorkspaceRoot = pathValue
		}
	case "Platform":
		switch value {
		case "linux", "darwin", "win32":
			env.Platform = value
		}
	case "Is directory a git repo":
		switch strings.ToLower(value) {
		case "yes", "true":
			flag := true
			env.IsGitRepo = &flag
		case "no", "false":
			flag := false
			env.IsGitRepo = &flag
		}
	}
}

// sanitizeOpencodeEnvValue 限制路径长度并拒绝控制字符与尖括号。
func sanitizeOpencodeEnvValue(value string) (string, bool) {
	if len(value) > model.PromptEnvironmentMaxLen {
		return "", false
	}
	for _, r := range value {
		if unicode.IsControl(r) || r == '<' || r == '>' || r == '\u2028' || r == '\u2029' {
			return "", false
		}
	}
	return value, true
}
