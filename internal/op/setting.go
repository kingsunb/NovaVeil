package op

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"github.com/kingsunb/NovaVeil/internal/db"
	"github.com/kingsunb/NovaVeil/internal/model"
	"github.com/kingsunb/NovaVeil/internal/seal"
	"github.com/kingsunb/NovaVeil/internal/utils/cache"
	"gorm.io/gorm"
)

// errSettingNotFound 表示设置项确实不存在，区别于数据库读取失败。
var errSettingNotFound = errors.New("setting not found")

// settingAtRest 报告该设置项的值是否以 nv1: 密文落库。
// 缓存与对外读取仍是明文; 无前缀的存量行按明文兼容读取。
func settingAtRest(key model.SettingKey) bool {
	switch key {
	case model.SettingKeyAuthJWTSecret, model.SettingKeyHeaderTemplates, model.SettingKeyProxyURL, model.SettingKeyProxyPool:
		return true
	default:
		return false
	}
}

// sealSettingValue 在写入前加密敏感设置。空串保持空串, 非敏感项原样返回。
func sealSettingValue(key model.SettingKey, plain string) (string, error) {
	if !settingAtRest(key) || plain == "" {
		return plain, nil
	}
	sealed, err := seal.Seal(plain)
	if err != nil {
		return "", fmt.Errorf("加密设置 %s 失败: %w", key, err)
	}
	return sealed, nil
}

// openSettingValue 在进入缓存前解密敏感设置。无 nv1: 前缀时按存量明文返回。
func openSettingValue(key model.SettingKey, stored string) (string, error) {
	if !settingAtRest(key) || stored == "" {
		return stored, nil
	}
	plain, err := seal.Open(stored)
	if err != nil {
		return "", fmt.Errorf("解密设置 %s 失败: %w", key, err)
	}
	return plain, nil
}

var settingCache = cache.New[model.SettingKey, string](16)
var settingWriteMu sync.Mutex

func SettingList(ctx context.Context) ([]model.Setting, error) {
	version, err := effectiveCodexVersion()
	if err != nil {
		return nil, err
	}
	settings := make([]model.Setting, 0, settingCache.Len())
	for key, value := range settingCache.GetAll() {
		// JWT 密钥仅内部使用, 不对外暴露
		if key == model.SettingKeyAuthJWTSecret {
			continue
		}
		if key == model.SettingKeyHeaderTemplates {
			rendered, renderErr := model.RenderHeaderTemplates(value, version)
			if renderErr != nil {
				return nil, renderErr
			}
			masked, maskErr := maskHeaderTemplateSecrets(rendered)
			if maskErr != nil {
				return nil, maskErr
			}
			value = masked
		}
		settings = append(settings, model.Setting{
			Key:   key,
			Value: value,
		})
	}
	return settings, nil
}

func SettingGetString(key model.SettingKey) (string, error) {
	if key == model.SettingKeyAuthJWTSecret {
		return "", fmt.Errorf("setting is managed internally and cannot be read")
	}
	if value, ok := settingCache.Get(key); ok {
		return settingReadValue(key, value)
	}
	settingWriteMu.Lock()
	defer settingWriteMu.Unlock()
	if value, ok := settingCache.Get(key); ok {
		return settingReadValue(key, value)
	}
	// cache miss: 兜底查 DB 并回填 cache, 避免运维手工新增 key 但 cache 未
	// 重建时 (例如没重启) 误返「setting not found」, 导致 RetentionField 等
	// 走 fallback, 而 DB 里实际是有值的。
	if value, err := loadSettingFromDB(key); err != nil {
		return "", err
	} else if value != "" {
		settingCache.Set(key, value)
		return settingReadValue(key, value)
	}
	return "", errSettingNotFound
}

// 管理端展示值；头模板打码。
func SettingGetStringMasked(key model.SettingKey) (string, error) {
	value, err := SettingGetString(key)
	if err != nil {
		return "", err
	}
	if key != model.SettingKeyHeaderTemplates {
		return value, nil
	}
	return maskHeaderTemplateSecrets(value)
}

// settingGetInternal 提供给进程内部使用 (例如 JWT 签名密钥读取), 不走
// 对外读取守卫: 这些 key 仍受进程边界保护, 仅信任代码可访问。
func settingGetInternal(key model.SettingKey) (string, error) {
	if value, ok := settingCache.Get(key); ok {
		return value, nil
	}
	if value, err := loadSettingFromDB(key); err != nil {
		return "", err
	} else if value != "" {
		settingCache.Set(key, value)
		return value, nil
	}
	return "", errSettingNotFound
}

