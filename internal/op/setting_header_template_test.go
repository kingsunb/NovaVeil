package op

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/kingsunb/NovaVeil/internal/db"
	"github.com/kingsunb/NovaVeil/internal/model"
	"github.com/kingsunb/NovaVeil/internal/seal"
	"github.com/stretchr/testify/require"
)

func preserveSettingsForTest(t *testing.T, keys ...model.SettingKey) {
	t.Helper()
	originals := make(map[model.SettingKey]string, len(keys))
	for _, key := range keys {
		value, err := SettingGetString(key)
		require.NoError(t, err, "read original setting %s", key)
		originals[key] = value
	}
	t.Cleanup(func() {
		for _, key := range keys {
			settingCache.Set(key, "force-rewrite")
			_ = SettingSetString(key, originals[key])
		}
	})
}

func resetCodexVersionSettingsForTest(t *testing.T) {
	t.Helper()
	preserveSettingsForTest(t,
		model.SettingKeyHeaderTemplates,
		model.SettingKeyCodexVersionAutoSync,
		model.SettingKeyCodexVersionState,
	)
	require.NoError(t, SettingSetString(model.SettingKeyCodexVersionAutoSync, "0"))
	require.NoError(t, SettingSetString(model.SettingKeyCodexVersionState, `{"latest_version":"","applied_version":"","checked_at":0,"last_error":""}`))
	templates, err := json.Marshal(model.DefaultHeaderTemplates())
	require.NoError(t, err)
	require.NoError(t, SettingSetString(model.SettingKeyHeaderTemplates, string(templates)))
}

func TestHeaderTemplatesDynamicVersionReadAndSave(t *testing.T) {
	ctx := context.Background()
	resetCodexVersionSettingsForTest(t)
	legacy := `[{"name":"codex","headers":[{"header_key":"user-agent","header_value":"codex-tui/0.172.0 (Windows 10.0.26200; x86_64) WindowsTerminal (codex-tui; 0.172.0)"}]}]`
	require.NoError(t, SettingSetString(model.SettingKeyHeaderTemplates, legacy))
	cached, ok := settingCache.Get(model.SettingKeyHeaderTemplates)
	require.True(t, ok)
	require.Contains(t, cached, model.CodexVersionPlaceholder)

	rendered, err := SettingGetString(model.SettingKeyHeaderTemplates)
	require.NoError(t, err)
	require.Contains(t, rendered, "codex-tui/"+model.CodexTemplateVersion)
	require.NotContains(t, rendered, "0.172.0")

	settings, err := SettingList(ctx)
	require.NoError(t, err)
	found := false
	for _, setting := range settings {
		if setting.Key == model.SettingKeyHeaderTemplates {
			found = true
			expected, err := maskHeaderTemplateSecrets(rendered)
			require.NoError(t, err)
			require.Equal(t, expected, setting.Value)
		}
	}
	require.True(t, found)
	masked, err := SettingGetStringMasked(model.SettingKeyHeaderTemplates)
	require.NoError(t, err)
	require.Contains(t, masked, model.RedactedSecret)
}

func TestSettingRefreshCacheMigratesLegacyCodexTemplate(t *testing.T) {
	ctx := context.Background()
	resetCodexVersionSettingsForTest(t)
	legacy := `[{"name":"codex","headers":[{"header_key":"user-agent","header_value":"codex-tui/0.172.0 (Windows 10.0.26200; x86_64) WindowsTerminal (codex-tui; 0.172.0)"}]}]`
	sealed, err := sealSettingValue(model.SettingKeyHeaderTemplates, legacy)
	require.NoError(t, err)
	require.NoError(t, db.GetDB().Model(&model.Setting{Key: model.SettingKeyHeaderTemplates}).Update("Value", sealed).Error)

	require.NoError(t, settingRefreshCache(ctx))
	rendered, err := SettingGetString(model.SettingKeyHeaderTemplates)
	require.NoError(t, err)
	require.Contains(t, rendered, "codex-tui/"+model.CodexTemplateVersion)
	require.NotContains(t, rendered, "0.172.0")

	var stored model.Setting
	require.NoError(t, db.GetDB().Where("key = ?", model.SettingKeyHeaderTemplates).First(&stored).Error)
	require.True(t, seal.IsSealed(stored.Value))
	plain, err := openSettingValue(stored.Key, stored.Value)
	require.NoError(t, err)
	require.Contains(t, plain, model.CodexVersionPlaceholder)
	require.NotContains(t, plain, "0.172.0")
}

