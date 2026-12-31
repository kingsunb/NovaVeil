package op

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/charmbracelet/log"
	"github.com/kingsunb/NovaVeil/internal/db"
	"github.com/kingsunb/NovaVeil/internal/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var (
	ErrMaskConfigConflict = errors.New("脱敏配置已变更，请核对最新配置后重试")
	ErrMaskConfigInvalid  = errors.New("脱敏配置无效")
)

// 管理端配置及其保存基线。
type MaskConfigSnapshot struct {
	model.MaskConfig
	Revision string `json:"revision"`
}

// MaskConfigGet 读取脱敏配置。
//
// 设置项不存在时返回全关默认配置(键缺失=关), 与 SettingKeyConversationLog 的
// 「setting not found 即视为关」语义一致, 不把键缺失当错误上抛。
// 走 SettingGetString 命中 settingCache, 管理台改写即刷新, 热生效无需重启。
func MaskConfigGet() (model.MaskConfig, error) {
	raw, err := SettingGetString(model.SettingKeyMaskConfig)
	if err != nil {
		// 键缺失视为全关: 出厂/未初始化/被运维删除等场景都收敛到「不脱敏」。
		if errors.Is(err, errSettingNotFound) {
			return model.DefaultMaskConfig(), nil
		}
		return model.DefaultMaskConfig(), err
	}
	return decodeMaskConfig(raw)
}

func decodeMaskConfig(raw string) (model.MaskConfig, error) {
	cfg, err := model.ParseMaskConfig(raw)
	if err != nil {
		return model.MaskConfig{}, fmt.Errorf("%w: %w", ErrMaskConfigInvalid, err)
	}
	return cfg, nil
}

func maskRevision(raw string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(raw)))
}

// 读取持久化配置及版本。
func MaskConfigRead(ctx context.Context) (MaskConfigSnapshot, error) {
	row := model.Setting{Key: model.SettingKeyMaskConfig}
	err := db.GetDB().WithContext(ctx).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return MaskConfigSnapshot{MaskConfig: model.DefaultMaskConfig(), Revision: maskRevision("")}, nil
	}
	if err != nil {
		return MaskConfigSnapshot{}, fmt.Errorf("读取脱敏配置失败: %w", err)
	}
	cfg, err := decodeMaskConfig(row.Value)
	if err != nil {
		log.Warnf("mask config invalid, admin read returns disabled default: %v", err)
		return MaskConfigSnapshot{
			MaskConfig: model.DefaultMaskConfig(),
			Revision:   maskRevision(row.Value),
		}, nil
	}
	return MaskConfigSnapshot{MaskConfig: cfg, Revision: maskRevision(row.Value)}, nil
}

// 仅在版本匹配时保存整份配置。
func MaskConfigSet(ctx context.Context, next MaskConfigSnapshot) (MaskConfigSnapshot, error) {
	if next.Revision == "" {
		return MaskConfigSnapshot{}, fmt.Errorf("%w，请先读取最新版本", ErrMaskConfigInvalid)
	}
	if err := next.Validate(); err != nil {
		return MaskConfigSnapshot{}, fmt.Errorf("%w: %w", ErrMaskConfigInvalid, err)
	}
	data, err := json.Marshal(next.MaskConfig)
	if err != nil {
		return MaskConfigSnapshot{}, fmt.Errorf("脱敏配置序列化失败: %w", err)
	}
	raw := string(data)
	settingWriteMu.Lock()
	defer settingWriteMu.Unlock()
	err = db.GetDB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		row := model.Setting{Key: model.SettingKeyMaskConfig}
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&row).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return fmt.Errorf("读取脱敏配置失败: %w", err)
		}
		if maskRevision(row.Value) != next.Revision {
			return ErrMaskConfigConflict
		}
		if errors.Is(err, gorm.ErrRecordNotFound) {
			row.Value = raw
			return tx.Create(&row).Error
		}
		if row.Value == raw {
			return nil
		}
		return tx.Model(&row).Update("value", raw).Error
	})
	if err != nil {
		return MaskConfigSnapshot{}, err
	}
	publishSetting(model.SettingKeyMaskConfig, raw)
	next.Revision = maskRevision(raw)
	return next, nil
}