// loadSettingFromDB 走一次裸 SELECT, 命中返回 value; cache miss 兜底路径专用,
// 不走 model.Setting 的自动迁移, 避免在 SettingGetString 内触发不必要的 schema 同步。
func loadSettingFromDB(key model.SettingKey) (string, error) {
	row := model.Setting{}
	database := db.GetDB()
	if database == nil {
		return "", errSettingNotFound
	}
	if err := database.Where(map[string]any{"key": key}).First(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return "", errSettingNotFound
		}
		return "", fmt.Errorf("failed to read setting %q: %w", key, err)
	}
	plain, err := openSettingValue(key, row.Value)
	if err != nil {
		return "", err
	}
	return plain, nil
}

func SettingSetString(key model.SettingKey, value string) error {
	if key == model.SettingKeyHeaderTemplates {
		normalized, err := model.NormalizeHeaderTemplates(value)
		if err != nil {
			return fmt.Errorf("规范化请求头模板失败: %w", err)
		}
		value = normalized
	}
	settingWriteMu.Lock()
	defer settingWriteMu.Unlock()
	valueCache, ok := settingCache.Get(key)
	if !ok {
		return fmt.Errorf("设置项不存在")
	}
	if key == model.SettingKeyHeaderTemplates {
		merged, err := restoreHeaderTemplateRedacted(value, valueCache)
		if err != nil {
			return err
		}
		value = merged
	}
	if valueCache == value {
		return nil
	}
	stored, err := sealSettingValue(key, value)
	if err != nil {
		return err
	}
	result := db.GetDB().Model(&model.Setting{Key: key}).Update("Value", stored)
	if result.Error != nil {
		return fmt.Errorf("保存设置失败: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return fmt.Errorf("保存设置失败: 设置项不存在")
	}
	publishSetting(key, value)
	return nil
}

func settingSetMany(updates ...model.Setting) error {
	if len(updates) == 0 {
		return nil
	}
	settingWriteMu.Lock()
	defer settingWriteMu.Unlock()
	type pendingSetting struct {
		key    model.SettingKey
		plain  string
		stored string
	}
	pending := make([]pendingSetting, 0, len(updates))
	seen := make(map[model.SettingKey]struct{}, len(updates))
	for i := range updates {
		update := updates[i]
		if err := update.Validate(); err != nil {
			return fmt.Errorf("校验设置 %s 失败: %w", update.Key, err)
		}
		if _, exists := seen[update.Key]; exists {
			return fmt.Errorf("设置项重复: %s", update.Key)
		}
		seen[update.Key] = struct{}{}
		if update.Key == model.SettingKeyHeaderTemplates {
			existing, _ := settingCache.Get(update.Key)
			merged, err := restoreHeaderTemplateRedacted(update.Value, existing)
			if err != nil {
				return err
			}
			update.Value = merged
		}
		cached, ok := settingCache.Get(update.Key)
		if !ok {
			return fmt.Errorf("设置项不存在")
		}
		if cached == update.Value {
			continue
		}
		stored, err := sealSettingValue(update.Key, update.Value)
		if err != nil {
			return err
		}
		pending = append(pending, pendingSetting{key: update.Key, plain: update.Value, stored: stored})
	}
	if len(pending) == 0 {
		return nil
	}
	database := db.GetDB()
	if database == nil {
		return fmt.Errorf("保存设置失败: 数据库未初始化")
	}
	if err := database.Transaction(func(tx *gorm.DB) error {
		for _, item := range pending {
			result := tx.Model(&model.Setting{Key: item.key}).Update("Value", item.stored)
			if result.Error != nil {
				return fmt.Errorf("保存设置 %s 失败: %w", item.key, result.Error)
			}
			if result.RowsAffected == 0 {
				return fmt.Errorf("保存设置 %s 失败: 设置项不存在", item.key)
			}
		}
		return nil
	}); err != nil {
		return err
	}
	for _, item := range pending {
		publishSetting(item.key, item.plain)
	}
	return nil
}

// 用线上明文回填模板打码值。
func restoreHeaderTemplateRedacted(incoming, existing string) (string, error) {
	if !strings.Contains(incoming, model.RedactedSecret) {
		return incoming, nil
	}
	var next []model.HeaderTemplate
	if err := json.Unmarshal([]byte(incoming), &next); err != nil {
		return "", fmt.Errorf("请求头模板 JSON 非法: %w", err)
	}
	var current []model.HeaderTemplate
	if existing != "" {
		if err := json.Unmarshal([]byte(existing), &current); err != nil {
			return "", fmt.Errorf("现有请求头模板 JSON 非法: %w", err)
		}
	}
	old := make(map[string]map[string]string, len(current))
	for _, template := range current {
		values := make(map[string]string, len(template.Headers))
		for _, header := range template.Headers {
			values[strings.ToLower(header.HeaderKey)] = header.HeaderValue
		}
		old[template.Name] = values
	}
	for i := range next {
		for j := range next[i].Headers {
			if next[i].Headers[j].HeaderValue != model.RedactedSecret {
				continue
			}
			value, ok := old[next[i].Name][strings.ToLower(next[i].Headers[j].HeaderKey)]
			if !ok || value == "" {
				return "", fmt.Errorf("请求头模板 %s 的 %s 已脱敏且无原值可恢复", next[i].Name, next[i].Headers[j].HeaderKey)
			}
			next[i].Headers[j].HeaderValue = value
		}
	}
	out, err := json.Marshal(next)
	if err != nil {
		return "", fmt.Errorf("序列化请求头模板失败: %w", err)
	}
	return string(out), nil
}

func publishSetting(key model.SettingKey, value string) {
	settingCache.Set(key, value)
	switch key {
	case model.SettingKeyChannelRandomHeaders:
		refreshChannelRandomHeaderCache(value)
	case model.SettingKeyClientStatMaxCount:
		clientStatMu.Lock()
		trimClientStatCacheLocked()
		clientStatMu.Unlock()
	}
}

func SettingGetInt(key model.SettingKey) (int, error) {
	if key == model.SettingKeyAuthJWTSecret {
		return 0, fmt.Errorf("setting is managed internally and cannot be read")
	}
	value, err := SettingGetString(key)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(value)
}

func SettingGetBool(key model.SettingKey) (bool, error) {
	if key == model.SettingKeyAuthJWTSecret {
		return false, fmt.Errorf("setting is managed internally and cannot be read")
	}
	value, err := SettingGetString(key)
	if err != nil {
		return false, err
	}
	return strconv.ParseBool(value)
}

func SettingSetInt(key model.SettingKey, value int) error {
	settingWriteMu.Lock()
	defer settingWriteMu.Unlock()
	valueCache, ok := settingCache.Get(key)
	if !ok {
		return fmt.Errorf("设置项不存在")
	}
	valueCacheNum, err := strconv.Atoi(valueCache)
	if err != nil {
		return fmt.Errorf("保存设置失败: %w", err)
	}
	if valueCacheNum == value {
		return nil
	}
	result := db.GetDB().Model(&model.Setting{Key: key}).Update("Value", value)
	if result.Error != nil {
		return fmt.Errorf("保存设置失败: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return fmt.Errorf("保存设置失败: 设置项不存在")
	}
	publishSetting(key, strconv.Itoa(value))
	return nil
}

func settingRefreshCache(ctx context.Context) error {
	settingWriteMu.Lock()
	defer settingWriteMu.Unlock()
	jwtSecretMu.Lock()
	defer jwtSecretMu.Unlock()

	db := db.GetDB().WithContext(ctx)

	var settings []model.Setting
	if err := db.Find(&settings).Error; err != nil {
		return fmt.Errorf("读取设置失败: %w", err)
	}

	existingKeys := make(map[model.SettingKey]bool)
	for _, setting := range settings {
		existingKeys[setting.Key] = true
	}

	defaultSettings := model.DefaultSettings()
	missingSettings := make([]model.Setting, 0, len(defaultSettings))

	for _, defaultSetting := range defaultSettings {
		if !existingKeys[defaultSetting.Key] {
			missingSettings = append(missingSettings, defaultSetting)
		}
	}

	if len(missingSettings) > 0 {
		stored := make([]model.Setting, len(missingSettings))
		for i, setting := range missingSettings {
			stored[i] = setting
			sealed, err := sealSettingValue(setting.Key, setting.Value)
			if err != nil {
				return err
			}
			stored[i].Value = sealed
		}
		if err := db.CreateInBatches(stored, len(stored)).Error; err != nil {
			return fmt.Errorf("补建缺失设置失败: %w", err)
		}
		// 缓存使用明文默认值; 库内副本已是密文。
		settings = append(settings, missingSettings...)
	}
	for _, setting := range settings {
		plain, err := openSettingValue(setting.Key, setting.Value)
		if err != nil {
			return err
		}
		if setting.Key == model.SettingKeyHeaderTemplates {
			normalized, normalizeErr := model.NormalizeHeaderTemplates(plain)
			if normalizeErr != nil {
				return fmt.Errorf("规范化请求头模板失败: %w", normalizeErr)
			}
			if normalized != plain {
				sealed, sealErr := sealSettingValue(setting.Key, normalized)
				if sealErr != nil {
					return sealErr
				}
				result := db.Model(&model.Setting{Key: setting.Key}).Update("Value", sealed)
				if result.Error != nil {
					return fmt.Errorf("保存规范化请求头模板失败: %w", result.Error)
				}
				if result.RowsAffected == 0 {
					return fmt.Errorf("保存规范化请求头模板失败: 设置项不存在")
				}
				plain = normalized
			}
		}
		if setting.Key == model.SettingKeyAuthJWTSecret {
			authJWTSecretPublishLocked(plain)
		} else {
			publishSetting(setting.Key, plain)
		}
	}
	return nil
}
