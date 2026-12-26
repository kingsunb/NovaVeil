package helper

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func codexVersionTestServer(t *testing.T, status int, body string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return server
}

func TestFetchCodexVersionFromNpm(t *testing.T) {
	server := codexVersionTestServer(t, http.StatusOK, `{"version":"0.180.0"}`)
	version, err := fetchCodexVersionFromNpm(context.Background(), server.Client(), server.URL)
	if err != nil || version != "0.180.0" {
		t.Fatalf("npm version = %q, %v", version, err)
	}
	for _, body := range []string{`{"version":"v0.180.0"}`, `{"version":"0.180"}`, `{"version":""}`} {
		bad := codexVersionTestServer(t, http.StatusOK, body)
		if _, err := fetchCodexVersionFromNpm(context.Background(), bad.Client(), bad.URL); err == nil {
			t.Fatalf("invalid npm body accepted: %s", body)
		}
	}
	failed := codexVersionTestServer(t, http.StatusInternalServerError, `{}`)
	if _, err := fetchCodexVersionFromNpm(context.Background(), failed.Client(), failed.URL); err == nil {
		t.Fatal("non-200 npm response must fail")
	}
}

func TestFetchCodexVersionFromGitHub(t *testing.T) {
	server := codexVersionTestServer(t, http.StatusOK, `{"tag_name":"rust-v0.180.0"}`)
	version, err := fetchCodexVersionFromGitHub(context.Background(), server.Client(), server.URL)
	if err != nil || version != "0.180.0" {
		t.Fatalf("github version = %q, %v", version, err)
	}
	bad := codexVersionTestServer(t, http.StatusOK, `{"tag_name":"nightly"}`)
	if _, err := fetchCodexVersionFromGitHub(context.Background(), bad.Client(), bad.URL); err == nil {
		t.Fatal("invalid tag must fail")
	}
}

func TestFetchLatestCodexVersionFallsBackToGitHub(t *testing.T) {
	npmServer := codexVersionTestServer(t, http.StatusInternalServerError, `{}`)
	githubServer := codexVersionTestServer(t, http.StatusOK, `{"tag_name":"rust-v0.181.0"}`)
	version, err := fetchLatestCodexVersionWithClient(context.Background(), npmServer.Client(), npmServer.URL, githubServer.URL)
	if err != nil || version != "0.181.0" {
		t.Fatalf("fallback version = %q, %v", version, err)
	}
	failedGitHub := codexVersionTestServer(t, http.StatusBadGateway, `{}`)
	if _, err := fetchLatestCodexVersionWithClient(context.Background(), npmServer.Client(), npmServer.URL, failedGitHub.URL); err == nil || !strings.Contains(err.Error(), "npm") || !strings.Contains(err.Error(), "GitHub") {
		t.Fatalf("both sources failed error = %v", err)
	}
}

func TestCodexVersionCheckDue(t *testing.T) {
	now := time.UnixMilli(1_800_000_000_000)
	if !codexVersionCheckDue(0, now) {
		t.Fatal("never checked should be due")
	}
	if codexVersionCheckDue(now.Add(-23*time.Hour).UnixMilli(), now) {
		t.Fatal("checked within 24h must not be due")
	}
	if !codexVersionCheckDue(now.Add(-24*time.Hour).UnixMilli(), now) {
		t.Fatal("checked 24h ago must be due")
	}
}
