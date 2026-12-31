package op

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/log"
	"github.com/kingsunb/NovaVeil/internal/db"
	"github.com/kingsunb/NovaVeil/internal/model"
	"github.com/kingsunb/NovaVeil/internal/seal"
	"github.com/kingsunb/NovaVeil/internal/utils/cache"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var ErrChannelModelsConflict = errors.New("编辑期间模型列表已变更，请重新打开渠道核对后再保存")

var (
	channelCache        = cache.New[int, model.Channel](16)      // 渠道配置的进程内副本。
	channelModelCache   = cache.New[int, model.ChannelModel](16) // 渠道模型的进程内副本。
	channelCacheWriteMu sync.Mutex                               // 渠道缓存写串行锁。
)

// ChannelList 返回缓存中的全部渠道及其模型。
func ChannelList() []model.Channel {
	channels := make([]model.Channel, 0, channelCache.Len())
	for _, channel := range channelCache.GetAll() {
		channels = append(channels, channelSnapshot(channel))
	}
	return channels
}

// ChannelCreate 创建渠道及其模型并写入缓存。
func ChannelCreate(channel *model.Channel, ctx context.Context) error {
	if channel == nil {
		return fmt.Errorf("缺少渠道数据")
	}
	channelCacheWriteMu.Lock()
	defer channelCacheWriteMu.Unlock()
	channel.ID = 0
	// 用户/API 创建的渠道一律视为自定义渠道: 免费分类与内置标记只能由代码内置的数据源维护。
	channel.IsFree = false
	channel.Builtin = false
	channel.OpencodeCompat = false
	channel.Keyed = false
	keys, err := normalizeChannelKeys(channel.Keys)
	if err != nil {
		return err
	}
	channel.Keys = keys
	channel.Tags = normalizeChannelTags(channel.Tags)
	if channel.Type != model.ChannelProviderCustom {
		if err := validateChannelBaseURL(channel.BaseURL); err != nil {
			return err
		}
	}
	for i := range channel.Models {
		channel.Models[i].ID = 0
		channel.Models[i].ChannelID = 0
		channel.Models[i].Name = strings.TrimSpace(channel.Models[i].Name)
		if channel.Models[i].Source == "" {
			channel.Models[i].Source = model.ChannelModelSourceManual
		}
		protocol, protocolErr := model.CanonicalUpstreamProtocol(channel.Models[i].UpstreamProtocol)
		if protocolErr != nil {
			return protocolErr
		}
		channel.Models[i].UpstreamProtocol = protocol
		if channel.Models[i].Name == "" {
			return fmt.Errorf("渠道模型名称不能为空")
		}
	}
	dbChannel, err := sealChannelForDB(*channel)
	if err != nil {
		return err
	}
	if err := db.GetDB().WithContext(ctx).Create(&dbChannel).Error; err != nil {
		return err
	}
	// 写库完成后把自增主键写回明文请求体; 缓存保持明文供进程内转发与返回使用。
	channel.ID = dbChannel.ID
	channelCache.Set(channel.ID, cacheableChannel(*channel))
	for _, channelModel := range channel.Models {
		channelModelCache.Set(channelModel.ID, channelModel)
	}
	return nil
}

// splitImportBlocks 把导出文本按空行切分为块, 每块是去除了首尾空白的非空行集合。
// 连续的非空行属于同一块, 仅空白的行作为块分隔, 首尾的空行被忽略。
func splitImportBlocks(text string) [][]string {
	var blocks [][]string
	var current []string
	for _, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			if len(current) > 0 {
				blocks = append(blocks, current)
				current = nil
			}
			continue
		}
		current = append(current, line)
	}
	if len(current) > 0 {
		blocks = append(blocks, current)
	}
	return blocks
}

// ChannelImportFromText 解析导出格式文本并批量创建渠道。
// 导出格式: 每个渠道一段(首行 "# 渠道名", 其次上游地址, 之后每行一把密钥), 渠道间空行分隔。
// 逐渠道创建, 单条失败(如名称已存在的唯一约束冲突)记录原因并继续后续渠道,
// 不因个别渠道失败而中断整批导入。
func ChannelImportFromText(ctx context.Context, text string) (success, failed int, errors []string) {
	errors = make([]string, 0)
	for _, block := range splitImportBlocks(text) {
		// 首行须以 "#" 起头作为渠道名, 次行为上游地址, 其余每行一把密钥。
		name := ""
		if strings.HasPrefix(block[0], "#") {
			name = strings.TrimSpace(strings.TrimPrefix(block[0], "#"))
		}
		if name == "" || len(block) < 2 {
			failed++
			label := name
			if label == "" {
				label = block[0]
			}
			errors = append(errors, fmt.Sprintf("%s: 格式不正确，缺少渠道名或上游地址", label))
			continue
		}
		baseURL := block[1]
		keys := make([]model.ChannelKey, 0, len(block)-2)
		maskedKey := false
		for _, keyLine := range block[2:] {
			if keyLine == "" {
				continue
			}
			// 现行文本导出写的是明文 Key。含 **** 的行只可能来自旧文件或手改,
			// 不能当作上游凭据导入。
			if strings.Contains(keyLine, "****") {
				maskedKey = true
				break
			}
			keys = append(keys, model.ChannelKey{Key: keyLine})
		}
		if maskedKey {
			failed++
			errors = append(errors, fmt.Sprintf("%s: 文本密钥已脱敏(含 ****)，无法作为上游凭据导入，请使用未脱敏的完整密钥重新导出或手动填写", name))
			continue
		}
		channel := model.Channel{
			Name:    name,
			Type:    model.ChannelProviderOpenAI,
			Enabled: true,
			BaseURL: baseURL,
			Keys:    keys,
			Sort:    0,
		}
		if err := ChannelCreate(&channel, ctx); err != nil {
			failed++
			errors = append(errors, fmt.Sprintf("%s: %s", name, err.Error()))
			continue
		}
		success++
	}
	return success, failed, errors
}

