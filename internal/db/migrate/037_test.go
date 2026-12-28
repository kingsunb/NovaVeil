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

func TestResetOpencodeAccountAutoProbeToPerChannel(t *testing.T) {
	dsn := fmt.Sprintf("file:migrate037-%d?mode=memory&cache=shared", time.Now().UnixNano())
	database, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	if err := database.AutoMigrate(&model.Channel{}, &model.ChannelModel{}, &model.Setting{}); err != nil {
		t.Fatalf("create tables: %v", err)
	}
	channels := []model.Channel{
		{Name: "probe-on", Enabled: true, AutoProbe: true},
		{Name: "probe-off", Enabled: true},
	}
	if err := database.Create(&channels).Error; err != nil {
		t.Fatalf("seed channels: %v", err)
	}
	seed := []model.Setting{
		{Key: model.SettingKey("opencode_account_auto_probe"), Value: "1"},
		{Key: model.SettingKeyModelFilter, Value: ""},
	}
	if err := database.Create(&seed).Error; err != nil {
		t.Fatalf("seed settings: %v", err)
	}

	if err := resetOpencodeAccountAutoProbeToPerChannel(database); err != nil {
		t.Fatalf("migration: %v", err)
	}

	var remaining int64
	if err := database.Model(&model.Channel{}).Where("auto_probe = ?", true).Count(&remaining).Error; err != nil {
		t.Fatalf("count channels: %v", err)
	}
	if remaining != 0 {
		t.Fatalf("存量渠道 auto_probe 应全部关闭, 仍有 %d 条开启", remaining)
	}
	database.Model(&model.Setting{}).Where("key = ?", "opencode_account_auto_probe").Count(&remaining)
	if remaining != 0 {
		t.Fatalf("旧全局自动体检设置应被删除, 剩余 %d", remaining)
	}
	database.Model(&model.Setting{}).Where("key = ?", model.SettingKeyModelFilter).Count(&remaining)
	if remaining != 1 {
		t.Fatalf("其它设置行不应受影响, got %d", remaining)
	}
}
