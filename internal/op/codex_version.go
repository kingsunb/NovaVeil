package op

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/kingsunb/NovaVeil/internal/model"
)

// ErrCodexLatestVersionUnavailable 表示尚未检测到可用的 Codex 最新版本。
var ErrCodexLatestVersionUnavailable = errors.New("尚未检测到可用的 Codex 最新版本")

var codexVersionStateMu sync.Mutex

// CodexVersionStatus 是设置页展示的 Codex 版本状态。
type CodexVersionStatus struct {
	CurrentVersion  string `json:"current_version"`
	BuiltinVersion  string `json:"builtin_version"`
	LatestVersion   string `json:"latest_version"`
	AppliedVersion  string `json:"applied_version"`
	CheckedAt       int64  `json:"checked_at"`
	LastError       string `json:"last_error"`
	AutoSync        bool   `json:"auto_sync"`
	UpdateAvailable bool   `json:"update_available"`
}

func codexVersionState() (model.CodexVersionState, error) {
	raw, err := settingGetInternal(model.SettingKeyCodexVersionState)
	if errors.Is(err, errSettingNotFound) {
		return model.CodexVersionState{}, nil
	}
	if err != nil {
		return model.CodexVersionState{}, fmt.Errorf("读取 Codex 版本状态失败: %w", err)
	}
	var state model.CodexVersionState
	if strings.TrimSpace(raw) == "" {
		return state, nil
	}
	if err := json.Unmarshal([]byte(raw), &state); err != nil {
		return model.CodexVersionState{}, fmt.Errorf("解析 Codex 版本状态失败: %w", err)
	}
	if err := state.Validate(); err != nil {
		return model.CodexVersionState{}, fmt.Errorf("校验 Codex 版本状态失败: %w", err)
	}
	return state, nil
}

func codexVersionAutoSyncEnabled() (bool, error) {
	enabled, err := SettingGetBool(model.SettingKeyCodexVersionAutoSync)
	if errors.Is(err, errSettingNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("读取 Codex 自动同步开关失败: %w", err)
	}
	return enabled, nil
}

func saveCodexVersionState(state model.CodexVersionState) error {
	if err := state.Validate(); err != nil {
		return fmt.Errorf("校验 Codex 版本状态失败: %w", err)
	}
	value, err := json.Marshal(state)
	if err != nil {
		return fmt.Errorf("序列化 Codex 版本状态失败: %w", err)
	}
	if err := SettingSetString(model.SettingKeyCodexVersionState, string(value)); err != nil {
		return fmt.Errorf("保存 Codex 版本状态失败: %w", err)
	}
	return nil
}

func truncateCodexVersionError(message string) string {
	message = strings.TrimSpace(message)
	const limit = 300
	runes := []rune(message)
	if len(runes) <= limit {
		return message
	}
	return string(runes[:limit]) + "..."
}

func effectiveCodexVersion() (string, error) {
	state, err := codexVersionState()
	if err != nil {
		return "", err
	}
	return model.EffectiveCodexVersion(state), nil
}

func renderHeaderTemplatesForRead(raw string) (string, error) {
	version, err := effectiveCodexVersion()
	if err != nil {
		return "", err
	}
	return model.RenderHeaderTemplates(raw, version)
}

func settingReadValue(key model.SettingKey, value string) (string, error) {
	if key != model.SettingKeyHeaderTemplates {
		return value, nil
	}
	return renderHeaderTemplatesForRead(value)
}

// CodexVersionStatusGet 返回当前生效版本、最近检测结果与自动同步开关。
func CodexVersionStatusGet() (CodexVersionStatus, error) {
	codexVersionStateMu.Lock()
	defer codexVersionStateMu.Unlock()
	return codexVersionStatusGetLocked()
}

func codexVersionStatusGetLocked() (CodexVersionStatus, error) {
	state, err := codexVersionState()
	if err != nil {
		return CodexVersionStatus{}, err
	}
	autoSync, err := codexVersionAutoSyncEnabled()
	if err != nil {
		return CodexVersionStatus{}, err
	}
	current := model.EffectiveCodexVersion(state)
	updateAvailable := false
	if state.LatestVersion != "" {
		if cmp, ok := model.CompareSemVer(state.LatestVersion, current); ok && cmp > 0 {
			updateAvailable = true
		}
	}
	return CodexVersionStatus{
		CurrentVersion:  current,
		BuiltinVersion:  model.CodexTemplateVersion,
		LatestVersion:   state.LatestVersion,
		AppliedVersion:  state.AppliedVersion,
		CheckedAt:       state.CheckedAt,
		LastError:       state.LastError,
		AutoSync:        autoSync,
		UpdateAvailable: updateAvailable,
	}, nil
}

