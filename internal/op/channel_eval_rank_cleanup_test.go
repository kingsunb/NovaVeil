package op

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/kingsunb/NovaVeil/internal/db"
	"github.com/kingsunb/NovaVeil/internal/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// rankExistsForChannelModel 报告是否仍有排序条目引用指定渠道模型。
func rankExistsForChannelModel(t *testing.T, channelModelID int) bool {
	t.Helper()
	var count int64
	require.NoError(t, db.GetDB().Model(&model.ModelEvalRank{}).
		Where("channel_model_id = ?", channelModelID).Count(&count).Error)
	return count > 0
}

// TestChannelUpdateDeletingModelCleansEvalRank 验证编辑渠道移除某模型时,
// 引用该模型的评估排序条目被级联删除, 保留的模型排序不受影响。
// 对应用户反馈: 删除模型后点「更新分组」会报模型已删除, 删模型时应当一并清理关联排序。
func TestChannelUpdateDeletingModelCleansEvalRank(t *testing.T) {
	ctx := context.Background()
	ch, cm := createChannelForEval(t, "rk-sync", "rk-keep", "rk-drop")
	keepID, dropID := cm[0], cm[1]
	t.Cleanup(func() { cleanupRanksByChannel(t, ch.ID) })

	require.NoError(t, ModelEvalRankUpsert(ctx, &model.ModelEvalRank{
		ChannelID: ch.ID, ChannelModelID: keepID, ChannelName: ch.Name, ModelName: "rk-keep", Outcome: model.ModelEvalOK, Content: "keep",
	}))
	require.NoError(t, ModelEvalRankUpsert(ctx, &model.ModelEvalRank{
		ChannelID: ch.ID, ChannelModelID: dropID, ChannelName: ch.Name, ModelName: "rk-drop", Outcome: model.ModelEvalOK, Content: "drop",
	}))

	// 编辑渠道仅保留 rk-keep, rk-drop 对应的渠道模型随之删除。
	keepOnly := []model.ChannelModel{{Name: "rk-keep"}}
	_, err := ChannelUpdate(&model.ChannelUpdateRequest{ID: ch.ID, Models: &keepOnly}, ctx)
	require.NoError(t, err)

	assert.False(t, rankExistsForChannelModel(t, dropID), "被移除模型的排序条目应已级联删除")
	assert.True(t, rankExistsForChannelModel(t, keepID), "保留模型的排序条目不应被误删")

	// 模拟前端「更新 auto 分组」: 用当前排序替换分组成员, 不应再因模型已删除而整体中止。
	ranks, err := ModelEvalRankList(ctx)
	require.NoError(t, err)
	g, _, _, err := GroupReplaceItemsByName(ctx, "auto-rk-sync", ranks)
	require.NoError(t, err, "残留排序已清理, 更新分组不应报模型已删除")
	require.NotNil(t, g)
	t.Cleanup(func() { cleanupGroup(t, g.ID) })
	require.Len(t, g.Items, 1, "仅保留的模型应进入分组")
	assert.Equal(t, keepID, g.Items[0].ChannelModelID)
}

