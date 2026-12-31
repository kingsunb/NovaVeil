package op

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/kingsunb/NovaVeil/internal/model"
	"github.com/stretchr/testify/require"
)

func preserveMaskSetting(t *testing.T) {
	t.Helper()
	original, err := SettingGetString(model.SettingKeyMaskConfig)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, SettingSetString(model.SettingKeyMaskConfig, original))
	})
}

func TestMaskConfigGetInvalidJSONFailsClosed(t *testing.T) {
	preserveMaskSetting(t)
	for _, tc := range []struct{ name, value string }{
		{"malformed", "{not-json"},
		{"null", "  null  "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setting := model.Setting{Key: model.SettingKeyMaskConfig, Value: tc.value}
			require.Error(t, setting.Validate())
			require.NoError(t, SettingSetString(setting.Key, setting.Value))

			_, err := MaskConfigGet()
			require.ErrorIs(t, err, ErrMaskConfigInvalid)
			snapshot, err := MaskConfigRead(t.Context())
			require.NoError(t, err)
			require.Equal(t, model.DefaultMaskConfig(), snapshot.MaskConfig)
			require.Equal(t, maskRevision(tc.value), snapshot.Revision)

			setting.Value = `{"enabled":false}`
			require.NoError(t, setting.Validate())
			_, err = MaskConfigSet(t.Context(), snapshot)
			require.NoError(t, err)
			cfg, err := MaskConfigGet()
			require.NoError(t, err)
			require.Equal(t, model.DefaultMaskConfig(), cfg)
		})
	}
}

func TestMaskConfigConcurrentSaves(t *testing.T) {
	preserveMaskSetting(t)
	ctx := t.Context()
	require.NoError(t, SettingSetString(model.SettingKeyMaskConfig, `{"enabled":false,"builtin_rule_switch":{},"custom_terms":[]}`))
	start := make(chan struct{})
	done := make(chan error, 2)
	initial, err := MaskConfigRead(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, initial.Revision)
	for _, rule := range []string{"PHONE", "EMAIL"} {
		next := initial
		next.BuiltinRuleSwitch = map[string]bool{rule: true}
		go func() {
			<-start
			_, err := MaskConfigSet(ctx, next)
			done <- err
		}()
	}
	close(start)
	first, second := <-done, <-done
	if errors.Is(first, ErrMaskConfigConflict) {
		first, second = second, first
	}
	require.NoError(t, first)
	require.ErrorIs(t, second, ErrMaskConfigConflict)
	current, err := MaskConfigRead(ctx)
	require.NoError(t, err)
	require.NotEqual(t, initial.Revision, current.Revision)
	require.Len(t, current.BuiltinRuleSwitch, 1)
	cached, err := MaskConfigGet()
	require.NoError(t, err)
	require.Equal(t, current.MaskConfig, cached)
	current.BuiltinRuleSwitch["PHONE"] = true
	current.BuiltinRuleSwitch["EMAIL"] = true
	saved, err := MaskConfigSet(ctx, current)
	require.NoError(t, err)
	raw, err := SettingGetString(model.SettingKeyMaskConfig)
	require.NoError(t, err)
	var stored map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(raw), &stored))
	require.NotContains(t, stored, "revision")
	require.JSONEq(t, `{"PHONE":true,"EMAIL":true}`, string(stored["builtin_rule_switch"]))
	after, err := MaskConfigRead(ctx)
	require.NoError(t, err)
	require.Equal(t, saved, after)
}

func TestMaskConfigImportInvalidatesDraft(t *testing.T) {
	preserveMaskSetting(t)
	ctx := t.Context()
	old, err := MaskConfigRead(ctx)
	require.NoError(t, err)
	imported := model.DefaultMaskConfig()
	imported.Enabled = !old.Enabled
	raw, err := json.Marshal(imported)
	require.NoError(t, err)
	_, err = DBImportIncremental(ctx, &model.DBDump{Settings: []model.Setting{
		{Key: model.SettingKeyMaskConfig, Value: string(raw)},
	}})
	require.NoError(t, err)
	_, err = MaskConfigSet(ctx, old)
	require.ErrorIs(t, err, ErrMaskConfigConflict)
	cached, err := MaskConfigGet()
	require.NoError(t, err)
	require.Equal(t, imported, cached)
}
