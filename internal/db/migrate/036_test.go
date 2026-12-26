package migrate

import (
	"fmt"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/kingsunb/NovaVeil/internal/model"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestResetLegacyTokenDensities(t *testing.T) {
	dsn := fmt.Sprintf("file:migrate036-%d?mode=memory&cache=shared", time.Now().UnixNano())
	database, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	if err := database.AutoMigrate(&model.TokenDensity{}); err != nil {
		t.Fatalf("create token densities: %v", err)
	}
	seed := []model.TokenDensity{
		{ChannelID: 1, Model: "m1", Density: 1.634, SampleCount: 48},
		{ChannelID: 2, Model: "m2", Density: 0.87, SampleCount: 3},
	}
	if err := database.Create(&seed).Error; err != nil {
		t.Fatalf("seed token densities: %v", err)
	}

	if err := resetLegacyTokenDensities(database); err != nil {
		t.Fatalf("reset token densities: %v", err)
	}

	var count int64
	if err := database.Model(&model.TokenDensity{}).Count(&count).Error; err != nil {
		t.Fatalf("count token densities: %v", err)
	}
	if count != 0 {
		t.Fatalf("旧密度应全部清空, 剩余 %d", count)
	}
}