func TestCodexVersionCheckApplyAndFailure(t *testing.T) {
	resetCodexVersionSettingsForTest(t)
	now := time.UnixMilli(1_800_000_000_000)

	status, err := CodexVersionRecordCheckSuccess("0.181.0", now)
	require.NoError(t, err)
	require.Equal(t, model.CodexTemplateVersion, status.CurrentVersion)
	require.Equal(t, "0.181.0", status.LatestVersion)
	require.True(t, status.UpdateAvailable)
	require.Equal(t, now.UnixMilli(), status.CheckedAt)
	rendered, err := SettingGetString(model.SettingKeyHeaderTemplates)
	require.NoError(t, err)
	require.Contains(t, rendered, "codex-tui/"+model.CodexTemplateVersion)
	require.NotContains(t, rendered, "0.181.0")

	status, err = CodexVersionApplyLatest()
	require.NoError(t, err)
	require.Equal(t, "0.181.0", status.CurrentVersion)
	require.Equal(t, "0.181.0", status.AppliedVersion)
	require.False(t, status.UpdateAvailable)
	rendered, err = SettingGetString(model.SettingKeyHeaderTemplates)
	require.NoError(t, err)
	require.Contains(t, rendered, "codex-tui/0.181.0")

	failedAt := now.Add(time.Hour)
	require.NoError(t, CodexVersionRecordCheckFailure("network down", failedAt))
	status, err = CodexVersionStatusGet()
	require.NoError(t, err)
	require.Equal(t, "0.181.0", status.CurrentVersion)
	require.Equal(t, "0.181.0", status.LatestVersion)
	require.Equal(t, "network down", status.LastError)
	require.Equal(t, failedAt.UnixMilli(), status.CheckedAt)

	status, err = CodexVersionSetAutoSync(true)
	require.NoError(t, err)
	require.True(t, status.AutoSync)
	status, err = CodexVersionRecordCheckSuccess("0.182.0", failedAt.Add(time.Hour))
	require.NoError(t, err)
	require.Equal(t, "0.182.0", status.CurrentVersion)
	require.Equal(t, "0.182.0", status.AppliedVersion)
	require.False(t, status.UpdateAvailable)
	rendered, err = SettingGetString(model.SettingKeyHeaderTemplates)
	require.NoError(t, err)
	require.Contains(t, rendered, "codex-tui/0.182.0")

	status, err = CodexVersionSetAutoSync(false)
	require.NoError(t, err)
	require.False(t, status.AutoSync)
	status, err = CodexVersionRecordCheckSuccess("0.183.0", failedAt.Add(2*time.Hour))
	require.NoError(t, err)
	require.Equal(t, "0.182.0", status.CurrentVersion)
	require.Equal(t, "0.183.0", status.LatestVersion)
	require.True(t, status.UpdateAvailable)
	rendered, err = SettingGetString(model.SettingKeyHeaderTemplates)
	require.NoError(t, err)
	require.Contains(t, rendered, "codex-tui/0.182.0")

	status, err = CodexVersionSetAutoSync(true)
	require.NoError(t, err)
	require.Equal(t, "0.183.0", status.CurrentVersion)
	require.Equal(t, "0.183.0", status.AppliedVersion)
	require.False(t, status.UpdateAvailable)
}

func TestCodexVersionDoesNotApplyOlderThanBuiltin(t *testing.T) {
	resetCodexVersionSettingsForTest(t)
	status, err := CodexVersionSetAutoSync(true)
	require.NoError(t, err)
	require.True(t, status.AutoSync)
	status, err = CodexVersionRecordCheckSuccess("0.179.0", time.UnixMilli(1_800_000_000_000))
	require.NoError(t, err)
	require.Equal(t, model.CodexTemplateVersion, status.CurrentVersion)
	require.Empty(t, status.AppliedVersion)
	require.False(t, status.UpdateAvailable)
}

func TestCodexVersionApplyLatestRequiresDetectedVersion(t *testing.T) {
	resetCodexVersionSettingsForTest(t)
	_, err := CodexVersionApplyLatest()
	require.ErrorIs(t, err, ErrCodexLatestVersionUnavailable)
}

func TestCodexVersionSetAutoSyncRollsBackStateOnWriteFailure(t *testing.T) {
	resetCodexVersionSettingsForTest(t)
	_, err := CodexVersionRecordCheckSuccess("0.181.0", time.UnixMilli(1_800_000_000_000))
	require.NoError(t, err)
	before, err := loadSettingFromDB(model.SettingKeyCodexVersionState)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = db.GetDB().Create(&model.Setting{Key: model.SettingKeyCodexVersionAutoSync, Value: "0"}).Error
	})
	require.NoError(t, db.GetDB().Where("key = ?", model.SettingKeyCodexVersionAutoSync).Delete(&model.Setting{}).Error)

	_, err = CodexVersionSetAutoSync(true)
	require.Error(t, err)
	after, err := loadSettingFromDB(model.SettingKeyCodexVersionState)
	require.NoError(t, err)
	require.Equal(t, before, after)
	status, err := CodexVersionStatusGet()
	require.NoError(t, err)
	require.False(t, status.AutoSync)
	require.Equal(t, model.CodexTemplateVersion, status.CurrentVersion)
	require.Equal(t, "0.181.0", status.LatestVersion)
}

func TestImportNormalizesLegacyCodexTemplate(t *testing.T) {
	ctx := context.Background()
	preserveSettingsForTest(t, model.SettingKeyHeaderTemplates)
	legacy := `[{"name":"codex","headers":[{"header_key":"user-agent","header_value":"codex-tui/0.172.0 (Windows 10.0.26200; x86_64) WindowsTerminal (codex-tui; 0.172.0)"}]}]`
	dump := &model.DBDump{
		Version: dbDumpVersion,
		Settings: []model.Setting{
			{Key: model.SettingKeyHeaderTemplates, Value: legacy},
		},
	}
	result, err := DBImportIncremental(ctx, dump)
	require.NoError(t, err)
	require.Equal(t, int64(1), result.RowsAffected["settings"])

	stored, err := loadSettingFromDB(model.SettingKeyHeaderTemplates)
	require.NoError(t, err)
	require.Contains(t, stored, model.CodexVersionPlaceholder)
	require.NotContains(t, stored, "0.172.0")
	rendered, err := SettingGetString(model.SettingKeyHeaderTemplates)
	require.NoError(t, err)
	require.True(t, strings.Contains(rendered, "codex-tui/"+model.CodexTemplateVersion))
}