// CodexVersionRecordCheckSuccess 记录检测成功，并在开启自动同步时应用更高版本。
func CodexVersionRecordCheckSuccess(latest string, checkedAt time.Time) (CodexVersionStatus, error) {
	if !model.IsValidSemVer(latest) {
		return CodexVersionStatus{}, fmt.Errorf("Codex 版本号格式无效: %q", latest)
	}
	codexVersionStateMu.Lock()
	defer codexVersionStateMu.Unlock()
	state, err := codexVersionState()
	if err != nil {
		return CodexVersionStatus{}, err
	}
	autoSync, err := codexVersionAutoSyncEnabled()
	if err != nil {
		return CodexVersionStatus{}, err
	}
	state.LatestVersion = latest
	state.CheckedAt = checkedAt.UnixMilli()
	state.LastError = ""
	if autoSync {
		if cmp, ok := model.CompareSemVer(latest, model.EffectiveCodexVersion(state)); ok && cmp > 0 {
			state.AppliedVersion = latest
		}
	}
	if err := saveCodexVersionState(state); err != nil {
		return CodexVersionStatus{}, err
	}
	return codexVersionStatusGetLocked()
}

// CodexVersionRecordCheckFailure 记录检测失败并保留上次成功结果。
func CodexVersionRecordCheckFailure(message string, checkedAt time.Time) error {
	codexVersionStateMu.Lock()
	defer codexVersionStateMu.Unlock()
	state, err := codexVersionState()
	if err != nil {
		return err
	}
	state.CheckedAt = checkedAt.UnixMilli()
	state.LastError = truncateCodexVersionError(message)
	return saveCodexVersionState(state)
}

// CodexVersionApplyLatest 把最近检测到的更高版本应用到 Codex 模板渲染。
func CodexVersionApplyLatest() (CodexVersionStatus, error) {
	codexVersionStateMu.Lock()
	defer codexVersionStateMu.Unlock()
	return codexVersionApplyLatestLocked()
}

func codexVersionApplyLatestLocked() (CodexVersionStatus, error) {
	state, err := codexVersionState()
	if err != nil {
		return CodexVersionStatus{}, err
	}
	if state.LatestVersion == "" {
		return CodexVersionStatus{}, ErrCodexLatestVersionUnavailable
	}
	if cmp, ok := model.CompareSemVer(state.LatestVersion, model.EffectiveCodexVersion(state)); ok && cmp > 0 {
		state.AppliedVersion = state.LatestVersion
		if err := saveCodexVersionState(state); err != nil {
			return CodexVersionStatus{}, err
		}
	}
	return codexVersionStatusGetLocked()
}

// CodexVersionSetAutoSync 保存自动同步开关，开启时立即应用已检测到的更高版本。
func CodexVersionSetAutoSync(enabled bool) (CodexVersionStatus, error) {
	codexVersionStateMu.Lock()
	defer codexVersionStateMu.Unlock()
	value := "0"
	if enabled {
		value = "1"
	}
	updates := make([]model.Setting, 0, 2)
	if enabled {
		state, err := codexVersionState()
		if err != nil {
			return CodexVersionStatus{}, err
		}
		if state.LatestVersion != "" {
			if cmp, ok := model.CompareSemVer(state.LatestVersion, model.EffectiveCodexVersion(state)); ok && cmp > 0 {
				state.AppliedVersion = state.LatestVersion
				if err := state.Validate(); err != nil {
					return CodexVersionStatus{}, fmt.Errorf("校验 Codex 版本状态失败: %w", err)
				}
				raw, err := json.Marshal(state)
				if err != nil {
					return CodexVersionStatus{}, fmt.Errorf("序列化 Codex 版本状态失败: %w", err)
				}
				updates = append(updates, model.Setting{Key: model.SettingKeyCodexVersionState, Value: string(raw)})
			}
		}
	}
	updates = append(updates, model.Setting{Key: model.SettingKeyCodexVersionAutoSync, Value: value})
	if err := settingSetMany(updates...); err != nil {
		return CodexVersionStatus{}, fmt.Errorf("保存 Codex 自动同步设置失败: %w", err)
	}
	return codexVersionStatusGetLocked()
}
