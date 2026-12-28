package model

import (
	"encoding/json"
	"strings"
	"testing"
)

func codexDefaultUserAgent(t *testing.T) string {
	t.Helper()
	for _, tpl := range DefaultHeaderTemplates() {
		if tpl.Name != "codex" {
			continue
		}
		for _, header := range tpl.Headers {
			if strings.EqualFold(header.HeaderKey, "user-agent") {
				return header.HeaderValue
			}
		}
	}
	t.Fatal("缺省模板缺少 codex user-agent")
	return ""
}

func TestDefaultCodexTemplateUsesVersionPlaceholder(t *testing.T) {
	ua := codexDefaultUserAgent(t)
	if ua != codexTemplateUserAgent {
		t.Fatalf("codex user-agent = %q, want placeholder template", ua)
	}
	if strings.Count(ua, CodexVersionPlaceholder) != 2 {
		t.Fatalf("codex user-agent placeholders = %d, want 2: %q", strings.Count(ua, CodexVersionPlaceholder), ua)
	}
	rendered, err := RenderHeaderTemplates(defaultHeaderTemplatesJSON(), CodexTemplateVersion)
	if err != nil {
		t.Fatalf("render default templates: %v", err)
	}
	if strings.Contains(rendered, CodexVersionPlaceholder) {
		t.Fatalf("rendered templates still contain placeholder: %s", rendered)
	}
	if strings.Count(rendered, CodexTemplateVersion) != 2 {
		t.Fatalf("rendered templates missing version %s twice: %s", CodexTemplateVersion, rendered)
	}
}

func TestNormalizeHeaderTemplatesLegacyFactoryUserAgent(t *testing.T) {
	for _, version := range []string{"0.147.0", "0.154.0", "0.167.0", "0.172.0", "0.180.0"} {
		raw := `[{"name":"codex","headers":[{"header_key":"originator","header_value":"codex-tui"},{"header_key":"user-agent","header_value":"codex-tui/` + version + ` (Windows 10.0.26200; x86_64) WindowsTerminal (codex-tui; ` + version + `)"}]}]`
		got, err := NormalizeHeaderTemplates(raw)
		if err != nil {
			t.Fatalf("normalize %s: %v", version, err)
		}
		if strings.Contains(got, version) || !strings.Contains(got, CodexVersionPlaceholder) {
			t.Fatalf("legacy %s not normalized to placeholder: %s", version, got)
		}
		var templates []HeaderTemplate
		if err := json.Unmarshal([]byte(got), &templates); err != nil {
			t.Fatalf("unmarshal normalized: %v", err)
		}
		if templates[0].Headers[0].HeaderValue != "codex-tui" || templates[0].Headers[1].HeaderValue != codexTemplateUserAgent {
			t.Fatalf("normalized headers = %+v", templates[0].Headers)
		}
	}
}

func TestNormalizeHeaderTemplatesKeepsCustomValues(t *testing.T) {
	cases := []string{
		`[{"name":"codex","headers":[{"header_key":"user-agent","header_value":"codex-tui/0.180.0 (Linux; x86_64) Terminal"}]}]`,
		`[{"name":"codex","headers":[{"header_key":"user-agent","header_value":"codex-tui/0.171.0 (Windows 10.0.26200; x86_64) WindowsTerminal (codex-tui; 0.172.0)"}]}]`,
		`[{"name":"codex","headers":[{"header_key":"user-agent","header_value":"codex-tui/00.180.0 (Windows 10.0.26200; x86_64) WindowsTerminal (codex-tui; 00.180.0)"}]}]`,
		`[{"name":"custom","headers":[{"header_key":"user-agent","header_value":"custom/1.0.0"}]}]`,
		`[{"name":"my-codex","headers":[{"header_key":"user-agent","header_value":"codex-tui/0.180.0 (Windows 10.0.26200; x86_64) WindowsTerminal (codex-tui; 0.180.0)"}]}]`,
	}
	for _, raw := range cases {
		got, err := NormalizeHeaderTemplates(raw)
		if err != nil {
			t.Fatalf("normalize custom template: %v", err)
		}
		if got != raw {
			t.Fatalf("custom template changed:\n got %s\nwant %s", got, raw)
		}
	}
	if _, err := NormalizeHeaderTemplates("{"); err == nil {
		t.Fatal("invalid JSON must fail")
	}
}

