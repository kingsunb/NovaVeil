package migrate

import (
	"github.com/kingsunb/NovaVeil/internal/model"
	"gorm.io/gorm"
)

func init() {
	RegisterAfterAutoMigration(Migration{
		Version: 36,
		Up:      resetLegacyTokenDensities,
	})
}

// resetLegacyTokenDensities 清空旧单比例密度，按两段模型重新学习。
func resetLegacyTokenDensities(db *gorm.DB) error {
	if db == nil || !db.Migrator().HasTable(&model.TokenDensity{}) {
		return nil
	}
	return db.Where("1 = 1").Delete(&model.TokenDensity{}).Error
}
