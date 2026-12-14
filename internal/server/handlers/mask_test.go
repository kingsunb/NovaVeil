package handlers

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/kingsunb/NovaVeil/internal/model"
	"github.com/kingsunb/NovaVeil/internal/op"
	"github.com/stretchr/testify/require"
)

func TestMaskConfigRevisionContract(t *testing.T) {
	require.NoError(t, op.InitCache())
	original, err := op.SettingGetString(model.SettingKeyMaskConfig)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, op.SettingSetString(model.SettingKeyMaskConfig, original))
	})
	router := gin.New()
	router.GET("/mask/config", getMaskConfig)
	router.PUT("/mask/config", putMaskConfig)
	router.POST("/setting/set", setSetting)
	call := func(method, path string, body any, want int) op.MaskConfigSnapshot {
		t.Helper()
		payload, err := json.Marshal(body)
		require.NoError(t, err)
		req := httptest.NewRequest(method, path, bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		require.Equal(t, want, rec.Code, rec.Body.String())
		var response struct {
			Data op.MaskConfigSnapshot `json:"data"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
		return response.Data
	}
	const path = "/mask/config"
	old := call(http.MethodGet, path, nil, http.StatusOK)
	require.NotEmpty(t, old.Revision)
	next := old
	next.Enabled = !old.Enabled
	saved := call(http.MethodPut, path, next, http.StatusOK)
	require.NotEmpty(t, saved.Revision)
	require.NotEqual(t, old.Revision, saved.Revision)
	require.Equal(t, next.MaskConfig, saved.MaskConfig)
	call(http.MethodPut, path, old, http.StatusConflict)
	call(http.MethodPut, path, old.MaskConfig, http.StatusBadRequest)
	call(http.MethodPost, "/setting/set", model.Setting{
		Key: model.SettingKeyMaskConfig, Value: original,
	}, http.StatusBadRequest)
	require.Equal(t, saved, call(http.MethodGet, path, nil, http.StatusOK))
}
