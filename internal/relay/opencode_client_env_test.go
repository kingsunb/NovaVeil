package relay

import (
	"testing"

	"github.com/kingsunb/NovaVeil/internal/model"
)

func TestParseOpencodeClientEnvChatSystemBlock(t *testing.T) {
	body := []byte(`{"messages":[{"role":"system","content":"<env>\n  Working directory: /a b\n  Workspace root folder: /a\n  Is directory a git repo: yes\n  Platform: darwin\n</env>"}]}`)
	env := parseOpencodeClientEnv(body, model.UpstreamProtocolChat)
	if env.WorkingDirectory != "/a b" || env.WorkspaceRoot != "/a" || env.Platform != "darwin" || env.IsGitRepo == nil || !*env.IsGitRepo {
		t.Fatalf("unexpected env: %+v", env)
	}
}

func TestParseOpencodeClientEnvCodexContext(t *testing.T) {
	body := []byte(`{"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"<environment_context>\n  <cwd>/codex/proj</cwd>\n  <platform>win32</platform>\n  <is_git_repo>false</is_git_repo>\n</environment_context>"}]}]}`)
	env := parseOpencodeClientEnv(body, model.UpstreamProtocolResponses)
	if env.WorkingDirectory != "/codex/proj" || env.Platform != "win32" || env.IsGitRepo == nil || *env.IsGitRepo {
		t.Fatalf("unexpected codex env: %+v", env)
	}
}

func TestParseOpencodeClientEnvIgnoresInvalidPlatform(t *testing.T) {
	body := []byte(`{"messages":[{"role":"system","content":"<env>\n  Platform: solaris\n  Working directory: /x\n</env>"}]}`)
	env := parseOpencodeClientEnv(body, model.UpstreamProtocolChat)
	if env.Platform != "" || env.WorkingDirectory != "/x" {
		t.Fatalf("invalid platform should be ignored: %+v", env)
	}
}

func TestMergeOpencodePromptEnvSettingWins(t *testing.T) {
	setting := model.PromptEnvironment{Platform: "linux"}
	client := model.PromptEnvironment{Platform: "win32", WorkingDirectory: "/c"}
	out := mergeOpencodePromptEnv(setting, client)
	if out.Platform != "linux" || out.WorkingDirectory != "/c" {
		t.Fatalf("setting should win, client fills gap: %+v", out)
	}
}