// ChannelUpdate 更新渠道配置和模型行，并删除不再提供的模型。
func ChannelUpdate(req *model.ChannelUpdateRequest, ctx context.Context) (*model.Channel, error) {
	return channelUpdate(req, nil, "", ctx)
}

// ResolveChannelFetchCredentials 仅为原拉取目标回填凭据。
func ResolveChannelFetchCredentials(draft model.Channel) (model.Channel, error) {
	draft.Key = draft.PrimaryKey()
	if err := rejectRedactedCredential("渠道密钥", draft.Key); err != nil {
		return model.Channel{}, err
	}
	if err := rejectRedactedCredential("渠道代理", fetchProxyAddress(draft)); err != nil {
		return model.Channel{}, err
	}
	maskedHeaders := slices.ContainsFunc(draft.CustomHeader, func(header model.CustomHeader) bool {
		return header.HeaderValue == model.RedactedSecret
	})
	var stored model.Channel
	if draft.ID != 0 && (draft.Key == "" || maskedHeaders) {
		var err error
		stored, err = ChannelGetCore(draft.ID)
		if err != nil {
			return model.Channel{}, err
		}
		reuseKey := draft.Key == "" && stored.PrimaryKey() != ""
		if (reuseKey || maskedHeaders) &&
			(strings.TrimSpace(draft.BaseURL) != strings.TrimSpace(stored.BaseURL) || draft.Type != stored.Type ||
				draft.Proxy != stored.Proxy || fetchProxyAddress(draft) != fetchProxyAddress(stored)) {
			return model.Channel{}, fmt.Errorf("上游地址、类型或代理配置已变更，请重新填写密钥和已脱敏的自定义请求头")
		}
		if reuseKey {
			draft.Key = stored.PrimaryKey()
			if err := rejectRedactedCredential("渠道密钥", draft.Key); err != nil {
				return model.Channel{}, err
			}
		}
	}
	if maskedHeaders {
		headers, err := restoreRedactedCustomHeaders(draft.CustomHeader, stored.CustomHeader)
		if err != nil {
			return model.Channel{}, err
		}
		draft.CustomHeader = headers
	}
	return draft, nil
}

func fetchProxyAddress(channel model.Channel) string {
	if channel.ChannelProxy == nil {
		return ""
	}
	return strings.TrimSpace(*channel.ChannelProxy)
}

// 用线上明文回填自定义头打码值。
func restoreRedactedCustomHeaders(incoming, existing []model.CustomHeader) ([]model.CustomHeader, error) {
	oldValues := make(map[string]string, len(existing))
	for _, header := range existing {
		if header.HeaderValue != "" {
			oldValues[strings.ToLower(header.HeaderKey)] = header.HeaderValue
		}
	}
	restored := make([]model.CustomHeader, 0, len(incoming))
	for _, header := range incoming {
		if header.HeaderValue == model.RedactedSecret {
			value, ok := oldValues[strings.ToLower(header.HeaderKey)]
			if !ok || value == model.RedactedSecret {
				return nil, fmt.Errorf("自定义请求头 %s 已脱敏且无原值可恢复", header.HeaderKey)
			}
			header.HeaderValue = value
		}
		restored = append(restored, header)
	}
	return restored, nil
}

// ModelFilterGet 兼容缺少过滤设置的旧库。
func ModelFilterGet() (string, error) {
	filter, err := SettingGetString(model.SettingKeyModelFilter)
	if errors.Is(err, errSettingNotFound) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("读取全局模型过滤规则失败: %w", err)
	}
	return filter, nil
}

// ChannelSyncModels 仅在拉取基线未变时写入。
func ChannelSyncModels(ctx context.Context, before model.Channel, models []model.ChannelModel, globalFilter string) error {
	req := &model.ChannelUpdateRequest{ID: before.ID, Models: &models}
	_, err := channelUpdate(req, &before, globalFilter, ctx)
	return err
}

