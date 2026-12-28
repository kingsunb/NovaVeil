package handlers

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/kingsunb/NovaVeil/internal/model"
	"github.com/kingsunb/NovaVeil/internal/op"
	"github.com/stretchr/testify/require"
)

func TestImportDBDryRunValidation(t *testing.T) {
	require.NoError(t, op.InitCache())
	key := model.SettingKeyModelFilter
	original, err := op.SettingGetString(key)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, op.SettingSetString(key, original)) })
	for _, tc := range []struct {
		query  string
		status int
		writes bool
	}{
		{"?dry_run=", http.StatusBadRequest, false},
		{"?dry_run=treu", http.StatusBadRequest, false},
		{"?dry_run=false&dry_run=true", http.StatusBadRequest, false},
		{"?dry_run=%zz", http.StatusBadRequest, false},
		{"?dry_run=true", http.StatusOK, false},
		{"?dry_run=false", http.StatusOK, true},
		{"", http.StatusOK, true},
	} {
		t.Run(tc.query, func(t *testing.T) {
			require.NoError(t, op.SettingSetString(key, "original"))
			body := `{"version":4,"settings":[{"key":"model_filter","value":"imported"}]}`
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/import"+tc.query, strings.NewReader(body))
			importDB(c)
			require.Equal(t, tc.status, w.Code, w.Body.String())
			value, err := op.SettingGetString(key)
			require.NoError(t, err)
			if tc.writes {
				require.Equal(t, "imported", value)
			} else {
				require.Equal(t, "original", value)
			}
		})
	}
}

func TestDecodeDBDumpRecognizesLegacyTables(t *testing.T) {
	for _, body := range []string{`null`, `{}`, `{"unknown":[]}`, `{"data":null}`, `{"data":{}}`, `{"groups":[],"data":{"version":4}}`} {
		require.Error(t, decodeDBDump([]byte(body), &model.DBDump{}), body)
	}
	for _, body := range []string{`{"version":4}`, `{"channels":[]}`, `{"client_stats":[]}`, `{"usage_buckets":[]}`} {
		require.NoError(t, decodeDBDump([]byte(body), &model.DBDump{}), body)
	}
	var dump model.DBDump
	require.NoError(t, decodeDBDump([]byte(`{"code":200,"data":{"groups":[{"name":"old"}]}}`), &dump))
	require.Len(t, dump.Groups, 1)
	require.Equal(t, "old", dump.Groups[0].Name)
}

func TestExportRejectsUnrestorableConfiguration(t *testing.T) {
	dump := model.DBDump{
		Version:    4,
		Groups:     []model.Group{{ID: 1, Name: "parent"}},
		GroupItems: []model.GroupItem{{GroupID: 1, RefGroupName: "missing"}},
	}
	body, err := encodeDBDump(&dump)
	require.ErrorContains(t, err, "无法在空库恢复")
	require.Nil(t, body)
}

func TestDBDumpHistoryHasSeparateLimit(t *testing.T) {
	const bucketsPerYear = 12 * 24 * 365
	dump := model.DBDump{Version: 4, UsageBuckets: make([]model.UsageBucket, bucketsPerYear)}
	start := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := range dump.UsageBuckets {
		dump.UsageBuckets[i] = model.UsageBucket{
			ID:        int64(i + 1),
			BucketAt:  start.Add(time.Duration(i/12) * time.Hour),
			ModelName: string(rune('a' + i%12)),
		}
	}
	body, err := encodeDBDump(&dump)
	require.NoError(t, err)
	require.LessOrEqual(t, len(body), maxDBImportBodyBytes)
	var decoded model.DBDump
	require.NoError(t, decodeDBDump(body, &decoded))
	require.NoError(t, validateDBDumpLimits(&decoded))
	require.Len(t, decoded.UsageBuckets, bucketsPerYear)

	dump.Settings = make([]model.Setting, maxDBImportConfigObjects+1)
	body, err = encodeDBDump(&dump)
	require.ErrorIs(t, err, errDBImportTooLarge)
	require.Nil(t, body)
	require.ErrorIs(t, validateDBDumpLimits(&dump), errDBImportTooLarge)
}

func TestSetSettingRejectsCodexVersionManagedKeys(t *testing.T) {
	require.NoError(t, op.InitCache())
	for _, tc := range []struct {
		key     model.SettingKey
		value   string
		message string
	}{
		{
			key:     model.SettingKeyCodexVersionState,
			value:   `{"latest_version":"0.181.0","applied_version":"0.181.0","checked_at":1,"last_error":""}`,
			message: "codex-version",
		},
		{
			key:     model.SettingKeyCodexVersionAutoSync,
			value:   "1",
			message: "codex-version/auto-sync",
		},
	} {
		before, err := op.SettingGetString(tc.key)
		require.NoError(t, err)
		payload, err := json.Marshal(model.Setting{Key: tc.key, Value: tc.value})
		require.NoError(t, err)
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/setting/set", bytes.NewReader(payload))
		c.Request.Header.Set("Content-Type", "application/json")
		setSetting(c)
		require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
		require.Contains(t, w.Body.String(), tc.message)
		after, err := op.SettingGetString(tc.key)
		require.NoError(t, err)
		require.Equal(t, before, after)
	}
}
