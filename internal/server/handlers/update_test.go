package handlers

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/kingsunb/NovaVeil/internal/db"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestDashboardPartialStatsFailure(t *testing.T) {
	available := func(t *testing.T) bool {
		t.Helper()
		w := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(w)
		ctx.Request = httptest.NewRequest(http.MethodGet, "/?range=24h", nil)
		getNowVersion(ctx)
		require.Equal(t, http.StatusOK, w.Code)
		var result struct {
			Data struct {
				Available *bool `json:"stats_available"`
			} `json:"data"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
		require.NotNil(t, result.Data.Available)
		return *result.Data.Available
	}

	require.True(t, available(t))
	t.Run("client IP count", func(t *testing.T) {
		queries := db.GetDB().Callback().Query()
		const name = "test:client_stat_count_error"
		require.NoError(t, queries.Before("gorm:query").Register(name, func(tx *gorm.DB) {
			if tx.Statement.Table == "client_stats" {
				tx.AddError(errors.New("client stats unavailable"))
			}
		}))
		t.Cleanup(func() { require.NoError(t, queries.Remove(name)) })
		require.False(t, available(t))
	})
	t.Run("error count", func(t *testing.T) {
		rows := db.GetDB().Callback().Row()
		const name = "test:usage_error_count_error"
		require.NoError(t, rows.Before("gorm:row").Register(name, func(tx *gorm.DB) {
			if strings.Contains(tx.Statement.SQL.String(), "SUM(error_count)") {
				tx.AddError(errors.New("error count unavailable"))
			}
		}))
		t.Cleanup(func() { require.NoError(t, rows.Remove(name)) })
		require.False(t, available(t))
	})
	require.True(t, available(t))
}