func channelUpdate(req *model.ChannelUpdateRequest, before *model.Channel, globalFilter string, ctx context.Context) (*model.Channel, error) {
	channelCacheWriteMu.Lock()
	defer channelCacheWriteMu.Unlock()
	existingChannel, ok := channelCache.Get(req.ID)
	if !ok {
		return nil, fmt.Errorf("渠道不存在，请刷新页面后重试")
	}
	if before != nil && (!existingChannel.Enabled || !existingChannel.AutoSync ||
		!reflect.DeepEqual(existingChannel, cacheableChannel(*before))) {
		return nil, fmt.Errorf("拉取期间渠道配置已变更，已放弃本次模型同步")
	}

	// 内置渠道由 internal/builtin 的固定清单维护，身份字段（名称/上游类型/Base URL）
	// 不允许通过更新接口修改，否则改名后下次启动会按原名称重复补建出第二条内置渠道
	//（H-07，审计 2026-09-19 发现）。Key、Header、启停、模型等个性化字段仍可修改。
	if existingChannel.Builtin {
		if req.Name != nil && *req.Name != existingChannel.Name {
			return nil, fmt.Errorf("内置渠道不可修改名称")
		}
		if req.Type != nil && *req.Type != existingChannel.Type {
			return nil, fmt.Errorf("内置渠道不可修改上游类型")
		}
		if req.BaseURL != nil && *req.BaseURL != existingChannel.BaseURL {
			return nil, fmt.Errorf("内置渠道不可修改 Base URL")
		}
	}

	var selectFields []string
	updates := model.Channel{ID: req.ID}
	baseURLChanged := req.BaseURL != nil && *req.BaseURL != existingChannel.BaseURL
	var sortUpdateVal *int
	if req.Name != nil {
		selectFields = append(selectFields, "name")
		updates.Name = *req.Name
	}
	if req.Type != nil {
		selectFields = append(selectFields, "type")
		updates.Type = *req.Type
	}
	if req.Enabled != nil {
		selectFields = append(selectFields, "enabled")
		updates.Enabled = *req.Enabled
	}
	if req.BaseURL != nil {
		channelType := existingChannel.Type
		if req.Type != nil {
			channelType = *req.Type
		}
		if channelType != model.ChannelProviderCustom {
			if err := validateChannelBaseURL(*req.BaseURL); err != nil {
				return nil, err
			}
		}
		selectFields = append(selectFields, "base_url")
		updates.BaseURL = *req.BaseURL
	} else if req.Type != nil && *req.Type != model.ChannelProviderCustom && existingChannel.Type == model.ChannelProviderCustom {
		// custom 创建时不校验地址。只改类型、不带新地址时必须复查库里的 BaseURL,
		// 否则内网地址会在改成 openai 之后被同步和测试直接打出去。
		if err := validateChannelBaseURL(existingChannel.BaseURL); err != nil {
			return nil, fmt.Errorf("切换上游类型后原地址不可用: %w", err)
		}
	}
	if req.Key != nil {
		if err := rejectRedactedCredential("渠道密钥", *req.Key); err != nil {
			return nil, err
		}
		selectFields = append(selectFields, "key")
		updates.Key = *req.Key
	}
	if req.FixedReply != nil {
		selectFields = append(selectFields, "fixed_reply")
		updates.FixedReply = *req.FixedReply
	}
	// 多 Key 集合按整体替换。管理列表不回传明文，因此 id+空 key 表示保留该 ID 对应的旧 secret；
	// 新增或更换 secret 时必须提交非空 key。完成 secret 恢复后再统一归一化与唯一性校验。
	if req.Keys != nil {
		oldByID := make(map[string]string, len(existingChannel.Keys))
		for _, key := range existingChannel.Keys {
			if key.ID != "" && key.Key != "" {
				oldByID[key.ID] = key.Key
			}
		}
		restored := make([]model.ChannelKey, 0, len(*req.Keys))
		for _, key := range *req.Keys {
			key.Key = strings.TrimSpace(key.Key)
			if err := rejectRedactedCredential("渠道密钥", key.Key); err != nil {
				return nil, err
			}
			if key.Key == "" && key.ID != "" {
				key.Key = oldByID[key.ID]
			}
			if key.Key == "" {
				return nil, fmt.Errorf("新增密钥缺少密钥明文，请填写或删除对应行")
			}
			// id 与密文的一致性校验防御过期页面/非正常提交: 前端已在输入新明文时省略 id。
			if key.ID != "" && stableChannelKeyID(key.Key) != key.ID {
				return nil, fmt.Errorf("密钥标识与密钥明文不匹配，请刷新页面后重试")
			}
			restored = append(restored, key)
		}
		keys, err := normalizeChannelKeys(restored)
		if err != nil {
			return nil, err
		}
		selectFields = append(selectFields, "keys")
		updates.Keys = keys
	}
	if req.Proxy != nil {
		selectFields = append(selectFields, "proxy")
		updates.Proxy = *req.Proxy
	}
	if req.AutoSync != nil {
		selectFields = append(selectFields, "auto_sync")
		updates.AutoSync = *req.AutoSync
	}
	if req.AutoProbe != nil {
		selectFields = append(selectFields, "auto_probe")
		updates.AutoProbe = *req.AutoProbe
	}
	if req.CustomHeader != nil {
		selectFields = append(selectFields, "custom_header")
		restored, err := restoreRedactedCustomHeaders(*req.CustomHeader, existingChannel.CustomHeader)
		if err != nil {
			return nil, err
		}
		updates.CustomHeader = restored
	}
	if req.ChannelProxy != nil {
		if err := rejectRedactedCredential("渠道代理", *req.ChannelProxy); err != nil {
			return nil, err
		}
		selectFields = append(selectFields, "channel_proxy")
		updates.ChannelProxy = req.ChannelProxy
	}
	if req.ParamOverride != nil {
		selectFields = append(selectFields, "param_override")
		updates.ParamOverride = req.ParamOverride
	}
	if req.MatchRegex != nil {
		selectFields = append(selectFields, "match_regex")
		updates.MatchRegex = req.MatchRegex
	}
	// 按模型限制配置整体替换; 传空对象表示清除全部。
	if req.ModelLimits != nil {
		selectFields = append(selectFields, "model_limits")
		updates.ModelLimits = *req.ModelLimits
	}
	// 标签集合按整体替换; 归一化去除空白与重复, 传空数组表示清除全部。
	if req.Tags != nil {
		selectFields = append(selectFields, "tags")
		updates.Tags = normalizeChannelTags(*req.Tags)
	}
	// 优先级允许重复、零值与负值; 用 map 更新(而非 struct Select)可靠写入任意
	// int 值(含 0), 避免 GORM struct Updates 零值跳过的历史坑(BUG-004)。
	if req.Sort != nil {
		sortUpdateVal = req.Sort
	}
	// 限速与并发上限: nil 不覆盖, 负值归零(0 即不限制)。
	if req.RateLimitRPM != nil {
		rateLimitRPM := *req.RateLimitRPM
		if rateLimitRPM < 0 {
			rateLimitRPM = 0
		}
		selectFields = append(selectFields, "rate_limit_rpm")
		updates.RateLimitRPM = rateLimitRPM
	}
	if req.MaxConcurrent != nil {
		maxConcurrent := *req.MaxConcurrent
		if maxConcurrent < 0 {
			maxConcurrent = 0
		}
		selectFields = append(selectFields, "max_concurrent")
		updates.MaxConcurrent = maxConcurrent
	}
	if req.PassThroughBodyEnabled != nil {
		selectFields = append(selectFields, "pass_through_body_enabled")
		updates.PassThroughBodyEnabled = *req.PassThroughBodyEnabled
	}

	// 敏感字段在写入前落为密文: 进程内存缓存与返回继续使用明文。
	if updates.Key != "" {
		sealedKey, sealErr := seal.Seal(updates.Key)
		if sealErr != nil {
			return nil, fmt.Errorf("加密渠道密钥失败: %w", sealErr)
		}
		updates.Key = sealedKey
	}
	if len(updates.Keys) > 0 {
		for i := range updates.Keys {
			if updates.Keys[i].Key == "" {
				continue
			}
			sealedKey, sealErr := seal.Seal(updates.Keys[i].Key)
			if sealErr != nil {
				return nil, fmt.Errorf("加密渠道密钥失败: %w", sealErr)
			}
			updates.Keys[i].Key = sealedKey
		}
	}
	if updates.ChannelProxy != nil && *updates.ChannelProxy != "" {
		sealedProxy, sealErr := seal.Seal(*updates.ChannelProxy)
		if sealErr != nil {
			return nil, fmt.Errorf("加密渠道代理凭据失败: %w", sealErr)
		}
		updates.ChannelProxy = &sealedProxy
	}
	if req.CustomHeader != nil {
		sealedHeaders, sealErr := sealCustomHeaders(updates.CustomHeader)
		if sealErr != nil {
			return nil, sealErr
		}
		updates.CustomHeader = sealedHeaders
	}

	// 请求未携带任何可更新字段时显式报错而非静默成功: 该形态历史上会直接返回
	// 200 且不写任何列, 前端 toast「已保存」但读回旧值, 排查成本极高。当前前端
	// 全量编辑器、行内优先级与模型同步任务都不会发出空更新, 此守卫为异常客户端
	// 与未来回归兜底。
	if len(selectFields) == 0 && sortUpdateVal == nil && req.Models == nil {
		return nil, fmt.Errorf("请求未包含任何需要更新的字段")
	}

	if req.Models != nil {
		groupTopologyWriteMu.Lock()
		defer groupTopologyWriteMu.Unlock()
	}
	if baseURLChanged || req.Models != nil {
		tokenDensityMu.Lock()
		defer tokenDensityMu.Unlock()
	}

	var currentModels []model.ChannelModel
	var groups []model.Group
	var channel model.Channel
	err := db.GetDB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if before != nil {
			var setting model.Setting
			err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
				Where(&model.Setting{Key: model.SettingKeyModelFilter}).First(&setting).Error
			if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
				return fmt.Errorf("读取全局模型过滤规则失败: %w", err)
			}
			if setting.Value != globalFilter {
				return fmt.Errorf("拉取期间全局模型过滤规则已变更，已放弃本次模型同步")
			}
		}
		if len(selectFields) > 0 {
			if err := tx.Model(&model.Channel{}).Where("id = ?", req.ID).Select(selectFields).Updates(&updates).Error; err != nil {
				return fmt.Errorf("更新渠道失败: %w", err)
			}
		}
		// Base URL 变更后旧密度失效。
		if baseURLChanged {
			if err := tx.Where("channel_id = ?", req.ID).Delete(&model.TokenDensity{}).Error; err != nil {
				return fmt.Errorf("重置渠道密度失败: %w", err)
			}
		}
		// 启用状态变化即接管渠道, 清标记。
		if req.Enabled != nil && *req.Enabled != existingChannel.Enabled {
			if err := tx.Model(&model.Channel{}).Where("id = ?", req.ID).Update("auto_disabled_until", nil).Error; err != nil {
				return fmt.Errorf("清除渠道自动停用标记失败: %w", err)
			}
		}
		if sortUpdateVal != nil {
			// map 更新可靠写入任意 int(含 0 与负值), 不受 GORM struct 零值跳过影响。
			if err := tx.Model(&model.Channel{}).Where("id = ?", req.ID).Update("sort", *sortUpdateVal).Error; err != nil {
				return fmt.Errorf("更新优先级失败: %w", err)
			}
		}
		if req.Models != nil {
			if err := syncChannelModels(tx, req.ID, *req.Models, before, req.ModelsBaseline); err != nil {
				return err
			}
			if err := tx.Where("channel_id = ?", req.ID).Find(&currentModels).Error; err != nil {
				return fmt.Errorf("加载渠道模型失败: %w", err)
			}
			var err error
			groups, err = readGroupSnapshot(tx)
			if err != nil {
				return err
			}
		}
		if err := tx.First(&channel, req.ID).Error; err != nil {
			return fmt.Errorf("加载更新后的渠道失败: %w", err)
		}
		return openChannelForCache(&channel)
	})
	if err != nil {
		return nil, err
	}
	if baseURLChanged {
		invalidateChannelTokenDensity(req.ID)
	} else if req.Models != nil {
		invalidateMissingModelTokenDensity(req.ID, currentModels)
	}
	channelCache.Set(channel.ID, cacheableChannel(channel))
	if req.Models != nil {
		currentModelsByID := make(map[int]model.ChannelModel, len(currentModels))
		for _, currentModel := range currentModels {
			currentModelsByID[currentModel.ID] = currentModel
		}

		// 仅增删发生变化的缓存项。
		for _, cachedModel := range channelModelCache.GetAll() {
			if cachedModel.ChannelID != req.ID {
				continue
			}
			currentModel, exists := currentModelsByID[cachedModel.ID]
			if !exists {
				channelModelCache.Del(cachedModel.ID)
				continue
			}
			channelModelCache.Set(currentModel.ID, currentModel)
			delete(currentModelsByID, cachedModel.ID)
		}
		for _, addedModel := range currentModelsByID {
			channelModelCache.Set(addedModel.ID, addedModel)
		}

		publishGroupCache(groups)
	}
	snapshot := channelSnapshot(channel)
	return &snapshot, nil
}

