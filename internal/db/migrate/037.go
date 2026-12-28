package migrate

import (
	"github.com/kingsunb/NovaVeil/internal/model"
	"gorm.io/gorm"
)

func init() {
	RegisterAfterAutoMigration(Migration{
		Version: 37,
		Up:      resetOpencodeAccountAutoProbeToPerChannel,
	})
}

// resetOpencodeAccountAutoProbeToPerChannel 关闭存量渠道自动体检并删除旧全局开关。
func resetOpencodeAccountAutoProbeToPerChannel(db *gorm.DB) error {
	if db == nil {
		return nil
	}
	if db.Migrator().HasTable(&model.Channel{}) {
		if err := db.Model(&model.Channel{}).Where("1 = 1").Update("auto_probe", false).Error; err != nil {
			return err
		}
	}
	if db.Migrator().HasTable(&model.Setting{}) {
		if err := db.Where("key = ?", "opencode_account_auto_probe").Delete(&model.Setting{}).Error; err != nil {
			return err
		}
	}
	return nil
}