func TestChannelUpdateModelsBaselineProtectsConcurrentEdits(t *testing.T) {
	ctx := context.Background()
	ch, ids := createChannelForEval(t, "baseline-channel", "baseline-model")
	group := model.Group{
		Name:  "baseline-group",
		Mode:  model.GroupModeManual,
		Items: []model.GroupItem{{ChannelModelID: ids[0], Priority: 1}},
	}
	require.NoError(t, GroupCreate(&group, ctx))
	t.Cleanup(func() { cleanupGroup(t, group.ID) })
	itemID := group.Items[0].ID
	require.NotZero(t, itemID)
	_, err := GroupActiveItemUpdate(group.ID, &model.GroupActiveItemUpdateRequest{ItemID: &itemID}, ctx)
	require.NoError(t, err)
	require.NoError(t, ModelEvalRankUpsert(ctx, &model.ModelEvalRank{
		ChannelID: ch.ID, ChannelModelID: ids[0], ModelName: ch.Models[0].Name, Outcome: model.ModelEvalOK,
	}))
	t.Cleanup(func() { cleanupRanksByChannel(t, ch.ID) })

	original, err := ChannelGet(ch.ID)
	require.NoError(t, err)
	changed := slices.Clone(original.Models)
	changed[0].ContextWindow = 4096
	changed[0].ToolCall = true
	current, err := ChannelUpdate(&model.ChannelUpdateRequest{ID: ch.ID, Models: &changed}, ctx)
	require.NoError(t, err)

	clearModels := func(baseline []model.ChannelModel) (*model.Channel, error) {
		t.Helper()
		body, err := json.Marshal(map[string]any{
			"id":              ch.ID,
			"name":            "baseline-renamed",
			"sort":            7,
			"models":          []model.ChannelModel{},
			"models_baseline": baseline,
		})
		require.NoError(t, err)
		var req model.ChannelUpdateRequest
		require.NoError(t, json.Unmarshal(body, &req))
		return ChannelUpdate(&req, ctx)
	}
	_, err = clearModels(original.Models)
	require.ErrorContains(t, err, "编辑期间模型列表已变更")
	var stored model.Channel
	require.NoError(t, db.GetDB().Select("id", "name", "sort").Preload("Models").First(&stored, ch.ID).Error)
	require.Equal(t, current.Name, stored.Name)
	require.Equal(t, current.Sort, stored.Sort)
	require.Equal(t, changed, stored.Models)
	cached, err := ChannelGet(ch.ID)
	require.NoError(t, err)
	require.Equal(t, *current, cached)
	var storedGroup model.Group
	require.NoError(t, db.GetDB().Preload("Items").First(&storedGroup, group.ID).Error)
	require.Equal(t, itemID, storedGroup.ActiveItemID)
	require.Len(t, storedGroup.Items, 1)
	require.Equal(t, ids[0], storedGroup.Items[0].ChannelModelID)
	cachedGroup, err := GroupGetByName(group.Name)
	require.NoError(t, err)
	require.Equal(t, itemID, cachedGroup.ActiveItemID)
	require.Len(t, cachedGroup.Items, 1)
	require.Equal(t, ids[0], cachedGroup.Items[0].ChannelModelID)
	require.True(t, rankExistsForChannelModel(t, ids[0]))

	cleared, err := clearModels(current.Models)
	require.NoError(t, err)
	require.Equal(t, "baseline-renamed", cleared.Name)
	require.Equal(t, 7, cleared.Sort)
	require.Empty(t, cleared.Models)
	var count int64
	require.NoError(t, db.GetDB().Model(&model.ChannelModel{}).Where("channel_id = ?", ch.ID).Count(&count).Error)
	require.Zero(t, count)
	cachedGroup, err = GroupGetByName(group.Name)
	require.NoError(t, err)
	require.Zero(t, cachedGroup.ActiveItemID)
	require.Empty(t, cachedGroup.Items)
	require.False(t, rankExistsForChannelModel(t, ids[0]))
}

func TestChannelRemovalClearsOnlyAffectedGroupSelections(t *testing.T) {
	for _, action := range []string{"model", "channel"} {
		t.Run(action, func(t *testing.T) {
			ctx := t.Context()
			ch, removed := createChannelForEval(t, "selection-remove", "removed")
			_, kept := createChannelForEval(t, "selection-keep", "kept")
			makeGroup := func(mode model.GroupMode, emergencyIndex int) model.Group {
				t.Helper()
				group := model.Group{Name: "selection-" + string(mode), Mode: mode, Items: []model.GroupItem{
					{ChannelModelID: removed[0], Priority: 1},
					{ChannelModelID: kept[0], Priority: 2},
				}}
				require.NoError(t, GroupCreate(&group, ctx))
				t.Cleanup(func() { cleanupGroup(t, group.ID) })
				config := group.RelayConfig
				config.EmergencyItemID = group.Items[emergencyIndex].ID
				config.MemberMaxAttempts = 4
				saved, err := GroupUpdate(&model.GroupUpdateRequest{ID: group.ID, RelayConfig: &config}, ctx)
				require.NoError(t, err)
				require.Equal(t, config, saved.RelayConfig)
				return *saved
			}
			manual := makeGroup(model.GroupModeManual, 1)
			require.Equal(t, manual.Items[0].ID, manual.ActiveItemID)
			failover := makeGroup(model.GroupModeFailover, 0)
			if action == "channel" {
				require.NoError(t, ChannelDel(ch.ID, ctx))
			} else {
				empty := []model.ChannelModel{}
				_, err := ChannelUpdate(&model.ChannelUpdateRequest{ID: ch.ID, Models: &empty}, ctx)
				require.NoError(t, err)
			}
			failover.RelayConfig.EmergencyItemID = 0
			for _, group := range []model.Group{manual, failover} {
				var stored model.Group
				require.NoError(t, db.GetDB().Preload("Items").First(&stored, group.ID).Error)
				for _, got := range []model.Group{stored, mustGroupByName(t, group.Name)} {
					require.Len(t, got.Items, 1)
					require.Equal(t, kept[0], got.Items[0].ChannelModelID)
					require.Zero(t, got.ActiveItemID)
					require.Equal(t, group.RelayConfig, got.RelayConfig)
				}
			}
		})
	}
}