func TestRenderHeaderTemplatesAndRoundTrip(t *testing.T) {
	rendered, err := RenderHeaderTemplates(defaultHeaderTemplatesJSON(), "0.181.0")
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	normalized, err := NormalizeHeaderTemplates(rendered)
	if err != nil {
		t.Fatalf("normalize rendered: %v", err)
	}
	if normalized != defaultHeaderTemplatesJSON() {
		t.Fatalf("round trip mismatch:\n got %s\nwant %s", normalized, defaultHeaderTemplatesJSON())
	}
	if _, err := RenderHeaderTemplates(defaultHeaderTemplatesJSON(), "v0.181.0"); err == nil {
		t.Fatal("invalid version must fail")
	}
	if _, err := RenderHeaderTemplates("{", CodexTemplateVersion); err == nil {
		t.Fatal("invalid template JSON must fail")
	}
	empty, err := RenderHeaderTemplates(" ", CodexTemplateVersion)
	if err != nil || empty != " " {
		t.Fatalf("empty templates = %q, %v", empty, err)
	}
}

func TestCodexVersionSemVerAndEffectiveVersion(t *testing.T) {
	if cmp, ok := CompareSemVer("0.9.0", "0.10.0"); !ok || cmp != -1 {
		t.Fatalf("compare 0.9.0 vs 0.10.0 = %d, %v", cmp, ok)
	}
	if cmp, ok := CompareSemVer("0.180.0", "0.180.0"); !ok || cmp != 0 {
		t.Fatalf("compare equal = %d, %v", cmp, ok)
	}
	for _, invalid := range []string{"", "v0.180.0", "0.180", "00.180.0", "0.180.0-alpha.1"} {
		if IsValidSemVer(invalid) {
			t.Fatalf("invalid semver accepted: %q", invalid)
		}
	}
	if got := EffectiveCodexVersion(CodexVersionState{}); got != CodexTemplateVersion {
		t.Fatalf("empty state effective = %q", got)
	}
	if got := EffectiveCodexVersion(CodexVersionState{AppliedVersion: "0.179.0"}); got != CodexTemplateVersion {
		t.Fatalf("older applied version must not downgrade: %q", got)
	}
	if got := EffectiveCodexVersion(CodexVersionState{AppliedVersion: "0.181.0"}); got != "0.181.0" {
		t.Fatalf("newer applied version = %q", got)
	}
}

func TestCodexVersionStateValidationAndSetting(t *testing.T) {
	valid := CodexVersionState{LatestVersion: "0.181.0", AppliedVersion: "0.180.0", CheckedAt: 123, LastError: ""}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid state rejected: %v", err)
	}
	for _, state := range []CodexVersionState{
		{LatestVersion: "bad"},
		{AppliedVersion: "1.2"},
		{CheckedAt: -1},
	} {
		if err := state.Validate(); err == nil {
			t.Fatalf("invalid state accepted: %+v", state)
		}
	}
	raw, err := json.Marshal(valid)
	if err != nil {
		t.Fatalf("marshal state: %v", err)
	}
	if err := (&Setting{Key: SettingKeyCodexVersionState, Value: string(raw)}).Validate(); err != nil {
		t.Fatalf("setting state rejected: %v", err)
	}
	if err := (&Setting{Key: SettingKeyCodexVersionState, Value: "{"}).Validate(); err == nil {
		t.Fatal("invalid state JSON must fail")
	}
	if err := (&Setting{Key: SettingKeyCodexVersionAutoSync, Value: "maybe"}).Validate(); err == nil {
		t.Fatal("invalid auto sync bool must fail")
	}
}
