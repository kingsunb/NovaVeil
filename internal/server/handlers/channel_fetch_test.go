package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/kingsunb/NovaVeil/internal/model"
	"github.com/kingsunb/NovaVeil/internal/op"
	"github.com/stretchr/testify/require"
)

func TestFetchModelRestoresCredentialsOnlyForStoredTarget(t *testing.T) {
	headers := make(chan http.Header, 16)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers <- r.Header.Clone()
		_, _ = io.WriteString(w, `{"data":[{"id":"probe-model"}]}`)
	}))
	t.Cleanup(upstream.Close)

	stored := model.Channel{
		Name:    "fetch-model-masked-headers",
		Type:    model.ChannelProviderOpenAI,
		BaseURL: upstream.URL,
		Keys:    []model.ChannelKey{{Key: "saved-test-key"}},
		CustomHeader: []model.CustomHeader{
			{HeaderKey: "X-Gateway-Token", HeaderValue: "saved-test-token"},
		},
	}
	require.NoError(t, op.ChannelCreate(&stored, t.Context()))
	t.Cleanup(func() {
		require.NoError(t, op.ChannelDel(stored.ID, context.Background()))
	})

	fetch := func(t *testing.T, draft model.Channel) *httptest.ResponseRecorder {
		t.Helper()
		body, err := json.Marshal(draft)
		require.NoError(t, err)
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/channel/fetch-model", bytes.NewReader(body))
		fetchModel(c)
		return recorder
	}

	t.Run("原目标回填密钥和掩码头", func(t *testing.T) {
		draft := channelAdminSummary(stored)
		emptyProxy := ""
		draft.ChannelProxy = &emptyProxy
		draft.CustomHeader[0].HeaderKey = "x-gateway-token"
		draft.CustomHeader = append(draft.CustomHeader, model.CustomHeader{HeaderKey: "X-Draft", HeaderValue: "new-value"})
		recorder := fetch(t, draft)
		require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
		require.Contains(t, recorder.Body.String(), "probe-model")
		require.NotContains(t, recorder.Body.String(), "saved-test-token")
		require.Len(t, headers, 1)
		sent := <-headers
		require.Equal(t, "Bearer saved-test-key", sent.Get("Authorization"))
		require.Equal(t, "saved-test-token", sent.Get("X-Gateway-Token"))
		require.Equal(t, "new-value", sent.Get("X-Draft"))
	})

	for _, tc := range []struct {
		name string
		edit func(*model.Channel)
	}{
		{"换上游时不能回填掩码头", func(c *model.Channel) {
			c.BaseURL += "/other"
			c.Key = "new-test-key"
		}},
		{"换上游时不能回填旧密钥", func(c *model.Channel) {
			c.BaseURL += "/other"
			c.CustomHeader = nil
		}},
		{"换代理时不能回填凭据", func(c *model.Channel) {
			c.Proxy = true
			c.ChannelProxy = &upstream.URL
		}},
		{"未知掩码头不能用于拉取", func(c *model.Channel) {
			c.CustomHeader[0].HeaderKey = "X-Unknown"
		}},
		{"新渠道不能使用掩码头", func(c *model.Channel) {
			c.ID = 0
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			draft := channelAdminSummary(stored)
			tc.edit(&draft)
			recorder := fetch(t, draft)
			require.Equal(t, http.StatusBadRequest, recorder.Code, recorder.Body.String())
			require.Empty(t, headers)
		})
	}

	t.Run("更换目标后仍可使用明确提供的凭据", func(t *testing.T) {
		draft := channelAdminSummary(stored)
		draft.BaseURL += "/other"
		draft.Key = "new-test-key"
		draft.CustomHeader[0].HeaderValue = "new-test-token"
		recorder := fetch(t, draft)
		require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
		require.Len(t, headers, 1)
		sent := <-headers
		require.Equal(t, "Bearer new-test-key", sent.Get("Authorization"))
		require.Equal(t, "new-test-token", sent.Get("X-Gateway-Token"))
	})
}