// ChannelEnabled 更新渠道启用状态; 人工启停清除自动停用标记。
func ChannelEnabled(id int, enabled bool, ctx context.Context) error {
	channelCacheWriteMu.Lock()
	defer channelCacheWriteMu.Unlock()
	if _, ok := channelCache.Get(id); !ok {
		return fmt.Errorf("渠道不存在，请刷新页面后重试")
	}
	var channel model.Channel
	err := db.GetDB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&model.Channel{}).Where("id = ?", id).
			Updates(map[string]any{"enabled": enabled, "auto_disabled_until": nil}).Error; err != nil {
			return err
		}
		return tx.First(&channel, id).Error
	})
	if err != nil {
		return err
	}
	if err := openChannelForCache(&channel); err != nil {
		return err
	}
	channelCache.Set(id, cacheableChannel(channel))
	return nil
}

// ChannelAutoDisable 把渠道停用至下一个 UTC 零点。
func ChannelAutoDisable(id int, ctx context.Context) error {
	channelCacheWriteMu.Lock()
	defer channelCacheWriteMu.Unlock()
	if _, ok := channelCache.Get(id); !ok {
		return fmt.Errorf("渠道不存在，请刷新页面后重试")
	}
	until := nextUTCZero(time.Now())
	var channel model.Channel
	err := db.GetDB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&model.Channel{}).Where("id = ?", id).
			Updates(map[string]any{"enabled": false, "auto_disabled_until": until}).Error; err != nil {
			return err
		}
		return tx.First(&channel, id).Error
	})
	if err != nil {
		return err
	}
	if err := openChannelForCache(&channel); err != nil {
		return err
	}
	channelCache.Set(id, cacheableChannel(channel))
	return nil
}

