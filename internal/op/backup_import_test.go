package op

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/kingsunb/NovaVeil/internal/db"
	"github.com/kingsunb/NovaVeil/internal/model"
	"github.com/kingsunb/NovaVeil/internal/seal"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// cleanupImportTestRows 删除导入测试使用的高 ID 段行, 避免跨测试污染。
func cleanupImportTestRows(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	gorm := db.GetDB().WithContext(ctx)
	gorm.Where("id >= 920000 AND id < 930000").Delete(&model.ChannelModel{})
	gorm.Where("id >= 920000 AND id < 930000").Delete(&model.GroupItem{})
	gorm.Where("id >= 920000 AND id < 930000").Delete(&model.Group{})
	gorm.Where("id >= 920000 AND id < 930000").Delete(&model.Channel{})
	gorm.Where("id >= 920000 AND id < 930000").Delete(&model.APIKey{})
	refreshImportTestCaches(t)
}

func refreshImportTestCaches(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	if err := channelRefreshCache(ctx); err != nil {
		t.Errorf("refresh channel cache: %v", err)
	}
	if err := groupRefreshCache(ctx); err != nil {
		t.Errorf("refresh group cache: %v", err)
	}
	if err := apiKeyRefreshCache(ctx); err != nil {
		t.Errorf("refresh API key cache: %v", err)
	}
}

func TestImportRejectsEmbeddedChildRows(t *testing.T) {
	dump := &model.DBDump{
		Channels: []model.Channel{{ID: 920010, Name: "nested-channel", BaseURL: "https://example.com", Models: []model.ChannelModel{{Name: "nested"}}}},
		Groups:   []model.Group{{ID: 920020, Name: "nested-group", Items: []model.GroupItem{{RefGroupName: "nested-group"}}}},
	}
	preview, err := DBImportPreview(context.Background(), dump)
	if err != nil || preview.CanImport {
		t.Fatalf("nested rows were not rejected: %+v, %v", preview, err)
	}
	issues := strings.Join(preview.SettingsIssues, " ")
	if !strings.Contains(issues, "group_items") || !strings.Contains(issues, "channel_models") {
		t.Fatalf("missing import issues: %s", issues)
	}
}

