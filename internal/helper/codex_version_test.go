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

func TestFetchCodexVersionFromGitHubAcceptsLargeReleasePayload(t *testing.T) {
	body := `{"tag_name":"rust-v0.181.0","body":"` + strings.Repeat("x", 128<<10) + `"}`
	server := codexVersionTestServer(t, http.StatusOK, body)
	version, err := fetchCodexVersionFromGitHub(context.Background(), server.Client(), server.URL)
	if err != nil || version != "0.181.0" {
		t.Fatalf("large github release version = %q, %v", version, err)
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

func TestFetchLatestCodexVersionFallsBackAfterNpmTimeout(t *testing.T) {
	npmServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	t.Cleanup(npmServer.Close)
	githubServer := codexVersionTestServer(t, http.StatusOK, `{"tag_name":"rust-v0.181.0"}`)
	version, err := fetchLatestCodexVersionWithTimeout(
		context.Background(),
		npmServer.Client(),
		npmServer.URL,
		githubServer.URL,
		30*time.Millisecond,
	)
	if err != nil || version != "0.181.0" {
		t.Fatalf("timeout fallback version = %q, %v", version, err)
	}
}

func TestFetchLatestCodexVersionStopsOnParentCancellation(t *testing.T) {
	githubHits := 0
	githubServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		githubHits++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"tag_name":"rust-v0.181.0"}`))
	}))
	t.Cleanup(githubServer.Close)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := fetchLatestCodexVersionWithTimeout(
		ctx,
		githubServer.Client(),
		githubServer.URL,
		githubServer.URL,
		30*time.Millisecond,
	); err == nil {
		t.Fatal("canceled parent context must fail")
	}
	if githubHits != 0 {
		t.Fatalf("canceled parent context must not call fallback, hits = %d", githubHits)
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

func TestCodexVersionPollingAndBudgets(t *testing.T) {
	if CodexVersionPollInterval >= codexVersionCheckInterval {
		t.Fatalf("poll interval %v must be shorter than check interval %v", CodexVersionPollInterval, codexVersionCheckInterval)
	}
	if CodexVersionCheckTimeout <= 2*codexVersionFetchTimeout {
		t.Fatalf("check timeout %v must cover two source budgets", CodexVersionCheckTimeout)
	}
	completedAt := time.UnixMilli(1_800_000_000_000)
	checkStartedAt := completedAt.Add(-40 * time.Second)
	dueAt := completedAt.Add(codexVersionCheckInterval)
	for i := 1; i <= 48; i++ {
		tick := checkStartedAt.Add(time.Duration(i) * CodexVersionPollInterval)
		if !codexVersionCheckDue(completedAt.UnixMilli(), tick) {
			continue
		}
		if tick.Before(dueAt) || tick.Sub(dueAt) > CodexVersionPollInterval {
			t.Fatalf("first due tick %v is not within one poll interval after %v", tick, dueAt)
		}
		return
	}
	t.Fatal("no polling tick became due")
}