// ChannelAutoEnableExpired 恢复已到期的自动停用渠道, 返回恢复条数。
func ChannelAutoEnableExpired(ctx context.Context) (int, error) {
	channelCacheWriteMu.Lock()
	defer channelCacheWriteMu.Unlock()
	// 统一 UTC 比较, 避免跨时区字典序错。
	now := time.Now().UTC()
	var ids []int
	if err := db.GetDB().WithContext(ctx).Model(&model.Channel{}).
		Where("enabled = ? AND auto_disabled_until IS NOT NULL AND auto_disabled_until <= ?", false, now).
		Pluck("id", &ids).Error; err != nil {
		return 0, err
	}
	restored := 0
	for _, id := range ids {
		var channel model.Channel
		updated := false
		err := db.GetDB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			// 带条件更新: 期间被人工接管(标记已清)的渠道不再恢复。
			result := tx.Model(&model.Channel{}).
				Where("id = ? AND auto_disabled_until IS NOT NULL AND auto_disabled_until <= ?", id, now).
				Updates(map[string]any{"enabled": true, "auto_disabled_until": nil})
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected == 0 {
				return nil
			}
			updated = true
			return tx.First(&channel, id).Error
		})
		if err != nil {
			log.Warnf("auto enable channel %d: %v", id, err)
			continue
		}
		if !updated {
			continue
		}
		if err := openChannelForCache(&channel); err != nil {
			log.Warnf("auto enable channel %d cache refresh: %v", id, err)
			continue
		}
		channelCache.Set(id, cacheableChannel(channel))
		restored++
	}
	return restored, nil
}

// nextUTCZero 返回 now 之后最近的 UTC 零点。
func nextUTCZero(now time.Time) time.Time {
	utc := now.UTC()
	return time.Date(utc.Year(), utc.Month(), utc.Day()+1, 0, 0, 0, 0, time.UTC)
}

// ChannelDel 删除渠道及派生数据。
func ChannelDel(id int, ctx context.Context) error {
	channelCacheWriteMu.Lock()
	defer channelCacheWriteMu.Unlock()
	channel, ok := channelCache.Get(id)
	if !ok {
		return fmt.Errorf("渠道不存在，请刷新页面后重试")
	}
	if channel.Builtin {
		return fmt.Errorf("内置渠道不允许删除；如不需要可先停用")
	}
	groupTopologyWriteMu.Lock()
	defer groupTopologyWriteMu.Unlock()
	tokenDensityMu.Lock()
	defer tokenDensityMu.Unlock()
	var modelIDs []int
	var groups []model.Group
	if err := db.GetDB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&model.ChannelModel{}).Where("channel_id = ?", id).Pluck("id", &modelIDs).Error; err != nil {
			return fmt.Errorf("查找渠道模型失败: %w", err)
		}
		if len(modelIDs) > 0 {
			if err := deleteItemsByChannelModels(tx, modelIDs); err != nil {
				return err
			}
			if err := deleteEvalRanksByChannelModels(tx, modelIDs); err != nil {
				return err
			}
		}
		if err := tx.Where("channel_id = ?", id).Delete(&model.TokenDensity{}).Error; err != nil {
			return fmt.Errorf("删除渠道密度失败: %w", err)
		}
		if tx.Migrator().HasTable("opencode_proxy_accounts") {
			if err := tx.Where("channel_id = ?", id).Delete(&model.OpencodeProxyAccount{}).Error; err != nil {
				return fmt.Errorf("删除渠道账号失败: %w", err)
			}
		}
		if err := tx.Delete(&model.Channel{}, id).Error; err != nil {
			return fmt.Errorf("删除渠道失败: %w", err)
		}
		var err error
		groups, err = readGroupSnapshot(tx)
		return err
	}); err != nil {
		return err
	}
	invalidateChannelTokenDensity(id)
	channelCache.Del(id)
	channelModelCache.Del(modelIDs...)
	publishGroupCache(groups)
	return nil
}

// ChannelGet 返回指定渠道的缓存副本及其模型。
// 管理端接口使用; 转发热路径请改用 ChannelGetCore, 避免每次调用重建全量渠道模型列表。
func ChannelGet(id int) (model.Channel, error) {
	channel, ok := channelCache.Get(id)
	if !ok {
		return model.Channel{}, fmt.Errorf("渠道不存在，请刷新页面后重试")
	}
	return channelSnapshot(channel), nil
}

// ChannelGetCore 返回指定渠道的缓存副本(不含 Models 关联)。
// 转发热路径(选路/派发/探测)只需要 Enabled/Type/Name/Keys/代理与限流配置,
// 不需要模型列表: channelSnapshot 每次调用都会 GetAll 全部渠道模型并排序,
// 高并发下是选路临界区内的主要开销, 本函数以 O(1) 浅克隆替代。
func ChannelGetCore(id int) (model.Channel, error) {
	channel, ok := channelCache.Get(id)
	if !ok {
		return model.Channel{}, fmt.Errorf("渠道不存在，请刷新页面后重试")
	}
	return channel, nil
}

