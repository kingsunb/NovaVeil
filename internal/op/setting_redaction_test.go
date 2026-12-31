package op

import (
	"testing"

	"github.com/kingsunb/NovaVeil/internal/model"
	"github.com/stretchr/testify/require"
)

func TestRestoreHeaderTemplateRedacted(t *testing.T) {
	existing := `[{"name":"codex","headers":[{"header_key":"x-api-key","header_value":"real-secret"}]}]`
	incoming := `[{"name":"codex","headers":[{"header_key":"x-api-key","header_value":"****"}]}]`
	got, err := restoreHeaderTemplateRedacted(incoming, existing)
	require.NoError(t, err)
	require.Contains(t, got, "real-secret")
	require.NotContains(t, got, model.RedactedSecret)
}

func TestRestoreHeaderTemplateRedactedMissingOriginal(t *testing.T) {
	_, err := restoreHeaderTemplateRedacted(
		`[{"name":"codex","headers":[{"header_key":"x-api-key","header_value":"****"}]}]`, `[]`)
	require.Error(t, err)
}

func TestSettingSetStringPreservesCurrentMaskedHeader(t *testing.T) {
	const key = model.SettingKeyHeaderTemplates
	preserveSettingsForTest(t, key)
	require.NoError(t, SettingSetString(key, `[{"name":"probe","headers":[{"header_key":"X-Token","header_value":"latest-token"}]}]`))
	require.NoError(t, SettingSetString(key, `[{"name":"probe","headers":[{"header_key":"x-token","header_value":"****"},{"header_key":"Accept","header_value":"application/json"}]}]`))

	stored, err := loadSettingFromDB(key)
	require.NoError(t, err)
	require.JSONEq(t, `[{"name":"probe","headers":[{"header_key":"x-token","header_value":"latest-token"},{"header_key":"Accept","header_value":"application/json"}]}]`, stored)
}