func TestChannelRemovalRollsBackOnGroupReadFailure(t *testing.T) {
	ctx := t.Context()
	ch, ids := createChannelForEval(t, "snapshot-rollback", "selected")
	group := model.Group{
		Name:  "snapshot-rollback-group",
		Mode:  model.GroupModeManual,
		Items: []model.GroupItem{{ChannelModelID: ids[0]}},
	}
	require.NoError(t, GroupCreate(&group, ctx))
	t.Cleanup(func() { cleanupGroup(t, group.ID) })
	itemID := group.Items[0].ID
	config := group.RelayConfig
	config.EmergencyItemID = itemID
	_, err := GroupUpdate(&model.GroupUpdateRequest{ID: group.ID, RelayConfig: &config}, ctx)
	require.NoError(t, err)

	const callback = "test_fail_group_snapshot"
	queries := db.GetDB().Callback().Query()
	require.NoError(t, queries.Before("gorm:query").Register(callback, func(tx *gorm.DB) {
		if tx.Statement.Context == ctx && tx.Statement.Schema != nil && tx.Statement.Schema.Table == "groups" && len(tx.Statement.Selects) == 0 {
			tx.Error = errInjectedDBFailure
		}
	}))
	t.Cleanup(func() { require.NoError(t, queries.Remove(callback)) })

	empty := []model.ChannelModel{}
	_, err = ChannelUpdate(&model.ChannelUpdateRequest{ID: ch.ID, Models: &empty}, ctx)
	require.ErrorIs(t, err, errInjectedDBFailure)
	require.ErrorIs(t, ChannelDel(ch.ID, ctx), errInjectedDBFailure)

	var stored model.Group
	require.NoError(t, db.GetDB().Preload("Items").First(&stored, group.ID).Error)
	require.Equal(t, itemID, stored.ActiveItemID)
	require.Equal(t, itemID, stored.RelayConfig.EmergencyItemID)
	require.Len(t, stored.Items, 1)
	require.Equal(t, itemID, stored.Items[0].ID)
	require.NoError(t, db.GetDB().First(&model.Channel{}, ch.ID).Error)
	require.NoError(t, db.GetDB().First(&model.ChannelModel{}, ids[0]).Error)
	cached, err := GroupGetByName(group.Name)
	require.NoError(t, err)
	require.Equal(t, itemID, cached.ActiveItemID)
	require.Equal(t, itemID, cached.RelayConfig.EmergencyItemID)
	require.Len(t, cached.Items, 1)
	require.NotNil(t, cached.Items[0].ChannelModel)
	require.Equal(t, ids[0], cached.Items[0].ChannelModel.ID)
}