// ChannelModelGet 返回指定渠道模型的缓存副本。
func ChannelModelGet(id int) (model.ChannelModel, error) {
	channelModel, ok := channelModelCache.Get(id)
	if !ok {
		return model.ChannelModel{}, fmt.Errorf("渠道模型不存在，请刷新页面后重试")
	}
	return channelModel, nil
}

// channelRefreshCache 从数据库刷新渠道和渠道模型缓存。
func channelRefreshCache(ctx context.Context) error {
	channelCacheWriteMu.Lock()
	defer channelCacheWriteMu.Unlock()
	tokenDensityMu.Lock()
	defer tokenDensityMu.Unlock()
	channels := []model.Channel{}
	if err := db.GetDB().WithContext(ctx).Find(&channels).Error; err != nil {
		log.Warnf("failed to get channels: %v", err)
		return err
	}
	channelModels := []model.ChannelModel{}
	if err := db.GetDB().WithContext(ctx).Find(&channelModels).Error; err != nil {
		return err
	}
	channelMap, channelModelMap, err := prepareChannelCacheSnapshot(channels, channelModels)
	if err != nil {
		return err
	}
	publishChannelCacheSnapshot(channelMap, channelModelMap)
	return nil
}

func prepareChannelCacheSnapshot(channels []model.Channel, channelModels []model.ChannelModel) (map[int]model.Channel, map[int]model.ChannelModel, error) {
	for i := range channels {
		if err := openChannelForCache(&channels[i]); err != nil {
			return nil, nil, err
		}
	}
	channelMap := make(map[int]model.Channel, len(channels))
	for _, channel := range channels {
		channel.Models = nil
		channelMap[channel.ID] = cacheableChannel(channel)
	}
	channelModelMap := make(map[int]model.ChannelModel, len(channelModels))
	for _, channelModel := range channelModels {
		channelModelMap[channelModel.ID] = channelModel
	}
	return channelMap, channelModelMap, nil
}

func publishChannelCacheSnapshot(channelMap map[int]model.Channel, channelModelMap map[int]model.ChannelModel) {
	clear(tokenDensityCache)
	channelCache.RefreshAll(channelMap)
	channelModelCache.RefreshAll(channelModelMap)
}

// channelSnapshot 将渠道缓存与当前渠道模型合并为读取副本。
func channelSnapshot(channel model.Channel) model.Channel {
	snapshot := cacheableChannel(channel)
	models := make([]model.ChannelModel, 0)
	for _, channelModel := range channelModelCache.GetAll() {
		if channelModel.ChannelID == channel.ID {
			models = append(models, channelModel)
		}
	}
	sort.Slice(models, func(i, j int) bool { return models[i].ID < models[j].ID })
	snapshot.Models = models
	return snapshot
}

// ModelTokenUsage 按上游模型名聚合的 token 用量。
type ModelTokenUsage struct {
	Name   string `json:"name" gorm:"column:name"`
	Input  int64  `json:"input" gorm:"column:input"`
	Output int64  `json:"output" gorm:"column:output"`
}

// statsColumnsAvailability 缓存统计列存在性判定结果:
// 该形态只随 012 迁移一次性变化(旧库保留统计列/新库不存在), 运行期不会再变,
// 而 HasColumn 每次调用都是一轮 information_schema/pragma 往返, 该函数挂在面板轮询端点上,
// 用 sync.Once 固化首次判定即可。
var statsColumnsOnce sync.Once
var statsColumnsCached struct {
	channelStats bool
	modelStats   bool
}

// ChannelTokenUsageStats 返回渠道维度的 input/output token 总和,
// 以及按 channel_models.name 聚合的用量 top 10。
// 历史版本统计列已随 012 迁移删除, 列不存在时(新装库)返回零值与空切片而非报错,
// 保证 now-version 统计在任意库形态下可用; 若旧库仍保留统计列则如实聚合。
func ChannelTokenUsageStats(ctx context.Context) (totalInput, totalOutput int64, byModel []ModelTokenUsage, err error) {
	byModel = make([]ModelTokenUsage, 0)
	gormDB := db.GetDB()
	if gormDB == nil {
		return 0, 0, byModel, fmt.Errorf("数据库未初始化")
	}
	gormDB = gormDB.WithContext(ctx)

	statsColumnsOnce.Do(func() {
		statsColumnsCached.channelStats = gormDB.Migrator().HasColumn("channels", "input_token") && gormDB.Migrator().HasColumn("channels", "output_token")
		statsColumnsCached.modelStats = gormDB.Migrator().HasColumn("channel_models", "input_token") && gormDB.Migrator().HasColumn("channel_models", "output_token")
	})

	if statsColumnsCached.channelStats {
		if err := gormDB.Raw("SELECT COALESCE(SUM(input_token), 0) FROM channels").Scan(&totalInput).Error; err != nil {
			return 0, 0, byModel, fmt.Errorf("统计渠道输入 token 失败: %w", err)
		}
		if err := gormDB.Raw("SELECT COALESCE(SUM(output_token), 0) FROM channels").Scan(&totalOutput).Error; err != nil {
			return 0, 0, byModel, fmt.Errorf("统计渠道输出 token 失败: %w", err)
		}
	}
	if statsColumnsCached.modelStats {
		if err := gormDB.Raw(
			"SELECT cm.name AS name, COALESCE(SUM(c.input_token), 0) AS input, COALESCE(SUM(c.output_token), 0) AS output " +
				"FROM channel_models cm JOIN channels c ON c.id = cm.channel_id " +
				"GROUP BY cm.name ORDER BY (COALESCE(SUM(c.input_token), 0) + COALESCE(SUM(c.output_token), 0)) DESC LIMIT 10",
		).Scan(&byModel).Error; err != nil {
			return 0, 0, byModel, fmt.Errorf("汇总模型 token 用量失败: %w", err)
		}
	}
	return totalInput, totalOutput, byModel, nil
}

