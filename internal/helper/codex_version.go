package helper

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/kingsunb/NovaVeil/internal/client"
	"github.com/kingsunb/NovaVeil/internal/model"
	"github.com/kingsunb/NovaVeil/internal/op"
)

const (
	codexVersionNpmURL        = "https://registry.npmjs.org/@openai%2Fcodex/latest"
	codexVersionGitHubURL     = "https://api.github.com/repos/openai/codex/releases/latest"
	codexVersionCheckInterval = 24 * time.Hour
	codexVersionFetchTimeout  = 20 * time.Second
	codexVersionMaxBodyBytes  = 4 << 20
)

// CodexVersionPollInterval 是检测到期轮询周期。
const CodexVersionPollInterval = time.Hour

// CodexVersionCheckTimeout 是一次检测的总超时。
const CodexVersionCheckTimeout = 2*codexVersionFetchTimeout + 5*time.Second

var (
	codexVersionNpmEndpoint    = codexVersionNpmURL
	codexVersionGitHubEndpoint = codexVersionGitHubURL
	codexVersionCheckMu        sync.Mutex
)

func codexVersionHTTPClient() (*http.Client, error) {
	proxyURL, err := op.SettingGetString(model.SettingKeyProxyURL)
	if err != nil {
		return nil, fmt.Errorf("读取全局代理失败: %w", err)
	}
	if strings.TrimSpace(proxyURL) != "" {
		httpClient, err := client.GetHTTPClientSystemProxy(true)
		if err != nil {
			return nil, fmt.Errorf("创建代理客户端失败: %w", err)
		}
		return httpClient, nil
	}
	httpClient, err := client.GetHTTPClientSystemProxy(false)
	if err != nil {
		return nil, fmt.Errorf("创建直连客户端失败: %w", err)
	}
	return httpClient, nil
}

func getCodexVersionJSON(ctx context.Context, httpClient *http.Client, endpoint string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return fmt.Errorf("创建版本检测请求失败: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "NovaVeil")
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("上游返回 HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, codexVersionMaxBodyBytes+1))
	if err != nil {
		return fmt.Errorf("读取版本检测响应失败: %w", err)
	}
	if len(body) > codexVersionMaxBodyBytes {
		return fmt.Errorf("版本检测响应超过 %d 字节", codexVersionMaxBodyBytes)
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("解析版本检测响应失败: %w", err)
	}
	return nil
}

func fetchCodexVersionFromNpm(ctx context.Context, httpClient *http.Client, endpoint string) (string, error) {
	var payload struct {
		Version string `json:"version"`
	}
	if err := getCodexVersionJSON(ctx, httpClient, endpoint, &payload); err != nil {
		return "", err
	}
	version := strings.TrimSpace(payload.Version)
	if !model.IsValidSemVer(version) {
		return "", fmt.Errorf("npm 返回的 Codex 版本格式无效: %q", payload.Version)
	}
	return version, nil
}

func fetchCodexVersionFromGitHub(ctx context.Context, httpClient *http.Client, endpoint string) (string, error) {
	var payload struct {
		TagName string `json:"tag_name"`
	}
	if err := getCodexVersionJSON(ctx, httpClient, endpoint, &payload); err != nil {
		return "", err
	}
	version := strings.TrimSpace(payload.TagName)
	version = strings.TrimPrefix(version, "rust-v")
	version = strings.TrimPrefix(version, "v")
	if !model.IsValidSemVer(version) {
		return "", fmt.Errorf("GitHub Release 返回的 Codex 版本格式无效: %q", payload.TagName)
	}
	return version, nil
}

func fetchLatestCodexVersionWithClient(ctx context.Context, httpClient *http.Client, npmEndpoint, githubEndpoint string) (string, error) {
	return fetchLatestCodexVersionWithTimeout(ctx, httpClient, npmEndpoint, githubEndpoint, codexVersionFetchTimeout)
}

func fetchLatestCodexVersionWithTimeout(ctx context.Context, httpClient *http.Client, npmEndpoint, githubEndpoint string, timeout time.Duration) (string, error) {
	npmCtx, cancelNpm := context.WithTimeout(ctx, timeout)
	npmVersion, npmErr := fetchCodexVersionFromNpm(npmCtx, httpClient, npmEndpoint)
	cancelNpm()
	if npmErr == nil {
		return npmVersion, nil
	}
	if ctx.Err() != nil {
		return "", fmt.Errorf("检测上游 Codex 版本失败: %w", ctx.Err())
	}
	githubCtx, cancelGitHub := context.WithTimeout(ctx, timeout)
	githubVersion, githubErr := fetchCodexVersionFromGitHub(githubCtx, httpClient, githubEndpoint)
	cancelGitHub()
	if githubErr == nil {
		return githubVersion, nil
	}
	if ctx.Err() != nil {
		return "", fmt.Errorf("检测上游 Codex 版本失败: %w", ctx.Err())
	}
	return "", fmt.Errorf("检测上游 Codex 版本失败: npm(%v); GitHub(%v)", npmErr, githubErr)
}

func fetchLatestCodexVersion(ctx context.Context) (string, error) {
	httpClient, err := codexVersionHTTPClient()
	if err != nil {
		return "", err
	}
	return fetchLatestCodexVersionWithClient(ctx, httpClient, codexVersionNpmEndpoint, codexVersionGitHubEndpoint)
}

func codexVersionCheckDue(lastCheckedAt int64, now time.Time) bool {
	if lastCheckedAt <= 0 {
		return true
	}
	return now.Sub(time.UnixMilli(lastCheckedAt)) >= codexVersionCheckInterval
}

// CheckCodexVersion 立即检测官方最新版本并记录状态；失败保留旧版本。
func CheckCodexVersion(ctx context.Context) (op.CodexVersionStatus, error) {
	codexVersionCheckMu.Lock()
	defer codexVersionCheckMu.Unlock()
	return checkCodexVersionLocked(ctx)
}

func checkCodexVersionLocked(ctx context.Context) (op.CodexVersionStatus, error) {
	fetchCtx, cancel := context.WithTimeout(ctx, CodexVersionCheckTimeout)
	defer cancel()
	latest, err := fetchLatestCodexVersion(fetchCtx)
	now := time.Now()
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return op.CodexVersionStatus{}, err
		}
		if recordErr := op.CodexVersionRecordCheckFailure(err.Error(), now); recordErr != nil {
			return op.CodexVersionStatus{}, fmt.Errorf("%v; 记录检测失败状态出错: %w", err, recordErr)
		}
		return op.CodexVersionStatus{}, err
	}
	return op.CodexVersionRecordCheckSuccess(latest, now)
}

// AutoCheckCodexVersion 最多每 24 小时自动检测一次最新版本。
func AutoCheckCodexVersion(ctx context.Context) error {
	codexVersionCheckMu.Lock()
	defer codexVersionCheckMu.Unlock()
	status, err := op.CodexVersionStatusGet()
	if err != nil {
		return err
	}
	if !codexVersionCheckDue(status.CheckedAt, time.Now()) {
		return nil
	}
	_, err = checkCodexVersionLocked(ctx)
	return err
}