// TestChannelDelCleansEvalRanks 验证删除整条渠道时, 该渠道全部模型的评估排序条目被级联删除,
// 后续「更新 auto 分组」不会因引用已删模型而报错。
func TestChannelDelCleansEvalRanks(t *testing.T) {
	ctx := context.Background()
	ch, cm := createChannelForEval(t, "rk-del", "rk-del-model")
	t.Cleanup(func() { cleanupRanksByChannel(t, ch.ID) })

	require.NoError(t, ModelEvalRankUpsert(ctx, &model.ModelEvalRank{
		ChannelID: ch.ID, ChannelModelID: cm[0], ChannelName: ch.Name, ModelName: "rk-del-model", Outcome: model.ModelEvalOK, Content: "c",
	}))
	require.True(t, rankExistsForChannelModel(t, cm[0]), "前置: 排序条目应已写入")

	require.NoError(t, ChannelDel(ch.ID, ctx))

	assert.False(t, rankExistsForChannelModel(t, cm[0]), "渠道删除后其排序条目应已级联删除")

	ranks, err := ModelEvalRankList(ctx)
	require.NoError(t, err)
	for _, r := range ranks {
		assert.NotEqual(t, ch.ID, r.ChannelID, "已删渠道的排序不应再出现在列表")
	}
	// 用当前排序更新分组: 残留排序已级联清理, 不应再因引用已删模型报错
	// (排序为空时返回 ErrGroupReplaceNoRankable 属预期, 其余错误均不应出现)。
	if _, _, _, err := GroupReplaceItemsByName(ctx, "auto-rk-del", ranks); err != nil {
		assert.ErrorIs(t, err, ErrGroupReplaceNoRankable, "残留排序已清理, 不应报其它错误")
	}
}

// TestDeleteEvalRanksByChannelModelsNoopOnEmpty 验证空入参直接返回, 不产生误删。
func TestDeleteEvalRanksByChannelModelsNoopOnEmpty(t *testing.T) {
	require.NoError(t, deleteEvalRanksByChannelModels(db.GetDB(), nil))
	require.NoError(t, deleteEvalRanksByChannelModels(db.GetDB(), []int{}))
}

// TestDeleteEvalRanksByIDsNoopOnEmpty 验证按主键删除的空集合(nil/空切片)幂等返回, 不误删。
// 对齐 design 接口 2 与 tasks 5.4。
func TestDeleteEvalRanksByIDsNoopOnEmpty(t *testing.T) {
	require.NoError(t, deleteEvalRanksByIDs(db.GetDB(), nil))
	require.NoError(t, deleteEvalRanksByIDs(db.GetDB(), []int64{}))
}

// TestDeleteEvalRanksByIDsDeletesOnlyTarget 验证按主键仅删除指定排序行, 不误删其它行。
// 对齐 design 接口 2 与 tasks 5.4。
func TestDeleteEvalRanksByIDsDeletesOnlyTarget(t *testing.T) {
	ch1, _ := createChannelForEval(t, "rk-ids-a", "rk-ids-a-model")
	ch2, _ := createChannelForEval(t, "rk-ids-b", "rk-ids-b-model")

	keep := &model.ModelEvalRank{ChannelID: ch1.ID, ChannelModelID: 900001, ChannelName: ch1.Name, ModelName: "rk-ids-keep", Outcome: model.ModelEvalOK, Position: 0}
	drop := &model.ModelEvalRank{ChannelID: ch2.ID, ChannelModelID: 900002, ChannelName: ch2.Name, ModelName: "rk-ids-drop", Outcome: model.ModelEvalOK, Position: 1}
	require.NoError(t, db.GetDB().Create(keep).Error)
	require.NoError(t, db.GetDB().Create(drop).Error)
	t.Cleanup(func() { cleanupRanksByChannel(t, ch1.ID, ch2.ID) })

	require.NoError(t, deleteEvalRanksByIDs(db.GetDB(), []int64{drop.ID}))

	var dropCount int64
	require.NoError(t, db.GetDB().Model(&model.ModelEvalRank{}).Where("id = ?", drop.ID).Count(&dropCount).Error)
	assert.Zero(t, dropCount, "指定主键的排序行应被删除")

	var keepCount int64
	require.NoError(t, db.GetDB().Model(&model.ModelEvalRank{}).Where("id = ?", keep.ID).Count(&keepCount).Error)
	assert.Equal(t, int64(1), keepCount, "未指定主键的排序行不应被误删")
}