// normalizeChannelKeys 补齐缺失的 Key ID 并校验同一渠道内非空 Key 明文唯一。
// ID 取 sha256(Key明文) 前 8 位 hex, 同一密钥在多次提交间保持稳定。
// 代理模板 {account} 占位符由使用处现场生成随机别名填充, 不随 Key 保存任何账号字段。
// Remark 是密钥备注, 纯展示用途, 服务端只做 trim。
// 空明文条目静默丢弃: 上游为免认证服务时渠道可以不配置任何密钥,
// 全部条目为空(或输入为空切片)时返回空切片表示无密钥渠道。
func normalizeChannelKeys(keys []model.ChannelKey) ([]model.ChannelKey, error) {
	if len(keys) == 0 {
		if keys == nil {
			return nil, nil
		}
		return []model.ChannelKey{}, nil
	}
	normalized := make([]model.ChannelKey, 0, len(keys))
	seen := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		key.Key = strings.TrimSpace(key.Key)
		key.Remark = strings.TrimSpace(key.Remark)
		if key.Key == "" {
			continue
		}
		if _, duplicated := seen[key.Key]; duplicated {
			return nil, fmt.Errorf("存在重复密钥，请合并或删除重复项")
		}
		seen[key.Key] = struct{}{}
		key.ID = stableChannelKeyID(key.Key)
		normalized = append(normalized, key)
	}
	return normalized, nil
}

func stableChannelKeyID(secret string) string {
	digest := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(digest[:])[:8]
}

// normalizeChannelTags 去除首尾空白、剔除空串并去重, 保持首次出现的顺序;
// nil 与空切片语义保持不变(与 normalizeChannelKeys 一致)。
func normalizeChannelTags(tags []string) []string {
	if len(tags) == 0 {
		if tags == nil {
			return nil
		}
		return []string{}
	}
	normalized := make([]string, 0, len(tags))
	seen := make(map[string]struct{}, len(tags))
	for _, tag := range tags {
		tag = strings.TrimSpace(tag)
		if tag == "" {
			continue
		}
		if _, duplicated := seen[tag]; duplicated {
			continue
		}
		seen[tag] = struct{}{}
		normalized = append(normalized, tag)
	}
	return normalized
}

// validateChannelBaseURL 校验渠道上游地址。BaseURL 不再限制可访问的目标地址范围
// (公网/私网/环回/链路本地/保留段均可), 仅强制基本格式: 非空、http/https scheme、
// host 存在、不含 userinfo。内网自建网关(如 http://grok2api:8000)可直接作为上游。
func validateChannelBaseURL(raw string) error {
	return validateChannelBaseURLSyntax(raw)
}

// ValidateChannelEgressBaseURL 校验渠道上游 BaseURL 字符串。命名保留自历史版本:
// 早期在此做私网/环回/metadata 出口拦截(审计 SEC-01), 现已移除地址范围限制, 只做与
// validateChannelBaseURL 相同的 scheme/host/userinfo 格式校验。导出给 handlers/task/
// backup 复用, 保持既有调用方不变。
func ValidateChannelEgressBaseURL(raw string) error {
	return validateChannelBaseURLSyntax(raw)
}

func validateChannelBaseURLSyntax(raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return fmt.Errorf("渠道地址不能为空")
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Host == "" || parsed.Hostname() == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return fmt.Errorf("渠道地址必须以 http:// 或 https:// 开头")
	}
	if parsed.User != nil {
		return fmt.Errorf("渠道地址不能包含 userinfo")
	}
	return nil
}

// cacheableChannel 返回可写入缓存或对外发布的渠道副本:
// 缓存按值存储但 slice/map 仅拷贝头部, JSON 序列化切片必须深拷贝,
// 防止调用方改写返回值时与缓存底层数组构成并发读写。
func cacheableChannel(channel model.Channel) model.Channel {
	cached := channel
	cached.Models = nil
	cached.Keys = cloneChannelKeys(channel.Keys)
	cached.CustomHeader = slices.Clone(channel.CustomHeader)
	cached.ModelLimits = maps.Clone(channel.ModelLimits)
	cached.Tags = slices.Clone(channel.Tags)
	return cached
}

// cloneChannelKeys 深拷贝渠道 Key 切片; nil 与空切片语义保持不变。
func cloneChannelKeys(keys []model.ChannelKey) []model.ChannelKey {
	if keys == nil {
		return nil
	}
	cloned := make([]model.ChannelKey, len(keys))
	copy(cloned, keys)
	return cloned
}