func TestImportPostgresAdvancesSequencesWithoutRewind(t *testing.T) {
	conn := db.GetDB()
	if conn.Dialector.Name() != "postgres" {
		t.Skip("仅 PostgreSQL 使用独立序列")
	}
	ctx := context.Background()
	tables := []string{"group_items", "groups", "channel_models", "channels", "api_keys", "usage_buckets"}
	nextID := func(table string) int64 {
		t.Helper()
		var id int64
		if err := conn.Raw("SELECT nextval(pg_get_serial_sequence(?, 'id'))", table).Row().Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	// 避开其他用例的固定编号。
	var high int64 = 1000000
	for _, table := range tables {
		var current int64
		if err := conn.Raw("SELECT COALESCE(MAX(id), 0) FROM " + table).Row().Scan(&current); err != nil {
			t.Fatal(err)
		}
		high = max(high, current, nextID(table))
	}
	if high > math.MaxInt-3 {
		t.Fatalf("not enough sequence values above %d for the import test", high)
	}
	id := int(high + 1)
	dump := &model.DBDump{
		Version:       dbDumpVersion,
		Channels:      []model.Channel{{ID: id, Name: "seq-channel", Type: model.ChannelProviderOpenAI, BaseURL: "https://example.com"}},
		ChannelModels: []model.ChannelModel{{ID: id, ChannelID: id, Name: "seq-model"}},
		Groups:        []model.Group{{ID: id, Name: "seq-group"}},
		GroupItems:    []model.GroupItem{{ID: id, GroupID: id, ChannelModelID: id}},
		APIKeys:       []model.APIKey{{ID: id, Name: "seq-key", APIKey: "test-backup-sequence-00000000000000000000"}},
		UsageBuckets:  []model.UsageBucket{{ID: int64(id), BucketAt: time.Unix(0, 0).UTC(), ModelName: "seq-model"}},
	}
	t.Cleanup(func() {
		for _, table := range tables {
			if err := conn.Exec("DELETE FROM "+table+" WHERE id = ?", id).Error; err != nil {
				t.Error(err)
			}
		}
		refreshImportTestCaches(t)
	})
	previous := make(map[string]int64)
	for round, expected := range []int64{1, 0} {
		result, err := DBImportIncremental(ctx, dump)
		if err != nil {
			t.Fatalf("import %d: %v", round, err)
		}
		for _, table := range tables {
			if result.RowsAffected[table] != expected {
				t.Fatalf("unexpected %s rows on import %d: %v", table, round, result.RowsAffected)
			}
			got := nextID(table)
			if got <= int64(id) || got <= previous[table] {
				t.Fatalf("%s next=%d, imported=%d, previous=%d", table, got, id, previous[table])
			}
			previous[table] = got
		}
	}
}

func TestImportPostgresSequenceBoundaries(t *testing.T) {
	conn := db.GetDB()
	if conn.Dialector.Name() != "postgres" {
		t.Skip("仅 PostgreSQL 使用独立序列")
	}
	tx := conn.Begin()
	if tx.Error != nil {
		t.Fatal(tx.Error)
	}
	defer func() {
		if err := tx.Rollback().Error; err != nil {
			t.Error(err)
		}
	}()
	const table = "backup_sequence_bounds"
	if err := tx.Exec("CREATE TEMP TABLE " + table + " (id BIGSERIAL PRIMARY KEY) ON COMMIT DROP").Error; err != nil {
		t.Fatal(err)
	}
	if err := advanceImportSequence(tx, table); err != nil {
		t.Fatalf("empty table: %v", err)
	}
	if err := tx.Exec("INSERT INTO " + table + " (id) VALUES (1)").Error; err != nil {
		t.Fatal(err)
	}
	if err := advanceImportSequence(tx, table); err != nil {
		t.Fatalf("first ID already taken: %v", err)
	}
	var id int64
	if err := tx.Raw("INSERT INTO " + table + " DEFAULT VALUES RETURNING id").Row().Scan(&id); err != nil || id != 2 {
		t.Fatalf("generated ID = %d, %v, want 2", id, err)
	}
	if err := tx.Exec("SELECT setval(pg_get_serial_sequence(?, 'id'), ?, true)", table, int64(math.MaxInt64)).Error; err != nil {
		t.Fatal(err)
	}
	if err := advanceImportSequence(tx, table); err == nil || !strings.Contains(err.Error(), "序列已耗尽") {
		t.Fatalf("unexpected exhausted sequence error: %v", err)
	}
	if err := tx.Exec("INSERT INTO "+table+" (id) VALUES (?)", int64(math.MaxInt64)).Error; err != nil {
		t.Fatal(err)
	}
	if err := advanceImportSequence(tx, table); err == nil || !strings.Contains(err.Error(), "主键已达上限") {
		t.Fatalf("unexpected exhausted ID error: %v", err)
	}
}

func TestDBExportAllPostgresRepeatableReadSnapshot(t *testing.T) {
	conn := db.GetDB()
	if conn.Dialector.Name() != "postgres" {
		t.Skip("仅 PostgreSQL 需要显式重复读隔离")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	channel := model.Channel{Name: "export-snapshot-channel", Type: model.ChannelProviderOpenAI, BaseURL: "https://example.com"}
	if err := conn.Create(&channel).Error; err != nil {
		t.Fatalf("seed channel: %v", err)
	}
	t.Cleanup(func() {
		if err := conn.Where("channel_id = ?", channel.ID).Delete(&model.ChannelModel{}).Error; err != nil {
			t.Error(err)
		}
		if err := conn.Delete(&channel).Error; err != nil {
			t.Error(err)
		}
		refreshImportTestCaches(t)
	})
	channelModel := model.ChannelModel{ChannelID: channel.ID, Name: "export-snapshot-model"}
	if err := conn.Create(&channelModel).Error; err != nil {
		t.Fatalf("seed channel model: %v", err)
	}

	const callback = "test_delete_channel_during_export"
	query := conn.Callback().Query()
	deleted := false
	if err := query.After("gorm:query").Register(callback, func(read *gorm.DB) {
		if read.Error != nil || read.Statement.Context != ctx || read.Statement.Table != "channels" {
			return
		}
		// 从另一连接提交删除。
		err := conn.WithContext(ctx).Transaction(func(write *gorm.DB) error {
			if err := write.Delete(&channelModel).Error; err != nil {
				return err
			}
			return write.Delete(&channel).Error
		})
		if err != nil {
			read.Error = err
			return
		}
		deleted = true
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := query.Remove(callback); err != nil {
			t.Error(err)
		}
	})
	dump, err := DBExportAll(ctx)
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	if !deleted {
		t.Fatal("expected second transaction to commit after reading channels")
	}
	var channelFound, modelFound bool
	for _, row := range dump.Channels {
		channelFound = channelFound || row.ID == channel.ID
	}
	for _, row := range dump.ChannelModels {
		modelFound = modelFound || (row.ID == channelModel.ID && row.ChannelID == channel.ID)
	}
	if !channelFound || !modelFound {
		t.Fatalf("export mixed database snapshots: target channel=%v model=%v", channelFound, modelFound)
	}
}

// TestImportEmptyDB 验证向无渠道/分组的库导入正常落库。
func TestImportEmptyDB(t *testing.T) {
	ctx := context.Background()
	t.Cleanup(func() { cleanupImportTestRows(t) })

	dump := &model.DBDump{
		Version: dbDumpVersion,
		Channels: []model.Channel{
			{ID: 920001, Name: "sta06-empty-channel", Type: model.ChannelProviderOpenAI, BaseURL: "https://example.com"},
		},
		ChannelModels: []model.ChannelModel{
			{ID: 920101, ChannelID: 920001, Name: "model-empty"},
		},
	}

	result, err := DBImportIncremental(ctx, dump)
	if err != nil {
		t.Fatalf("DBImportIncremental: %v", err)
	}
	if result.RowsAffected["channels"] != 1 {
		t.Fatalf("channels rows affected = %d, want 1", result.RowsAffected["channels"])
	}
	if result.RowsAffected["channel_models"] != 1 {
		t.Fatalf("channel_models rows affected = %d, want 1", result.RowsAffected["channel_models"])
	}

	var ch model.Channel
	if err := db.GetDB().First(&ch, 920001).Error; err != nil {
		t.Fatalf("channel not inserted: %v", err)
	}
	if ch.Name != "sta06-empty-channel" {
		t.Fatalf("channel name = %q, want sta06-empty-channel", ch.Name)
	}
}

// TestImportRepeatSameDump 验证同库重复导入全部跳过(DO NOTHING), 不产生重复或覆盖。
func TestImportRepeatSameDump(t *testing.T) {
	ctx := context.Background()
	t.Cleanup(func() { cleanupImportTestRows(t) })

	dump := &model.DBDump{
		Version: dbDumpVersion,
		Channels: []model.Channel{
			{ID: 920001, Name: "sta06-repeat-channel", Type: model.ChannelProviderOpenAI, BaseURL: "https://example.com"},
		},
		ChannelModels: []model.ChannelModel{
			{ID: 920101, ChannelID: 920001, Name: "model-repeat"},
		},
	}

	first, err := DBImportIncremental(ctx, dump)
	require.NoError(t, err)
	require.Equal(t, []int{920001}, first.ImportedChannelIDs)
	// 第二次导入相同 dump: 全部 DO NOTHING。
	result2, err := DBImportIncremental(ctx, dump)
	if err != nil {
		t.Fatalf("second import: %v", err)
	}
	require.Empty(t, result2.ImportedChannelIDs)
	if result2.RowsAffected["channels"] != 0 {
		t.Fatalf("repeat channels rows affected = %d, want 0", result2.RowsAffected["channels"])
	}
	if result2.RowsAffected["channel_models"] != 0 {
		t.Fatalf("repeat channel_models rows affected = %d, want 0", result2.RowsAffected["channel_models"])
	}
}

// TestImportForeignSameID 是 STA-06 核心修复验证:
// 当前库 channel id=1 是 A, 外库相同 id 是 B; B 渠道被跳过(DO NOTHING),
// 且外库同 ID 的 channel_model 也必须跳过, 不能覆盖 A 的实际模型/路由。
func TestImportForeignSameID(t *testing.T) {
	ctx := context.Background()
	t.Cleanup(func() { cleanupImportTestRows(t) })

	// 当前库: 渠道 A + 模型 model-a
	localA := model.Channel{ID: 920001, Name: "sta06-local-A", Type: model.ChannelProviderOpenAI, BaseURL: "https://a.invalid"}
	localModel := model.ChannelModel{ID: 920101, ChannelID: 920001, Name: "model-a"}
	if err := db.GetDB().Create(&localA).Error; err != nil {
		t.Fatalf("seed local channel A: %v", err)
	}
	if err := db.GetDB().Create(&localModel).Error; err != nil {
		t.Fatalf("seed local model: %v", err)
	}

	// 外库 dump: 同 ID 渠道 B + 同 ID 模型 model-b
	dump := &model.DBDump{
		Version: dbDumpVersion,
		Channels: []model.Channel{
			{ID: 920001, Name: "sta06-foreign-B", Type: model.ChannelProviderOpenAI, BaseURL: "https://example.com"},
		},
		ChannelModels: []model.ChannelModel{
			{ID: 920101, ChannelID: 920001, Name: "model-b"},
		},
	}

	if _, err := DBImportIncremental(ctx, dump); err != nil {
		t.Fatalf("import foreign dump: %v", err)
	}

	// 渠道 A 必须保持不变。
	var ch model.Channel
	if err := db.GetDB().First(&ch, 920001).Error; err != nil {
		t.Fatalf("read channel: %v", err)
	}
	if ch.Name != "sta06-local-A" {
		t.Fatalf("channel name = %q, want sta06-local-A (DO NOTHING on PK)", ch.Name)
	}
	if ch.BaseURL != "https://a.invalid" {
		t.Fatalf("channel base_url = %q, want https://a.invalid", ch.BaseURL)
	}

	// channel_model 必须保持 model-a, 不能被 model-b 覆盖。
	var cm model.ChannelModel
	if err := db.GetDB().First(&cm, 920101).Error; err != nil {
		t.Fatalf("read channel model: %v", err)
	}
	if cm.Name != "model-a" {
		t.Fatalf("channel_model name = %q, want model-a (DO NOTHING, not UpdateAll)", cm.Name)
	}
}

// TestImportForeignChannelIdentityRejectsNewModel 验证同 ID 但名称不同的本地渠道不能被新增模型挂靠。
func TestImportForeignChannelIdentityRejectsNewModel(t *testing.T) {
	ctx := context.Background()
	t.Cleanup(func() { cleanupImportTestRows(t) })

	local := model.Channel{ID: 920001, Name: "audit-local-channel", Type: model.ChannelProviderOpenAI, BaseURL: "https://local.invalid"}
	if err := db.GetDB().Create(&local).Error; err != nil {
		t.Fatalf("seed local channel: %v", err)
	}

	dump := &model.DBDump{
		Version: dbDumpVersion,
		Channels: []model.Channel{
			{ID: 920001, Name: "audit-foreign-channel", Type: model.ChannelProviderOpenAI, BaseURL: "https://example.com"},
		},
		ChannelModels: []model.ChannelModel{
			{ID: 920102, ChannelID: 920001, Name: "audit-new-model"},
		},
	}

	_, err := DBImportIncremental(ctx, dump)
	if err == nil {
		t.Fatal("import with mismatched parent channel should fail")
	}
	var valErr *DBImportValidationError
	if !errors.As(err, &valErr) {
		t.Fatalf("error should be DBImportValidationError, got %T: %v", err, err)
	}
	found := false
	for _, ref := range valErr.Preview.InvalidRefs {
		if ref.Table == "channel_models" && ref.ID == 920102 {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("preview should report channel_models id=920102, got %+v", valErr.Preview.InvalidRefs)
	}
	var count int64
	if err := db.GetDB().Model(&model.ChannelModel{}).Where("id = ?", 920102).Count(&count).Error; err != nil {
		t.Fatalf("count channel model: %v", err)
	}
	if count != 0 {
		t.Fatalf("channel model 920102 must not be written, got %d rows", count)
	}
}

// TestImportForeignGroupIdentityRejectsNewItem 验证同 ID 但名称不同的本地分组不能被新增成员挂靠。
func TestImportForeignGroupIdentityRejectsNewItem(t *testing.T) {
	ctx := context.Background()
	t.Cleanup(func() { cleanupImportTestRows(t) })

	local := model.Group{ID: 920010, Name: "audit-local-group", Mode: model.GroupModeFailover}
	ref := model.Group{ID: 920011, Name: "audit-ref-group", Mode: model.GroupModeFailover}
	if err := db.GetDB().Create(&local).Error; err != nil {
		t.Fatalf("seed local group: %v", err)
	}
	if err := db.GetDB().Create(&ref).Error; err != nil {
		t.Fatalf("seed ref group: %v", err)
	}

	dump := &model.DBDump{
		Version: dbDumpVersion,
		Groups: []model.Group{
			{ID: 920010, Name: "audit-foreign-group", Mode: model.GroupModeFailover},
		},
		GroupItems: []model.GroupItem{
			{ID: 920020, GroupID: 920010, RefGroupName: "audit-ref-group", Priority: 1},
		},
	}

	_, err := DBImportIncremental(ctx, dump)
	if err == nil {
		t.Fatal("import with mismatched parent group should fail")
	}
	var valErr *DBImportValidationError
	if !errors.As(err, &valErr) {
		t.Fatalf("error should be DBImportValidationError, got %T: %v", err, err)
	}
	found := false
	for _, ref := range valErr.Preview.InvalidRefs {
		if ref.Table == "group_items" && ref.ID == 920020 {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("preview should report group_items id=920020, got %+v", valErr.Preview.InvalidRefs)
	}
	var count int64
	if err := db.GetDB().Model(&model.GroupItem{}).Where("id = ?", 920020).Count(&count).Error; err != nil {
		t.Fatalf("count group item: %v", err)
	}
	if count != 0 {
		t.Fatalf("group item 920020 must not be written, got %d rows", count)
	}
}

// TestImportSkipsExistingGroupItemBeforeRefValidation 验证已存在 ID 的成员按 DO NOTHING 跳过,
// 即使其父引用失效也不阻塞整份导入。
func TestImportSkipsExistingGroupItemBeforeRefValidation(t *testing.T) {
	ctx := context.Background()
	t.Cleanup(func() { cleanupImportTestRows(t) })

	group := model.Group{ID: 920010, Name: "audit-existing-group", Mode: model.GroupModeFailover}
	item := model.GroupItem{ID: 920020, GroupID: 920010, RefGroupName: "missing-group", Priority: 1}
	if err := db.GetDB().Create(&group).Error; err != nil {
		t.Fatalf("seed group: %v", err)
	}
	if err := db.GetDB().Create(&item).Error; err != nil {
		t.Fatalf("seed group item: %v", err)
	}

	dump := &model.DBDump{
		Version: dbDumpVersion,
		Groups: []model.Group{
			{ID: 920010, Name: "audit-existing-group", Mode: model.GroupModeFailover},
		},
		GroupItems: []model.GroupItem{
			{ID: 920020, GroupID: 920010, RefGroupName: "missing-group", Priority: 1},
		},
	}

	result, err := DBImportIncremental(ctx, dump)
	if err != nil {
		t.Fatalf("existing group item should be skipped without validation: %v", err)
	}
	if result.RowsAffected["groups"] != 0 || result.RowsAffected["group_items"] != 0 {
		t.Fatalf("existing rows should be skipped, got %+v", result.RowsAffected)
	}
}

// TestImportReusesExistingModelWhenChannelNameConflicts 验证同 ID 异名渠道不会连带
// 禁用本地现存模型，新成员仍可引用该模型。
func TestImportReusesExistingModelWhenChannelNameConflicts(t *testing.T) {
	ctx := context.Background()
	t.Cleanup(func() { cleanupImportTestRows(t) })

	channel := model.Channel{ID: 920001, Name: "audit-local-channel", Type: model.ChannelProviderOpenAI, BaseURL: "https://local.invalid"}
	channelModel := model.ChannelModel{ID: 920101, ChannelID: 920001, Name: "audit-local-model"}
	group := model.Group{ID: 920010, Name: "audit-local-group", Mode: model.GroupModeFailover}
	if err := db.GetDB().Create(&channel).Error; err != nil {
		t.Fatalf("seed channel: %v", err)
	}
	if err := db.GetDB().Create(&channelModel).Error; err != nil {
		t.Fatalf("seed channel model: %v", err)
	}
	if err := db.GetDB().Create(&group).Error; err != nil {
		t.Fatalf("seed group: %v", err)
	}

	dump := &model.DBDump{
		Version: dbDumpVersion,
		Channels: []model.Channel{
			{ID: 920001, Name: "audit-foreign-channel", Type: model.ChannelProviderOpenAI, BaseURL: "https://example.com"},
		},
		ChannelModels: []model.ChannelModel{
			{ID: 920101, ChannelID: 920001, Name: "audit-local-model"},
		},
		GroupItems: []model.GroupItem{
			{ID: 920020, GroupID: 920010, ChannelModelID: 920101, Priority: 1},
		},
	}

	result, err := DBImportIncremental(ctx, dump)
	if err != nil {
		t.Fatalf("existing model should remain usable: %v", err)
	}
	if result.RowsAffected["group_items"] != 1 {
		t.Fatalf("group item rows affected = %d, want 1", result.RowsAffected["group_items"])
	}
}

// TestImportMissingGroupIDRejected 验证分组成员所属 GroupID 不存在时预检失败。
func TestImportMissingGroupIDRejected(t *testing.T) {
	ctx := context.Background()
	t.Cleanup(func() { cleanupImportTestRows(t) })

	dump := &model.DBDump{
		Version: dbDumpVersion,
		Groups: []model.Group{
			{ID: 920010, Name: "audit-parent-group", Mode: model.GroupModeFailover},
		},
		GroupItems: []model.GroupItem{
			{ID: 920020, GroupID: 920399, RefGroupName: "audit-parent-group", Priority: 1},
		},
	}

	_, err := DBImportIncremental(ctx, dump)
	if err == nil {
		t.Fatal("import with missing parent group should fail")
	}
	var valErr *DBImportValidationError
	if !errors.As(err, &valErr) {
		t.Fatalf("error should be DBImportValidationError, got %T: %v", err, err)
	}
	found := false
	for _, ref := range valErr.Preview.InvalidRefs {
		if ref.Table == "group_items" && ref.ID == 920020 && strings.Contains(ref.Desc, "所属分组") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("preview should report missing group_id, got %+v", valErr.Preview.InvalidRefs)
	}
}

// TestImportIdentityConsistentReusesParents 验证同 ID 同名称的父行可复用, 新增子行正常落库。
func TestImportIdentityConsistentReusesParents(t *testing.T) {
	ctx := context.Background()
	t.Cleanup(func() { cleanupImportTestRows(t) })

	ch := model.Channel{ID: 920001, Name: "audit-consistent-channel", Type: model.ChannelProviderOpenAI, BaseURL: "https://local.invalid"}
	cm := model.ChannelModel{ID: 920101, ChannelID: 920001, Name: "audit-existing-model"}
	group := model.Group{ID: 920010, Name: "audit-consistent-group", Mode: model.GroupModeFailover}
	if err := db.GetDB().Create(&ch).Error; err != nil {
		t.Fatalf("seed channel: %v", err)
	}
	if err := db.GetDB().Create(&cm).Error; err != nil {
		t.Fatalf("seed channel model: %v", err)
	}
	if err := db.GetDB().Create(&group).Error; err != nil {
		t.Fatalf("seed group: %v", err)
	}

	dump := &model.DBDump{
		Version: dbDumpVersion,
		Channels: []model.Channel{
			{ID: 920001, Name: "audit-consistent-channel", Type: model.ChannelProviderOpenAI, BaseURL: "https://local.invalid"},
		},
		ChannelModels: []model.ChannelModel{
			{ID: 920102, ChannelID: 920001, Name: "audit-added-model"},
		},
		Groups: []model.Group{
			{ID: 920010, Name: "audit-consistent-group", Mode: model.GroupModeFailover},
		},
		GroupItems: []model.GroupItem{
			{ID: 920020, GroupID: 920010, ChannelModelID: 920102, Priority: 1},
		},
	}

	result, err := DBImportIncremental(ctx, dump)
	if err != nil {
		t.Fatalf("identity-consistent import: %v", err)
	}
	if result.RowsAffected["channels"] != 0 || result.RowsAffected["groups"] != 0 {
		t.Fatalf("existing parents should be skipped, got %+v", result.RowsAffected)
	}
	if result.RowsAffected["channel_models"] != 1 || result.RowsAffected["group_items"] != 1 {
		t.Fatalf("new children should be inserted, got %+v", result.RowsAffected)
	}
}

func TestImportDuplicateSettingRejectedBeforeWrite(t *testing.T) {
	ctx := context.Background()
	dump := &model.DBDump{Settings: []model.Setting{
		{Key: model.SettingKeySyncLLMInterval, Value: "12"},
		{Key: model.SettingKeySyncLLMInterval, Value: "24"},
	}}
	preview, err := DBImportPreview(ctx, dump)
	require.NoError(t, err)
	require.False(t, preview.CanImport)
	require.Contains(t, strings.Join(preview.SettingsIssues, " "), "重复")
	_, err = DBImportIncremental(ctx, dump)
	var invalid *DBImportValidationError
	require.ErrorAs(t, err, &invalid)
}

// TestImportInvalidSettings 验证导入设置执行与正常写接口相同的校验, 非法值被拒绝。
func TestImportInvalidSettings(t *testing.T) {
	ctx := context.Background()
	t.Cleanup(func() { cleanupImportTestRows(t) })

	dump := &model.DBDump{
		Version: dbDumpVersion,
		Settings: []model.Setting{
			{Key: model.SettingKeySyncLLMInterval, Value: "0"}, // < 1, 非法
		},
	}

	_, err := DBImportIncremental(ctx, dump)
	if err == nil {
		t.Fatal("import with invalid sync_llm_interval=0 should fail")
	}
	var valErr *DBImportValidationError
	if !errors.As(err, &valErr) {
		t.Fatalf("error should be DBImportValidationError, got %T: %v", err, err)
	}
	if len(valErr.Preview.SettingsIssues) == 0 {
		t.Fatal("preview should report settings issues")
	}
}

// TestImportInvalidSettingsUpperBound 验证 sync_llm_interval 超上限被拒绝。
func TestImportInvalidSettingsUpperBound(t *testing.T) {
	ctx := context.Background()
	t.Cleanup(func() { cleanupImportTestRows(t) })

	dump := &model.DBDump{
		Version: dbDumpVersion,
		Settings: []model.Setting{
			{Key: model.SettingKeySyncLLMInterval, Value: "999999"}, // > 8760, 非法
		},
	}

	_, err := DBImportIncremental(ctx, dump)
	if err == nil {
		t.Fatal("import with sync_llm_interval=999999 should fail")
	}
	var valErr *DBImportValidationError
	if !errors.As(err, &valErr) {
		t.Fatalf("error should be DBImportValidationError, got %T: %v", err, err)
	}
}

// TestImportMissingChannelRef 验证渠道模型引用不存在的渠道时被拒绝。
func TestImportMissingChannelRef(t *testing.T) {
	ctx := context.Background()
	t.Cleanup(func() { cleanupImportTestRows(t) })

	dump := &model.DBDump{
		Version: dbDumpVersion,
		ChannelModels: []model.ChannelModel{
			{ID: 920301, ChannelID: 920399, Name: "orphan-model"}, // 920399 不存在
		},
	}

	_, err := DBImportIncremental(ctx, dump)
	if err == nil {
		t.Fatal("import with orphan channel_model should fail")
	}
	var valErr *DBImportValidationError
	if !errors.As(err, &valErr) {
		t.Fatalf("error should be DBImportValidationError, got %T: %v", err, err)
	}
	if len(valErr.Preview.InvalidRefs) == 0 {
		t.Fatal("preview should report invalid references")
	}
}

// TestImportMissingGroupItemRef 验证分组成员引用不存在的渠道模型/分组时被拒绝。
func TestImportMissingGroupItemRef(t *testing.T) {
	ctx := context.Background()
	t.Cleanup(func() { cleanupImportTestRows(t) })

	dump := &model.DBDump{
		Version: dbDumpVersion,
		Groups: []model.Group{
			{ID: 920010, Name: "sta06-missing-ref-group", Mode: model.GroupModeFailover},
		},
		GroupItems: []model.GroupItem{
			{ID: 920020, GroupID: 920010, ChannelModelID: 920399, Priority: 1}, // 920399 不存在
		},
	}

	_, err := DBImportIncremental(ctx, dump)
	if err == nil {
		t.Fatal("import with missing channel_model ref should fail")
	}
	var valErr *DBImportValidationError
	if !errors.As(err, &valErr) {
		t.Fatalf("error should be DBImportValidationError, got %T: %v", err, err)
	}
}

// TestImportCircularGroupRef 验证分组引用循环被检测并拒绝。
func TestImportCircularGroupRef(t *testing.T) {
	ctx := context.Background()
	t.Cleanup(func() { cleanupImportTestRows(t) })

	dump := &model.DBDump{
		Version: dbDumpVersion,
		Groups: []model.Group{
			{ID: 920010, Name: "sta06-cycle-x", Mode: model.GroupModeFailover},
			{ID: 920011, Name: "sta06-cycle-y", Mode: model.GroupModeFailover},
		},
		GroupItems: []model.GroupItem{
			{ID: 920020, GroupID: 920010, RefGroupName: "sta06-cycle-y", Priority: 1},
			{ID: 920021, GroupID: 920011, RefGroupName: "sta06-cycle-x", Priority: 1},
		},
	}

	_, err := DBImportIncremental(ctx, dump)
	if err == nil {
		t.Fatal("import with circular group ref should fail")
	}
	var valErr *DBImportValidationError
	if !errors.As(err, &valErr) {
		t.Fatalf("error should be DBImportValidationError, got %T: %v", err, err)
	}
	if len(valErr.Preview.Cycles) == 0 {
		t.Fatal("preview should detect reference cycle")
	}
}

// TestImportSelfReferencingGroup 验证分组自引用被检测并拒绝。
func TestImportSelfReferencingGroup(t *testing.T) {
	ctx := context.Background()
	t.Cleanup(func() { cleanupImportTestRows(t) })

	dump := &model.DBDump{
		Version: dbDumpVersion,
		Groups: []model.Group{
			{ID: 920010, Name: "sta06-self-ref", Mode: model.GroupModeFailover},
		},
		GroupItems: []model.GroupItem{
			{ID: 920020, GroupID: 920010, RefGroupName: "sta06-self-ref", Priority: 1},
		},
	}

	_, err := DBImportIncremental(ctx, dump)
	if err == nil {
		t.Fatal("import with self-referencing group should fail")
	}
	var valErr *DBImportValidationError
	if !errors.As(err, &valErr) {
		t.Fatalf("error should be DBImportValidationError, got %T: %v", err, err)
	}
	if len(valErr.Preview.Cycles) == 0 {
		t.Fatal("preview should detect self-reference cycle")
	}
}

// TestImportTransactionAbort 验证校验失败时事务回滚, 已验证通过的行也不落库。
func TestImportTransactionAbort(t *testing.T) {
	ctx := context.Background()
	t.Cleanup(func() { cleanupImportTestRows(t) })

	dump := &model.DBDump{
		Version: dbDumpVersion,
		Channels: []model.Channel{
			{ID: 920401, Name: "sta06-txn-valid-channel", Type: model.ChannelProviderOpenAI, BaseURL: "https://example.com"},
		},
		Settings: []model.Setting{
			{Key: model.SettingKeySyncLLMInterval, Value: "0"}, // 非法, 触发回滚
		},
	}

	_, err := DBImportIncremental(ctx, dump)
	if err == nil {
		t.Fatal("import with invalid setting should fail")
	}

	// 事务回滚: 合法渠道也不应落库。
	var ch model.Channel
	if err := db.GetDB().First(&ch, 920401).Error; err == nil {
		t.Fatal("channel should NOT be inserted after transaction rollback")
	}
}

// TestImportDuplicateAPIKey 验证 dump 内重复 API key 明文被检测并拒绝。
func TestImportDuplicateAPIKey(t *testing.T) {
	ctx := context.Background()
	t.Cleanup(func() { cleanupImportTestRows(t) })

	dump := &model.DBDump{
		Version: dbDumpVersion,
		APIKeys: []model.APIKey{
			{ID: 920501, Name: "key-a", APIKey: "sk-dup-value-sta06", Enabled: true},
			{ID: 920502, Name: "key-b", APIKey: "sk-dup-value-sta06", Enabled: true}, // 重复明文
		},
	}

	_, err := DBImportIncremental(ctx, dump)
	if err == nil {
		t.Fatal("import with duplicate API key value should fail")
	}
	var valErr *DBImportValidationError
	if !errors.As(err, &valErr) {
		t.Fatalf("error should be DBImportValidationError, got %T: %v", err, err)
	}
}

func TestImportSkipsAPIKeyMatchingExistingPlaintext(t *testing.T) {
	ctx := context.Background()
	t.Cleanup(func() { cleanupImportTestRows(t) })
	const value = "sk-import-existing-plaintext-920551"
	sealed, err := seal.Seal(value)
	if err != nil {
		t.Fatalf("seal local key: %v", err)
	}
	local := model.APIKey{ID: 920551, Name: "local-duplicate", APIKey: sealed, Enabled: true}
	if err := db.GetDB().Create(&local).Error; err != nil {
		t.Fatalf("seed local API key: %v", err)
	}

	dump := &model.DBDump{
		Version: dbDumpVersion,
		APIKeys: []model.APIKey{
			{ID: 920552, Name: "import-duplicate", APIKey: " " + value + " ", Enabled: true},
		},
	}
	preview, err := DBImportPreview(ctx, dump)
	if err != nil {
		t.Fatalf("preview same plaintext API key: %v", err)
	}
	if !preview.CanImport || preview.Summary.Skipped["api_keys"] != 1 || preview.Summary.New["api_keys"] != 0 {
		t.Fatalf("unexpected API key preview: %+v", preview)
	}
	result, err := DBImportIncremental(ctx, dump)
	if err != nil {
		t.Fatalf("import same plaintext API key: %v", err)
	}
	if affected, ok := result.RowsAffected["api_keys"]; !ok || affected != 0 {
		t.Fatalf("same plaintext key should be skipped, result=%+v", result)
	}
	var count int64
	if err := db.GetDB().Model(&model.APIKey{}).Where("id IN ?", []int{local.ID, 920552}).Count(&count).Error; err != nil {
		t.Fatalf("count duplicate API keys: %v", err)
	}
	if count != 1 {
		t.Fatalf("expected only the existing key, found %d rows", count)
	}
	got, err := APIKeyGetByAPIKey(value, ctx)
	if err != nil || got.ID != local.ID {
		t.Fatalf("API key cache id = %d, %v, want id %d", got.ID, err, local.ID)
	}
}

func TestImportSerializesAPIKeyCreateByPlaintext(t *testing.T) {
	ctx := context.Background()
	t.Cleanup(func() { cleanupImportTestRows(t) })
	if err := apiKeyRefreshCache(ctx); err != nil {
		t.Fatalf("refresh API key cache: %v", err)
	}
	const value = "sk-import-create-race-plaintext-920561"
	dump := &model.DBDump{
		Version: dbDumpVersion,
		APIKeys: []model.APIKey{
			{ID: 920561, Name: "import-race", APIKey: value, Enabled: true},
		},
	}
	start := make(chan struct{})
	importDone := make(chan error, 1)
	createDone := make(chan error, 1)
	created := model.APIKey{Name: "create-race", APIKey: value, Enabled: true}
	go func() {
		<-start
		_, err := DBImportIncremental(ctx, dump)
		importDone <- err
	}()
	go func() {
		<-start
		createDone <- APIKeyCreate(&created, ctx)
	}()
	close(start)
	importErr, createErr := <-importDone, <-createDone
	t.Cleanup(func() {
		if created.ID > 0 {
			if err := APIKeyDelete(created.ID, ctx); err != nil && !errors.Is(err, ErrAPIKeyNotFound) {
				t.Errorf("delete API key created by race test: %v", err)
			}
		}
	})
	if importErr != nil {
		t.Fatalf("import: %v", importErr)
	}
	if createErr != nil && !errors.Is(createErr, ErrAPIKeyValueExists) {
		t.Fatalf("create error = %v", createErr)
	}

	var rows []model.APIKey
	if err := db.GetDB().Find(&rows).Error; err != nil {
		t.Fatalf("read API keys: %v", err)
	}
	var matches, id int
	for _, row := range rows {
		plain, err := seal.Open(row.APIKey)
		if err != nil {
			t.Fatalf("open API key %d: %v", row.ID, err)
		}
		if plain == value {
			matches++
			id = row.ID
		}
	}
	if matches != 1 {
		t.Fatalf("expected one API key with the shared plaintext, found %d", matches)
	}
	if got, err := APIKeyGetByAPIKey(value, ctx); err != nil || got.ID != id {
		t.Fatalf("API key cache id = %d, %v, want id %d", got.ID, err, id)
	}
}

func TestImportDuplicateGroupItemIDs(t *testing.T) {
	ctx := context.Background()
	t.Cleanup(func() {
		if err := db.GetDB().Where("group_id IN ?", []int{920590, 920591}).Delete(&model.GroupItem{}).Error; err != nil {
			t.Error(err)
		}
		cleanupImportTestRows(t)
	})
	dump := &model.DBDump{
		Version: dbDumpVersion,
		Groups: []model.Group{
			{ID: 920590, Name: "item-duplicate-a"},
			{ID: 920591, Name: "item-duplicate-b"},
			{ID: 920592, Name: "item-duplicate-c"},
		},
		GroupItems: []model.GroupItem{
			{ID: 920593, GroupID: 920590, RefGroupName: "item-duplicate-b"},
			{ID: 920593, GroupID: 920591, RefGroupName: "item-duplicate-a"},
		},
	}
	preview, err := DBImportPreview(ctx, dump)
	if err != nil {
		t.Fatal(err)
	}
	if preview.CanImport || len(preview.Cycles) != 0 || len(preview.InvalidRefs) != 1 ||
		preview.InvalidRefs[0].ID != 920593 || !strings.Contains(preview.InvalidRefs[0].Desc, "重复") {
		t.Fatalf("expected only a duplicate ID error, got %+v", preview)
	}
	var validation *DBImportValidationError
	if _, err := DBImportIncremental(ctx, dump); !errors.As(err, &validation) {
		t.Fatalf("duplicate group item IDs: %v", err)
	}
	var count int64
	if err := db.GetDB().Model(&model.Group{}).Where("id IN ?", []int{920590, 920591, 920592}).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("rejected import created %d groups", count)
	}

	dump.GroupItems[0].ID = 0
	dump.GroupItems[1].ID = 0
	dump.GroupItems[1].RefGroupName = "item-duplicate-c"
	preview, err = DBImportPreview(ctx, dump)
	if err != nil || !preview.CanImport || preview.Summary.New["group_items"] != 2 {
		t.Fatalf("auto-generated IDs should be distinct: %+v, %v", preview, err)
	}
	result, err := DBImportIncremental(ctx, dump)
	if err != nil || result.RowsAffected["group_items"] != 2 {
		t.Fatalf("import with auto-generated IDs: %+v, %v", result, err)
	}
}

func TestImportMixedGroupIDsPreservesManualSelection(t *testing.T) {
	ctx := t.Context()
	t.Cleanup(func() {
		if err := db.GetDB().Where("group_id IN ?", []int{920620, 920621}).Delete(&model.GroupItem{}).Error; err != nil {
			t.Error(err)
		}
		if err := db.GetDB().Where("name = ?", "mixed-target").Delete(&model.Group{}).Error; err != nil {
			t.Error(err)
		}
		cleanupImportTestRows(t)
	})
	dump := &model.DBDump{
		Version: dbDumpVersion,
		Groups: []model.Group{
			{Name: "mixed-target"},
			{ID: 920620, Name: "mixed-auto", Mode: model.GroupModeFailover},
			{ID: 920621, Name: "mixed-manual", Mode: model.GroupModeManual, ActiveItemID: 920622},
		},
		GroupItems: []model.GroupItem{
			{GroupID: 920620, RefGroupName: "mixed-target"},
			{ID: 920622, GroupID: 920621, RefGroupName: "mixed-target"},
		},
	}
	preview, err := DBImportPreview(ctx, dump)
	require.NoError(t, err)
	require.True(t, preview.CanImport)
	require.EqualValues(t, 3, preview.Summary.New["groups"])
	require.EqualValues(t, 2, preview.Summary.New["group_items"])
	result, err := DBImportIncremental(ctx, dump)
	require.NoError(t, err)
	require.EqualValues(t, 3, result.RowsAffected["groups"])
	require.EqualValues(t, 2, result.RowsAffected["group_items"])
	require.Greater(t, mustGroupByName(t, "mixed-target").ID, 920621)
	auto := mustGroupByName(t, "mixed-auto")
	require.Len(t, auto.Items, 1)
	require.Greater(t, auto.Items[0].ID, 920622)
	manual := mustGroupByName(t, "mixed-manual")
	require.Len(t, manual.Items, 1)
	require.Equal(t, 920622, manual.ActiveItemID)
	require.Equal(t, manual.ActiveItemID, manual.Items[0].ID)
	require.Equal(t, manual.ID, manual.Items[0].GroupID)
}

func TestImportRejectsAmbiguousParentIDs(t *testing.T) {
	ctx := t.Context()
	t.Cleanup(func() { cleanupImportTestRows(t) })
	dump := &model.DBDump{
		Channels: []model.Channel{
			{ID: 920630, Name: "duplicate-channel", BaseURL: "https://example.com"},
			{ID: 920630, Name: "other-channel", BaseURL: "https://example.com"},
		},
		ChannelModels: []model.ChannelModel{
			{ID: 920631, ChannelID: 920630, Name: "duplicate-model"},
			{ID: 920631, ChannelID: 920630, Name: "other-model"},
		},
		Groups: []model.Group{
			{ID: 920632, Name: "duplicate-group"},
			{ID: 920633, Name: "duplicate-group"},
			{ID: 920633, Name: "other-group"},
		},
	}
	preview, err := DBImportPreview(ctx, dump)
	require.NoError(t, err)
	require.False(t, preview.CanImport)
	require.Len(t, preview.InvalidRefs, 3)
	for i, table := range []string{"channel_models", "channels", "groups"} {
		require.Equal(t, table, preview.InvalidRefs[i].Table)
		require.Contains(t, preview.InvalidRefs[i].Desc, "重复")
	}
	_, err = DBImportIncremental(ctx, dump)
	var validation *DBImportValidationError
	require.ErrorAs(t, err, &validation)
	require.Equal(t, preview.InvalidRefs, validation.Preview.InvalidRefs)
	var count int64
	require.NoError(t, db.GetDB().Model(&model.Group{}).Where("id IN ?", []int{920632, 920633}).Count(&count).Error)
	require.Zero(t, count)
	require.NoError(t, db.GetDB().Model(&model.Channel{}).Where("id = ?", 920630).Count(&count).Error)
	require.Zero(t, count)
}

func TestImportRejectsDuplicateMembersAfterMerge(t *testing.T) {
	ctx := t.Context()
	_, ids := createChannelForEval(t, "merge-channel", "merge-model")
	target := createRefTestGroup(t, "merge-target", nil)
	t.Cleanup(func() { cleanupGroup(t, target.ID) })
	leaf := model.GroupItem{ChannelModelID: ids[0]}
	group := createRefTestGroup(t, "merge-group", []model.GroupItem{leaf, refTestRefItem(target.Name)})
	t.Cleanup(func() { cleanupGroup(t, group.ID) })
	for _, item := range []model.GroupItem{
		{GroupID: group.ID, ChannelModelID: leaf.ChannelModelID},
		{GroupID: group.ID, RefGroupName: " " + target.Name + " "},
	} {
		dump := &model.DBDump{GroupItems: []model.GroupItem{item}}
		preview, err := DBImportPreview(ctx, dump)
		require.NoError(t, err)
		require.False(t, preview.CanImport)
		require.Len(t, preview.InvalidRefs, 1)
		require.Equal(t, group.ID, preview.InvalidRefs[0].ID)
		require.Contains(t, preview.InvalidRefs[0].Desc, "重复成员")
		_, err = DBImportIncremental(ctx, dump)
		var validation *DBImportValidationError
		require.ErrorAs(t, err, &validation)
		var count int64
		require.NoError(t, db.GetDB().Model(&model.GroupItem{}).Where("group_id = ?", group.ID).Count(&count).Error)
		require.EqualValues(t, 2, count)
		require.Len(t, mustGroupByName(t, group.Name).Items, 2)
	}
}

func TestImportPreviewCountsOnlyAcceptedRows(t *testing.T) {
	ctx := t.Context()
	const ip = "192.0.2.163"
	const name = "preview-count-model"
	hour := time.Date(2026, time.December, 13, 10, 0, 0, 0, time.UTC)
	t.Cleanup(func() {
		if err := db.GetDB().Where("ip = ?", ip).Delete(&model.ClientStat{}).Error; err != nil {
			t.Error(err)
		}
		if err := db.GetDB().Where("model_name = ?", name).Delete(&model.UsageBucket{}).Error; err != nil {
			t.Error(err)
		}
		cleanupImportTestRows(t)
	})
	dump := &model.DBDump{
		Version: dbDumpVersion,
		Channels: []model.Channel{
			{ID: 920640, Name: "preview-count-channel", BaseURL: "https://example.com"},
			{ID: 920641, Name: "preview-count-channel", BaseURL: "https://other.example.com"},
		},
		ChannelModels: []model.ChannelModel{
			{ID: 920642, ChannelID: 920640, Name: name},
			{ID: 920643, ChannelID: 920640, Name: name},
		},
		ClientStats: []model.ClientStat{
			{IP: ip, FirstSeen: hour, LastSeen: hour, RequestCount: 1},
			{IP: ip, FirstSeen: hour, LastSeen: hour, RequestCount: 2},
		},
		UsageBuckets: []model.UsageBucket{
			{ID: 920644, BucketAt: hour, ModelName: name, RequestCount: 3},
			{ID: 920645, BucketAt: hour, ModelName: name, RequestCount: 4},
			{ID: 920644, BucketAt: hour.Add(time.Hour), ModelName: name, RequestCount: 5},
			{ID: 920645, BucketAt: hour.Add(time.Hour), ModelName: name, RequestCount: 6},
		},
	}
	for round := range 2 {
		preview, err := DBImportPreview(ctx, dump)
		require.NoError(t, err)
		require.True(t, preview.CanImport)
		result, err := DBImportIncremental(ctx, dump)
		require.NoError(t, err)
		for table, added := range map[string]int64{"channels": 1, "channel_models": 1, "client_stats": 1, "usage_buckets": 2} {
			total := 2 * added
			if round > 0 {
				added = 0
			}
			require.Equal(t, added, preview.Summary.New[table], table)
			require.Equal(t, total-added, preview.Summary.Skipped[table], table)
			require.Equal(t, added, result.RowsAffected[table], table)
		}
	}
	var stat model.ClientStat
	require.NoError(t, db.GetDB().First(&stat, "ip = ?", ip).Error)
	require.EqualValues(t, 1, stat.RequestCount)
	var buckets []model.UsageBucket
	require.NoError(t, db.GetDB().Where("model_name = ?", name).Order("id").Find(&buckets).Error)
	require.Len(t, buckets, 2)
	require.EqualValues(t, 3, buckets[0].RequestCount)
	require.EqualValues(t, 6, buckets[1].RequestCount)
}

func TestImportRejectsManualGroupActiveItemFromOtherGroup(t *testing.T) {
	ctx := context.Background()
	t.Cleanup(func() { cleanupImportTestRows(t) })
	local := model.Group{ID: 920571, Name: "active-item-local", Mode: model.GroupModeFailover}
	if err := db.GetDB().Create(&local).Error; err != nil {
		t.Fatalf("seed local group: %v", err)
	}
	item := model.GroupItem{ID: 920572, GroupID: local.ID, RefGroupName: "legacy-target", Priority: 1}
	if err := db.GetDB().Create(&item).Error; err != nil {
		t.Fatalf("seed local group item: %v", err)
	}
	dump := &model.DBDump{
		Version: dbDumpVersion,
		Groups: []model.Group{
			{ID: 920573, Name: "active-item-import", Mode: model.GroupModeManual, ActiveItemID: item.ID},
		},
		GroupItems: []model.GroupItem{
			{ID: item.ID, GroupID: 920573, RefGroupName: "active-item-target", Priority: 1},
		},
	}
	_, err := DBImportIncremental(ctx, dump)
	var validation *DBImportValidationError
	if !errors.As(err, &validation) {
		t.Fatalf("import error = %v, want active-item validation failure", err)
	}
	found := false
	for _, invalid := range validation.Preview.InvalidRefs {
		if invalid.Table == "groups" && invalid.ID == 920573 && strings.Contains(invalid.Desc, "生效成员") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("preview should report the invalid active item, got %+v", validation.Preview.InvalidRefs)
	}
	var count int64
	if err := db.GetDB().Model(&model.Group{}).Where("id = ?", 920573).Count(&count).Error; err != nil {
		t.Fatalf("count imported group: %v", err)
	}
	if count != 0 {
		t.Fatalf("invalid manual group should not be inserted, found %d rows", count)
	}
}

func TestImportEmergencyItemOwnership(t *testing.T) {
	ctx := t.Context()
	t.Cleanup(func() { cleanupImportTestRows(t) })
	local := &model.DBDump{
		Groups:     []model.Group{{ID: 920660, Name: "emergency-local"}, {ID: 920661, Name: "emergency-target"}},
		GroupItems: []model.GroupItem{{ID: 920662, GroupID: 920660, RefGroupName: "emergency-target"}},
	}
	_, err := DBImportIncremental(ctx, local)
	require.NoError(t, err)
	dump := &model.DBDump{
		Groups: []model.Group{
			{ID: 920663, Name: "emergency-import", Mode: model.GroupModeFailover},
			{ID: 920664, Name: "emergency-other", Mode: model.GroupModeFailover},
		},
		GroupItems: []model.GroupItem{
			{ID: 920662, GroupID: 920663, RefGroupName: "emergency-local"},
			{ID: 920665, GroupID: 920664, RefGroupName: "emergency-target"},
			{ID: 920666, GroupID: 920663, RefGroupName: "emergency-target"},
		},
	}
	for _, id := range []int{920662, 920665, 920667} {
		dump.Groups[0].RelayConfig.EmergencyItemID = id
		preview, err := DBImportPreview(ctx, dump)
		require.NoError(t, err)
		require.False(t, preview.CanImport)
		require.Len(t, preview.InvalidRefs, 1)
		require.Equal(t, dump.Groups[0].ID, preview.InvalidRefs[0].ID)
		require.Contains(t, preview.InvalidRefs[0].Desc, "紧急兜底")
		_, err = DBImportIncremental(ctx, dump)
		var validation *DBImportValidationError
		require.ErrorAs(t, err, &validation)
		require.Equal(t, preview.InvalidRefs, validation.Preview.InvalidRefs)
	}
	dump.Groups[0].RelayConfig.EmergencyItemID = 920666
	result, err := DBImportIncremental(ctx, dump)
	require.NoError(t, err)
	require.EqualValues(t, 2, result.RowsAffected["groups"])
	group := mustGroupByName(t, dump.Groups[0].Name)
	require.Len(t, group.Items, 1)
	require.Equal(t, 920666, group.RelayConfig.EmergencyItemID)
	require.Equal(t, group.Items[0].ID, group.RelayConfig.EmergencyItemID)
}

func TestImportPublishesChannelAndGroupCachesTogether(t *testing.T) {
	ctx := context.Background()
	t.Cleanup(func() { cleanupImportTestRows(t) })
	dump := &model.DBDump{
		Version: dbDumpVersion,
		Channels: []model.Channel{
			{ID: 920581, Name: "cache-publish-channel", Type: model.ChannelProviderOpenAI, Enabled: true, BaseURL: "https://example.invalid"},
		},
		ChannelModels: []model.ChannelModel{
			{ID: 920582, ChannelID: 920581, Name: "cache-publish-model", Source: model.ChannelModelSourceManual},
		},
		Groups: []model.Group{
			{ID: 920583, Name: "cache-publish-group", Mode: model.GroupModeManual, ActiveItemID: 920584},
		},
		GroupItems: []model.GroupItem{
			{ID: 920584, GroupID: 920583, ChannelModelID: 920582, Priority: 1},
		},
	}
	if _, err := DBImportIncremental(ctx, dump); err != nil {
		t.Fatalf("import: %v", err)
	}
	if _, err := ChannelGetCore(920581); err != nil {
		t.Fatalf("imported channel missing from cache: %v", err)
	}
	if got, err := ChannelModelGet(920582); err != nil || got.ChannelID != 920581 {
		t.Fatalf("imported channel model cache = %+v, %v", got, err)
	}
	group, err := GroupGetByName("cache-publish-group")
	if err != nil {
		t.Fatalf("imported group missing from cache: %v", err)
	}
	if group.ActiveItemID != 920584 || len(group.Items) != 1 || group.Items[0].ChannelModel == nil {
		t.Fatalf("published group snapshot is incomplete: %+v", group)
	}
}

// TestImportRejectsRedactedAPIKey 验证导出脱敏后的 "****" API Key 不会被当作
// 可用密钥导入: 预检应报告 InvalidRef 并返回 DBImportValidationError。
func TestImportRejectsRedactedAPIKey(t *testing.T) {
	ctx := context.Background()
	t.Cleanup(func() { cleanupImportTestRows(t) })

	dump := &model.DBDump{
		Version: dbDumpVersion,
		APIKeys: []model.APIKey{
			{ID: 920511, Name: "redacted-key", APIKey: "****", Enabled: true},
		},
	}

	_, err := DBImportIncremental(ctx, dump)
	if err == nil {
		t.Fatal("import with redacted API key should fail")
	}
	var valErr *DBImportValidationError
	if !errors.As(err, &valErr) {
		t.Fatalf("error should be DBImportValidationError, got %T: %v", err, err)
	}
	found := false
	for _, ref := range valErr.Preview.InvalidRefs {
		if ref.Table == "api_keys" && ref.ID == 920511 {
			found = true
		}
	}
	if !found {
		t.Fatalf("preview should report redacted api_keys row, got %+v", valErr.Preview.InvalidRefs)
	}
}

// TestImportRejectsRedactedChannelCredentials 验证渠道 Key 与多 Key 上的精确 "****"
// 不能导入。代理和自定义头的 "****" 是现行导出打码, 不拒绝整份备份, 也不写回。
func TestImportRejectsRedactedChannelCredentials(t *testing.T) {
	ctx := context.Background()
	t.Cleanup(func() { cleanupImportTestRows(t) })
	mask := "****"
	cases := []model.Channel{
		{ID: 920611, Name: "redacted-key", Type: model.ChannelProviderOpenAI, BaseURL: "https://example.com", Key: mask},
		{ID: 920612, Name: "redacted-keys", Type: model.ChannelProviderOpenAI, BaseURL: "https://example.com", Keys: []model.ChannelKey{{Key: mask}}},
	}
	for _, ch := range cases {
		dump := &model.DBDump{Version: dbDumpVersion, Channels: []model.Channel{ch}}
		_, err := DBImportIncremental(ctx, dump)
		if err == nil {
			t.Fatalf("import of channel %d should fail", ch.ID)
		}
		var valErr *DBImportValidationError
		if !errors.As(err, &valErr) {
			t.Fatalf("channel %d: error should be DBImportValidationError, got %T: %v", ch.ID, err, err)
		}
		found := false
		for _, ref := range valErr.Preview.InvalidRefs {
			if ref.Table == "channels" && ref.ID == ch.ID {
				found = true
			}
		}
		if !found {
			t.Fatalf("channel %d: preview missing invalid ref: %+v", ch.ID, valErr.Preview.InvalidRefs)
		}
		var stored model.Channel
		if err := db.GetDB().First(&stored, ch.ID).Error; err == nil {
			t.Fatalf("channel %d must not be inserted", ch.ID)
		}
	}
}

func TestImportDropsRedactedProxyAndCustomHeader(t *testing.T) {
	ctx := context.Background()
	t.Cleanup(func() { cleanupImportTestRows(t) })
	mask := "****"
	dump := &model.DBDump{
		Version: dbDumpVersion,
		Channels: []model.Channel{{
			ID:           920613,
			Name:         "redacted-proxy",
			Type:         model.ChannelProviderOpenAI,
			BaseURL:      "https://example.com",
			Key:          "sk-real-but-proxy-masked",
			ChannelProxy: &mask,
			CustomHeader: []model.CustomHeader{{HeaderKey: "X-Token", HeaderValue: mask}},
		}},
	}
	if _, err := DBImportIncremental(ctx, dump); err != nil {
		t.Fatalf("redacted proxy must not block key import: %v", err)
	}
	var stored model.Channel
	if err := db.GetDB().First(&stored, 920613).Error; err != nil {
		t.Fatalf("load: %v", err)
	}
	plain, err := seal.Open(stored.Key)
	if err != nil || plain != "sk-real-but-proxy-masked" {
		t.Fatalf("key = %q err=%v", plain, err)
	}
	if stored.ChannelProxy != nil {
		t.Fatalf("redacted proxy must be omitted, got %q", *stored.ChannelProxy)
	}
	if len(stored.CustomHeader) != 0 {
		t.Fatalf("redacted custom header must be omitted, got %+v", stored.CustomHeader)
	}
}

// TestImportSealsCustomHeaderAndAllowsPrivateProxy 验证导入会加密自定义头,
// 且内网 channel_proxy 不走 BaseURL 的出口拒绝。
func TestImportSealsCustomHeaderAndAllowsPrivateProxy(t *testing.T) {
	ctx := context.Background()
	t.Cleanup(func() { cleanupImportTestRows(t) })
	proxy := "http://alice:s3cret@10.2.3.4:7890"
	dump := &model.DBDump{
		Version: dbDumpVersion,
		Channels: []model.Channel{{
			ID:           920621,
			Name:         "import-private-proxy",
			Type:         model.ChannelProviderOpenAI,
			BaseURL:      "https://example.com",
			Key:          "sk-import-header-secret",
			ChannelProxy: &proxy,
			CustomHeader: []model.CustomHeader{{HeaderKey: "X-Token", HeaderValue: "header-import-secret"}},
		}},
	}
	if _, err := DBImportIncremental(ctx, dump); err != nil {
		t.Fatalf("import private proxy: %v", err)
	}
	var stored model.Channel
	if err := db.GetDB().First(&stored, 920621).Error; err != nil {
		t.Fatalf("load: %v", err)
	}
	if !seal.IsSealed(stored.Key) || !seal.IsSealed(stored.CustomHeader[0].HeaderValue) {
		t.Fatalf("key/header not sealed: key=%q header=%q", stored.Key, stored.CustomHeader[0].HeaderValue)
	}
	if stored.ChannelProxy == nil || !seal.IsSealed(*stored.ChannelProxy) {
		t.Fatalf("proxy not sealed: %v", stored.ChannelProxy)
	}
	openedProxy, err := seal.Open(*stored.ChannelProxy)
	if err != nil || openedProxy != proxy {
		t.Fatalf("opened proxy = %q, %v", openedProxy, err)
	}
	openedHeader, err := seal.Open(stored.CustomHeader[0].HeaderValue)
	if err != nil || openedHeader != "header-import-secret" {
		t.Fatalf("opened header = %q, %v", openedHeader, err)
	}
	if stringsContainsCredential(stored) {
		t.Fatal("plaintext credential stored")
	}
}

func stringsContainsCredential(ch model.Channel) bool {
	if ch.Key == "sk-import-header-secret" {
		return true
	}
	if len(ch.CustomHeader) > 0 && ch.CustomHeader[0].HeaderValue == "header-import-secret" {
		return true
	}
	return ch.ChannelProxy != nil && *ch.ChannelProxy == "http://alice:s3cret@10.2.3.4:7890"
}

// TestImportPreviewDryRun 验证预检不写入数据, 仅返回统计与校验结果。
func TestImportPreviewDryRun(t *testing.T) {
	ctx := context.Background()
	t.Cleanup(func() { cleanupImportTestRows(t) })

	dump := &model.DBDump{
		Version: dbDumpVersion,
		Channels: []model.Channel{
			{ID: 920001, Name: "sta06-preview-channel", Type: model.ChannelProviderOpenAI, BaseURL: "https://example.com"},
		},
		ChannelModels: []model.ChannelModel{
			{ID: 920101, ChannelID: 920001, Name: "model-preview"},
		},
	}

	preview, err := DBImportPreview(ctx, dump)
	if err != nil {
		t.Fatalf("DBImportPreview: %v", err)
	}
	if !preview.CanImport {
		t.Fatalf("preview should allow import, issues: %v", preview.SettingsIssues)
	}
	if preview.Summary.New["channels"] != 1 {
		t.Fatalf("preview new channels = %d, want 1", preview.Summary.New["channels"])
	}

	// 预检不应写入任何数据。
	var ch model.Channel
	if err := db.GetDB().First(&ch, 920001).Error; err == nil {
		t.Fatal("preview must not write channel to DB")
	}
}

// TestImportPreviewDetectsIssues 验证预检能检测出无效引用并报告 CanImport=false。
func TestImportPreviewDetectsIssues(t *testing.T) {
	ctx := context.Background()
	t.Cleanup(func() { cleanupImportTestRows(t) })

	dump := &model.DBDump{
		Version: dbDumpVersion,
		ChannelModels: []model.ChannelModel{
			{ID: 920301, ChannelID: 920399, Name: "orphan"}, // 无效引用
		},
	}

	preview, err := DBImportPreview(ctx, dump)
	if err != nil {
		t.Fatalf("DBImportPreview: %v", err)
	}
	if preview.CanImport {
		t.Fatal("preview should report CanImport=false for invalid refs")
	}
	if len(preview.InvalidRefs) == 0 {
		t.Fatal("preview should report invalid references")
	}
}

// TestExportConsistentSnapshot 验证导出在事务内读取所有表, 返回完整数据。
func TestExportConsistentSnapshot(t *testing.T) {
	ctx := context.Background()
	t.Cleanup(func() { cleanupImportTestRows(t) })

	ch := model.Channel{ID: 920001, Name: "sta06-export-channel", Type: model.ChannelProviderOpenAI, BaseURL: "https://example.com"}
	if err := db.GetDB().Create(&ch).Error; err != nil {
		t.Fatalf("seed channel: %v", err)
	}
	cm := model.ChannelModel{ID: 920101, ChannelID: 920001, Name: "model-export"}
	if err := db.GetDB().Create(&cm).Error; err != nil {
		t.Fatalf("seed channel model: %v", err)
	}

	dump, err := DBExportAll(ctx)
	if err != nil {
		t.Fatalf("DBExportAll: %v", err)
	}

	foundCh, foundCM := false, false
	for _, c := range dump.Channels {
		if c.ID == 920001 {
			foundCh = true
		}
	}
	for _, m := range dump.ChannelModels {
		if m.ID == 920101 {
			foundCM = true
		}
	}
	if !foundCh {
		t.Fatal("export must include seeded channel")
	}
	if !foundCM {
		t.Fatal("export must include seeded channel model")
	}
}