// syncChannelModels 按提交的模型集合新增、删除渠道模型，并更新变化的来源。
func syncChannelModels(tx *gorm.DB, channelID int, requested []model.ChannelModel, before *model.Channel, baseline *[]model.ChannelModel) error {
	var existing []model.ChannelModel
	if err := tx.Where("channel_id = ?", channelID).Order("id").Find(&existing).Error; err != nil {
		return fmt.Errorf("加载渠道模型失败: %w", err)
	}
	if before != nil && !slices.Equal(existing, before.Models) {
		return fmt.Errorf("拉取期间模型列表已变更，已放弃本次模型同步")
	}
	if baseline != nil && !slices.Equal(existing, *baseline) {
		return ErrChannelModelsConflict
	}
	existingByName := make(map[string]model.ChannelModel, len(existing))
	for _, channelModel := range existing {
		existingByName[channelModel.Name] = channelModel
	}
	for _, requestedModel := range requested {
		name := strings.TrimSpace(requestedModel.Name)
		if name == "" {
			return fmt.Errorf("渠道模型名称不能为空")
		}
		source := requestedModel.Source
		if source == "" {
			source = model.ChannelModelSourceManual
		}
		protocol, err := model.CanonicalUpstreamProtocol(requestedModel.UpstreamProtocol)
		if err != nil {
			return err
		}
		if current, ok := existingByName[name]; ok {
			updates := map[string]any{}
			if current.Source != source {
				updates["source"] = source
			}
			if current.UpstreamProtocol != protocol {
				updates["upstream_protocol"] = protocol
			}
			if current.ContextWindow != requestedModel.ContextWindow {
				updates["context_window"] = requestedModel.ContextWindow
			}
			if current.MaxOutput != requestedModel.MaxOutput {
				updates["max_output"] = requestedModel.MaxOutput
			}
			if current.Reasoning != requestedModel.Reasoning {
				updates["reasoning"] = requestedModel.Reasoning
			}
			if current.ToolCall != requestedModel.ToolCall {
				updates["tool_call"] = requestedModel.ToolCall
			}
			if current.InputModalities != requestedModel.InputModalities {
				updates["input_modalities"] = requestedModel.InputModalities
			}
			if current.MaxReasoningEffort != requestedModel.MaxReasoningEffort {
				updates["max_reasoning_effort"] = requestedModel.MaxReasoningEffort
			}
			if len(updates) > 0 {
				if err := tx.Model(&model.ChannelModel{}).Where("id = ?", current.ID).Updates(updates).Error; err != nil {
					return fmt.Errorf("更新渠道模型失败: %w", err)
				}
			}
			delete(existingByName, name)
			continue
		}
		if err := tx.Create(&model.ChannelModel{
			ChannelID:          channelID,
			Name:               name,
			Source:             source,
			UpstreamProtocol:   protocol,
			ContextWindow:      requestedModel.ContextWindow,
			MaxOutput:          requestedModel.MaxOutput,
			Reasoning:          requestedModel.Reasoning,
			ToolCall:           requestedModel.ToolCall,
			InputModalities:    requestedModel.InputModalities,
			MaxReasoningEffort: requestedModel.MaxReasoningEffort,
		}).Error; err != nil {
			return fmt.Errorf("创建渠道模型失败: %w", err)
		}
	}
	deletedModelIDs := make([]int, 0, len(existingByName))
	deletedModelNames := make([]string, 0, len(existingByName))
	for name, channelModel := range existingByName {
		deletedModelIDs = append(deletedModelIDs, channelModel.ID)
		deletedModelNames = append(deletedModelNames, name)
	}
	if len(deletedModelIDs) == 0 {
		return nil
	}
	if err := deleteItemsByChannelModels(tx, deletedModelIDs); err != nil {
		return err
	}
	if err := deleteEvalRanksByChannelModels(tx, deletedModelIDs); err != nil {
		return err
	}
	if err := tx.Where("channel_id = ? AND model IN ?", channelID, deletedModelNames).Delete(&model.TokenDensity{}).Error; err != nil {
		return fmt.Errorf("删除渠道模型密度失败: %w", err)
	}
	if err := tx.Delete(&model.ChannelModel{}, deletedModelIDs).Error; err != nil {
		return fmt.Errorf("删除渠道模型失败: %w", err)
	}
	return nil
}

// deleteItemsByChannelModels 删除指向待删除渠道模型的分组成员行。
// 引用成员的渠道模型 ID 为 0, group_items 上不能建指向 channel_models 的外键,
// 上游依赖的外键级联删除改由本函数在应用层完成。
func deleteItemsByChannelModels(tx *gorm.DB, channelModelIDs []int) error {
	if len(channelModelIDs) == 0 {
		return nil
	}
	var itemIDs []int
	if err := tx.Model(&model.GroupItem{}).Where("channel_model_id IN ?", channelModelIDs).
		Pluck("id", &itemIDs).Error; err != nil {
		return fmt.Errorf("查询待删除分组成员失败: %w", err)
	}
	if len(itemIDs) == 0 {
		return nil
	}
	removed := make(map[int]bool, len(itemIDs))
	for _, id := range itemIDs {
		removed[id] = true
	}
	groupIDs := tx.Model(&model.GroupItem{}).Select("group_id").Where("channel_model_id IN ?", channelModelIDs)
	var groups []model.Group
	if err := tx.Select("id", "active_item_id", "relay_config").Where("id IN (?)", groupIDs).Find(&groups).Error; err != nil {
		return fmt.Errorf("查询受影响的分组失败: %w", err)
	}
	for i := range groups {
		group := &groups[i]
		active, emergency := group.ActiveItemID, group.RelayConfig.EmergencyItemID
		// 后台清理不自动改派。
		if removed[active] {
			active = 0
		}
		if removed[emergency] {
			emergency = 0
		}
		if active != group.ActiveItemID || emergency != group.RelayConfig.EmergencyItemID {
			if err := updateGroupSelection(tx, group, active, emergency); err != nil {
				return fmt.Errorf("清除分组 %d 的失效成员失败: %w", group.ID, err)
			}
		}
	}
	if err := tx.Where("channel_model_id IN ?", channelModelIDs).Delete(&model.GroupItem{}).Error; err != nil {
		return fmt.Errorf("按渠道模型删除分组成员失败: %w", err)
	}
	return nil
}

// deleteEvalRanksByChannelModels 删除引用待删除渠道模型的评估排序条目。
// model_eval_ranks.channel_model_id 不建外键(与历史记录解耦), 渠道模型删除时不会级联,
// 残留条目由「更新 auto 分组」的容错兜底清理, 故在此应用层级联清理。
func deleteEvalRanksByChannelModels(tx *gorm.DB, channelModelIDs []int) error {
	if len(channelModelIDs) == 0 {
		return nil
	}
	if err := tx.Where("channel_model_id IN ?", channelModelIDs).Delete(&model.ModelEvalRank{}).Error; err != nil {
		return fmt.Errorf("按渠道模型删除评估排序失败: %w", err)
	}
	return nil
}

// deleteEvalRanksByIDs 按主键删除失效的评估排序条目, 仅在事务内调用。
// 空集合(nil 或空切片)直接返回 nil, 保证幂等。
func deleteEvalRanksByIDs(tx *gorm.DB, rankIDs []int64) error {
	if len(rankIDs) == 0 {
		return nil
	}
	if err := tx.Where("id IN ?", rankIDs).Delete(&model.ModelEvalRank{}).Error; err != nil {
		return fmt.Errorf("按主键删除失效评估排序失败: %w", err)
	}
	return nil
}
