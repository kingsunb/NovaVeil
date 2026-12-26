package op

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/kingsunb/NovaVeil/internal/db"
	"github.com/kingsunb/NovaVeil/internal/model"
	"github.com/kingsunb/NovaVeil/internal/seal"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const dbDumpVersion = 4

// maxSyncLLMIntervalHours 同步间隔上限(一年): 与 setting handler 一致,
// 超过会溢出 time.Duration 且无运维意义。导入校验需与正常写接口同规则。
const maxSyncLLMIntervalHours = 8760

// DBExportAll 导出完整数据库内容。
// 在单一事务内读取所有表, 获得一致性快照, 避免并发写入导致跨表引用不一致
// (如导出 channels 后、导出 channel_models 前有渠道被删除)。
func DBExportAll(ctx context.Context) (*model.DBDump, error) {
	d := &model.DBDump{
		Version:    dbDumpVersion,
		ExportedAt: time.Now().UTC(),
		Note:       model.DBDumpSensitiveNote,
	}

	conn := db.GetDB().WithContext(ctx)
	readSnapshot := func(tx *gorm.DB) error {
		if err := tx.Find(&d.Channels).Error; err != nil {
			return fmt.Errorf("导出渠道失败: %w", err)
		}
		if err := tx.Find(&d.Groups).Error; err != nil {
			return fmt.Errorf("导出分组失败: %w", err)
		}
		if err := tx.Find(&d.ChannelModels).Error; err != nil {
			return fmt.Errorf("导出渠道模型失败: %w", err)
		}
		if err := tx.Find(&d.GroupItems).Error; err != nil {
			return fmt.Errorf("导出分组成员失败: %w", err)
		}
		if err := tx.Find(&d.APIKeys).Error; err != nil {
			return fmt.Errorf("导出 API key 失败: %w", err)
		}
		if err := tx.Find(&d.Settings).Error; err != nil {
			return fmt.Errorf("导出设置失败: %w", err)
		}
		if err := tx.Find(&d.ClientStats).Error; err != nil {
			return fmt.Errorf("导出客户端统计失败: %w", err)
		}
		if err := tx.Find(&d.UsageBuckets).Error; err != nil {
			return fmt.Errorf("导出用量汇总失败: %w", err)
		}
		return nil
	}
	var err error
	if conn.Dialector.Name() == "postgres" {
		err = conn.Transaction(readSnapshot, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	} else {
		err = conn.Transaction(readSnapshot)
	}
	if err != nil {
		return nil, err
	}

	d.Settings = filterSecretSettings(d.Settings)
	if err := revealKeysForExport(d); err != nil {
		return nil, err
	}
	if err := redactHeaderTemplatesForExport(d.Settings); err != nil {
		return nil, err
	}
	redactNonKeyCredentialsForExport(d)
	return d, nil
}

// revealKeysForExport 把库内 nv1: 密文解成明文再写入备份。
// 渠道旧式 Key、多 Key 和 API Key 都解开。没有 nv1: 前缀的存量明文保持原样。
// 只拿到数据库文件时这些密文无法在另一台机器使用，备份要能直接还原调用。
func revealKeysForExport(d *model.DBDump) error {
	for i := range d.Channels {
		ch := &d.Channels[i]
		if ch.Key != "" {
			plain, err := seal.Open(ch.Key)
			if err != nil {
				return fmt.Errorf("导出渠道 %d(%s) 的 Key 失败: %w", ch.ID, ch.Name, err)
			}
			ch.Key = plain
		}
		for j := range ch.Keys {
			if ch.Keys[j].Key == "" {
				continue
			}
			plain, err := seal.Open(ch.Keys[j].Key)
			if err != nil {
				return fmt.Errorf("导出渠道 %d(%s) 的 Key 失败: %w", ch.ID, ch.Name, err)
			}
			ch.Keys[j].Key = plain
		}
	}
	for i := range d.APIKeys {
		if d.APIKeys[i].APIKey == "" {
			continue
		}
		plain, err := seal.Open(d.APIKeys[i].APIKey)
		if err != nil {
			return fmt.Errorf("导出 API Key %d(%s) 失败: %w", d.APIKeys[i].ID, d.APIKeys[i].Name, err)
		}
		d.APIKeys[i].APIKey = plain
	}
	return nil
}

// dropRedactedNonKeyCredentials 丢掉导出打码后的代理和自定义头。
// 这些字段不是明文 Key, 导入时不恢复, 也不把 "****" 密封成真实头值。
func dropRedactedNonKeyCredentials(ch *model.Channel) {
	if ch == nil {
		return
	}
	if ch.ChannelProxy != nil && *ch.ChannelProxy == redactedSecret {
		ch.ChannelProxy = nil
	}
	if len(ch.CustomHeader) == 0 {
		return
	}
	kept := make([]model.CustomHeader, 0, len(ch.CustomHeader))
	for _, header := range ch.CustomHeader {
		if header.HeaderValue == redactedSecret {
			continue
		}
		kept = append(kept, header)
	}
	ch.CustomHeader = kept
}

// omitUnrestorableSettings 去掉整份都是打码头值的请求头模板。
// 现行导出会把模板头值写成 "****"。按 key upsert 会覆盖线上仍在使用的模板。
func omitUnrestorableSettings(rows []model.Setting) []model.Setting {
	if len(rows) == 0 {
		return rows
	}
	kept := make([]model.Setting, 0, len(rows))
	for _, row := range rows {
		if row.Key == model.SettingKeyHeaderTemplates && headerTemplateFullyRedacted(row.Value) {
			continue
		}
		kept = append(kept, row)
	}
	return kept
}

func headerTemplateFullyRedacted(raw string) bool {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return false
	}
	var templates []model.HeaderTemplate
	if err := json.Unmarshal([]byte(raw), &templates); err != nil {
		return false
	}
	sawValue := false
	for _, template := range templates {
		for _, header := range template.Headers {
			if header.HeaderValue == "" {
				continue
			}
			sawValue = true
			if header.HeaderValue != redactedSecret {
				return false
			}
		}
	}
	return sawValue
}

// redactNonKeyCredentialsForExport 备份里仍打码的是代理地址和自定义头值，不是 Key。
// 自定义头保留 header_key，只把非空 header_value 打成精确哨兵。
func redactNonKeyCredentialsForExport(d *model.DBDump) {
	for i := range d.Channels {
		if d.Channels[i].ChannelProxy != nil && *d.Channels[i].ChannelProxy != redactedSecret {
			redacted := redactedSecret
			d.Channels[i].ChannelProxy = &redacted
		}
		for j := range d.Channels[i].CustomHeader {
			if d.Channels[i].CustomHeader[j].HeaderValue != "" {
				d.Channels[i].CustomHeader[j].HeaderValue = redactedSecret
			}
		}
	}
}

// redactHeaderTemplatesForExport 解开 header_templates(密文或存量明文)后,
// 保留模板名与头名, 把非空头值打成 "****"。auth_jwt_secret、proxy_url、proxy_pool
// 已由 filterSecretSettings 整行剔除, 不会出现在备份里。
func redactHeaderTemplatesForExport(rows []model.Setting) error {
	for i := range rows {
		if rows[i].Key != model.SettingKeyHeaderTemplates {
			continue
		}
		plain, err := openSettingValue(rows[i].Key, rows[i].Value)
		if err != nil {
			return fmt.Errorf("导出请求头模板失败: %w", err)
		}
		masked, err := maskHeaderTemplateSecrets(plain)
		if err != nil {
			return err
		}
		rows[i].Value = masked
	}
	return nil
}

// maskHeaderTemplateSecrets 打码头模板里的头值, 不删除模板结构。
func maskHeaderTemplateSecrets(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return raw, nil
	}
	var templates []model.HeaderTemplate
	if err := json.Unmarshal([]byte(raw), &templates); err != nil {
		return "", fmt.Errorf("导出请求头模板失败: %w", err)
	}
	for i := range templates {
		for j := range templates[i].Headers {
			if templates[i].Headers[j].HeaderValue != "" {
				templates[i].Headers[j].HeaderValue = redactedSecret
			}
		}
	}
	out, err := json.Marshal(templates)
	if err != nil {
		return "", fmt.Errorf("导出请求头模板失败: %w", err)
	}
	return string(out), nil
}

// DBImportValidationError 在导入预检发现校验问题时返回, 携带完整预检结果供 handler 展示。
type DBImportValidationError struct {
	Preview *model.DBImportPreview
}

func (e *DBImportValidationError) Error() string {
	if e.Preview == nil {
		return "导入校验失败"
	}
	var parts []string
	for _, s := range e.Preview.SettingsIssues {
		parts = append(parts, s)
	}
	for _, r := range e.Preview.InvalidRefs {
		parts = append(parts, fmt.Sprintf("%s: %s", r.Table, r.Desc))
	}
	for _, c := range e.Preview.Cycles {
		parts = append(parts, c)
	}
	if len(parts) == 0 {
		return "导入校验失败"
	}
	return fmt.Sprintf("导入校验失败, 共 %d 项: %s", len(parts), strings.Join(parts, "; "))
}

// DBImportPreview 执行导入预检(dry-run): 在只读事务内读取当前库状态, 对照 dump
// 计算新增/跳过/冲突/无效引用/设置校验问题/循环引用, 不写入任何数据。
func DBImportPreview(ctx context.Context, dump *model.DBDump) (*model.DBImportPreview, error) {
	if dump == nil {
		return nil, fmt.Errorf("备份内容为空")
	}
	if err := checkDumpVersion(dump.Version); err != nil {
		return nil, err
	}

	var preview *model.DBImportPreview
	err := db.GetDB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		plan, err := analyzeImport(tx, dump)
		if err != nil {
			return err
		}
		preview = plan.preview
		return nil // 无写入, 提交空事务
	})
	if err != nil {
		return nil, err
	}
	return preview, nil
}

// DBImportIncremental 校验并增量导入备份内容。
func DBImportIncremental(ctx context.Context, dump *model.DBDump) (*model.DBImportResult, error) {
	if dump == nil {
		return nil, fmt.Errorf("备份内容为空")
	}
	if err := checkDumpVersion(dump.Version); err != nil {
		return nil, err
	}
	channelCacheWriteMu.Lock()
	defer channelCacheWriteMu.Unlock()
	groupTopologyWriteMu.Lock()
	defer groupTopologyWriteMu.Unlock()
	publishChannels := len(dump.Channels) > 0 || len(dump.ChannelModels) > 0
	if publishChannels {
		tokenDensityMu.Lock()
		defer tokenDensityMu.Unlock()
	}
	if len(dump.APIKeys) > 0 {
		apiKeyCacheMu.Lock()
		defer apiKeyCacheMu.Unlock()
	}
	if len(dump.Settings) > 0 {
		settingWriteMu.Lock()
		defer settingWriteMu.Unlock()
	}

	conn := db.GetDB().WithContext(ctx)
	res := &model.DBImportResult{RowsAffected: map[string]int64{}}
	var groups []model.Group
	var channelMap map[int]model.Channel
	var channelModelMap map[int]model.ChannelModel
	var importedAPIKeySnap *apiKeySnapshot
	var importedSettings []model.Setting
	publishGroups := publishChannels || len(dump.Groups) > 0 || len(dump.GroupItems) > 0
	err := conn.Transaction(func(tx *gorm.DB) error {
		var tables []string
		if tx.Dialector.Name() == "postgres" {
			tables = backupSequenceTables(dump)
			if len(tables) > 0 {
				sql := "LOCK TABLE " + strings.Join(tables, ", ") + " IN SHARE ROW EXCLUSIVE MODE"
				if err := tx.Exec(sql).Error; err != nil {
					return fmt.Errorf("锁定备份导入表失败: %w", err)
				}
			}
		}
		plan, err := analyzeImport(tx, dump)
		if err != nil {
			return err
		}
		if !plan.preview.CanImport {
			return &DBImportValidationError{Preview: plan.preview}
		}

		if err := plan.explicit.insert(tx, res); err != nil {
			return err
		}
		for _, table := range tables {
			if err := advanceImportSequence(tx, table); err != nil {
				return err
			}
		}
		// 显式编号和序列就绪后再取号。
		if err := plan.automatic.insert(tx, res); err != nil {
			return err
		}
		importedSettings = plan.settings
		sealedSettings, sealErr := sealSettingsForDB(importedSettings)
		if sealErr != nil {
			return fmt.Errorf("导入设置失败: %w", sealErr)
		}
		if n, err := createUpsertSettings(tx, sealedSettings); err != nil {
			return fmt.Errorf("导入设置失败: %w", err)
		} else {
			res.RowsAffected["settings"] = n
		}
		if n, err := createDoNothing(tx, plan.clientStats); err != nil {
			return fmt.Errorf("导入客户端统计失败: %w", err)
		} else {
			res.RowsAffected["client_stats"] = n
		}
		if publishChannels {
			var channels []model.Channel
			if err := tx.Find(&channels).Error; err != nil {
				return fmt.Errorf("读取导入后的渠道失败: %w", err)
			}
			var channelModels []model.ChannelModel
			if err := tx.Find(&channelModels).Error; err != nil {
				return fmt.Errorf("读取导入后的渠道模型失败: %w", err)
			}
			channelMap, channelModelMap, err = prepareChannelCacheSnapshot(channels, channelModels)
			if err != nil {
				return fmt.Errorf("准备导入后的渠道缓存失败: %w", err)
			}
		}
		if len(dump.APIKeys) > 0 {
			importedAPIKeySnap, err = readAPIKeySnapshot(tx)
			if err != nil {
				return err
			}
		}
		if publishGroups {
			groups, err = readGroupSnapshot(tx)
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, setting := range importedSettings {
		publishSetting(setting.Key, setting.Value)
	}
	if publishChannels {
		publishChannelCacheSnapshot(channelMap, channelModelMap)
	}
	if publishGroups {
		publishGroupCache(groups)
	}
	if importedAPIKeySnap != nil {
		apiKeySnap.Store(importedAPIKeySnap)
	}
	return res, nil
}

func backupSequenceTables(dump *model.DBDump) []string {
	var tables []string
	for _, t := range []struct {
		name string
		rows int
	}{
		{"channels", len(dump.Channels)},
		{"channel_models", len(dump.ChannelModels)},
		{"groups", len(dump.Groups)},
		{"group_items", len(dump.GroupItems)},
		{"api_keys", len(dump.APIKeys)},
		{"usage_buckets", len(dump.UsageBuckets)},
	} {
		if t.rows > 0 {
			tables = append(tables, t.name)
		}
	}
	return tables
}

func advanceImportSequence(tx *gorm.DB, table string) error {
	var sequence string
	var maxID sql.NullInt64
	query := "SELECT pg_get_serial_sequence(?, 'id'), MAX(id) FROM " + table
	if err := tx.Raw(query, table).Row().Scan(&sequence, &maxID); err != nil {
		return fmt.Errorf("读取 %s 自增序列失败: %w", table, err)
	}
	if !maxID.Valid {
		return nil
	}
	if maxID.Int64 == math.MaxInt64 {
		return fmt.Errorf("%s 主键已达上限，无法继续自动分配编号", table)
	}
	var last int64
	var called bool
	if err := tx.Raw("SELECT last_value, is_called FROM " + sequence).Row().Scan(&last, &called); err != nil {
		return fmt.Errorf("读取 %s 序列位置失败: %w", table, err)
	}
	if last == math.MaxInt64 && called {
		return fmt.Errorf("%s 自增序列已耗尽，无法继续自动分配编号", table)
	}
	if last > maxID.Int64 || (last == maxID.Int64 && called) {
		return nil
	}
	// RESTART 随导入事务回滚。
	restart := "ALTER SEQUENCE " + sequence + " RESTART WITH " + strconv.FormatInt(maxID.Int64+1, 10)
	if err := tx.Exec(restart).Error; err != nil {
		return fmt.Errorf("校准 %s 自增序列失败: %w", table, err)
	}
	return nil
}

func checkDumpVersion(version int) error {
	// 版本 0 视为无版本信息的旧导出, 按当前版本兼容导入;
	// v3 与 v4 结构兼容(v4 仅新增 client_stats/usage_buckets 两个可选字段),
	// 允许 v3 导入以兼容旧备份文件。
	compatibleVersions := map[int]struct{}{0: {}, 3: {}, dbDumpVersion: {}}
	if _, ok := compatibleVersions[version]; !ok {
		return fmt.Errorf("不支持的备份版本: %d, 当前支持版本: %d", version, dbDumpVersion)
	}
	return nil
}

func normalizeImportGroups(groups []model.Group) {
	for i := range groups {
		if groups[i].Mode == "" {
			groups[i].Mode = model.GroupModeManual
		}
		model.NormalizeGroupRelayConfig(&groups[i].RelayConfig)
	}
}

type importPlan struct {
	preview     *model.DBImportPreview
	explicit    importRows
	automatic   importRows
	clientStats []model.ClientStat
	settings    []model.Setting
}

type importRows struct {
	channels      []model.Channel
	channelModels []model.ChannelModel
	groups        []model.Group
	groupItems    []model.GroupItem
	apiKeys       []model.APIKey
	usageBuckets  []model.UsageBucket
}

func (p *importPlan) rows(autoID bool) *importRows {
	if autoID {
		return &p.automatic
	}
	return &p.explicit
}

func (rows *importRows) insert(tx *gorm.DB, res *model.DBImportResult) error {
	for i, ch := range rows.channels {
		sealed, err := sealChannelForDB(ch)
		if err != nil {
			return fmt.Errorf("导入渠道失败, 渠道 %d: %w", ch.ID, err)
		}
		rows.channels[i] = sealed
	}
	normalizeImportGroups(rows.groups)
	for i, ak := range rows.apiKeys {
		sealed, err := seal.Seal(ak.APIKey)
		if err != nil {
			return fmt.Errorf("导入 API key 失败, id=%d: %w", ak.ID, err)
		}
		rows.apiKeys[i].APIKey = sealed
	}
	// 父行意外冲突时一并回滚子行。
	for _, table := range []struct {
		name string
		rows any
		size int
	}{
		{"channels", &rows.channels, len(rows.channels)},
		{"groups", &rows.groups, len(rows.groups)},
		{"channel_models", &rows.channelModels, len(rows.channelModels)},
		{"group_items", &rows.groupItems, len(rows.groupItems)},
		{"api_keys", &rows.apiKeys, len(rows.apiKeys)},
	} {
		if table.size > 0 {
			result := tx.CreateInBatches(table.rows, batchSize)
			if result.Error != nil {
				return fmt.Errorf("导入 %s 失败: %w", table.name, result.Error)
			}
			if result.RowsAffected != int64(table.size) {
				return fmt.Errorf("导入 %s 预计写入 %d 行，实际写入 %d 行", table.name, table.size, result.RowsAffected)
			}
		}
		res.RowsAffected[table.name] += int64(table.size)
	}
	for _, channel := range rows.channels {
		if channel.ID <= 0 {
			return fmt.Errorf("导入渠道未获得有效编号: %q", channel.Name)
		}
		res.ImportedChannelIDs = append(res.ImportedChannelIDs, channel.ID)
	}
	n, err := createDoNothing(tx, rows.usageBuckets)
	if err != nil {
		return fmt.Errorf("导入用量汇总失败: %w", err)
	}
	res.RowsAffected["usage_buckets"] += n
	return nil
}

// analyzeImport 在事务内读取当前库状态, 对照 dump 执行全部领域校验并生成预检结果。
// 不写入任何数据。校验项:
//   - 设置值: 与 Setting.Validate 同规则(设置值、CORS、同步间隔、随机头等)
//   - 渠道密钥: normalizeChannelKeys 唯一性
//   - 渠道模型引用: ChannelID 指向有效且身份一致的渠道(现存复用或 dump 实际可插入)
//   - 分组成员引用: GroupID / ChannelModelID / RefGroupName 指向有效且身份一致的目标
//   - 分组引用循环: 有效态分组引用链无环
//   - API Key 领域校验与唯一性: 与正常写接口相同的最小长度校验, 脱敏 Key 拒绝;
//     dump 内及与现存库无重复明文
//   - 渠道 BaseURL 校验: 非 custom 渠道强制 http/https + host + 无 userinfo 格式
//   - 分组模式: manual / failover / 空(默认)
func analyzeImport(tx *gorm.DB, dump *model.DBDump) (*importPlan, error) {
	var existing model.DBDump
	if err := tx.Find(&existing.Channels).Error; err != nil {
		return nil, fmt.Errorf("读取现存渠道失败: %w", err)
	}
	if err := tx.Find(&existing.ChannelModels).Error; err != nil {
		return nil, fmt.Errorf("读取现存渠道模型失败: %w", err)
	}
	groups, err := readGroupSnapshot(tx)
	if err != nil {
		return nil, err
	}
	existing.Groups = groups
	keys, err := readAPIKeySnapshot(tx)
	if err != nil {
		return nil, err
	}
	if err := tx.Find(&existing.Settings).Error; err != nil {
		return nil, fmt.Errorf("读取现存设置失败: %w", err)
	}
	if err := tx.Select("ip").Find(&existing.ClientStats).Error; err != nil {
		return nil, fmt.Errorf("读取现存客户端统计失败: %w", err)
	}
	if err := tx.Select("id", "bucket_at", "model_name").Find(&existing.UsageBuckets).Error; err != nil {
		return nil, fmt.Errorf("读取现存用量汇总失败: %w", err)
	}
	for i := range existing.Channels {
		if err := openChannelForCache(&existing.Channels[i]); err != nil {
			return nil, err
		}
	}
	return planImport(dump, &existing, keys)
}

// ValidateExportConfig 按空库预检配置。
func ValidateExportConfig(dump *model.DBDump) error {
	if err := checkDumpVersion(dump.Version); err != nil {
		return err
	}
	config := *dump
	// 历史行只参与冲突计数。
	config.ClientStats, config.UsageBuckets = nil, nil
	config.APIKeys = slices.Clone(dump.APIKeys)
	config.Channels = slices.Clone(dump.Channels)
	for i := range config.Channels {
		ch := &config.Channels[i]
		ch.Keys = slices.Clone(ch.Keys)
		ch.CustomHeader = slices.Clone(ch.CustomHeader)
	}
	plan, err := planImport(&config, &model.DBDump{}, cloneAPIKeySnap(emptyAPIKeySnap))
	if err != nil {
		return err
	}
	if !plan.preview.CanImport {
		return &DBImportValidationError{Preview: plan.preview}
	}
	return nil
}

func planImport(dump, existing *model.DBDump, existingAPIKeys *apiKeySnapshot) (*importPlan, error) {
	preview := &model.DBImportPreview{
		Summary: model.DBImportSummary{
			New:     map[string]int64{},
			Skipped: map[string]int64{},
			Updated: map[string]int64{},
		},
	}
	existingChannels, existingChannelModels := existing.Channels, existing.ChannelModels
	existingGroups, existingSettings := existing.Groups, existing.Settings
	existingClientStats, existingUsageBuckets := existing.ClientStats, existing.UsageBuckets

	// --- 构建现存库查找表 ---
	channelNames := make(map[string]struct{}, len(existingChannels)+len(dump.Channels))
	channelIdentityUsable := make(map[int]bool, len(existingChannels)+len(dump.Channels))
	existingChannelByID := make(map[int]model.Channel, len(existingChannels))
	for _, ch := range existingChannels {
		channelIdentityUsable[ch.ID] = true
		channelNames[ch.Name] = struct{}{}
		existingChannelByID[ch.ID] = ch
	}

	channelModelIdentityUsable := make(map[int]bool, len(existingChannelModels)+len(dump.ChannelModels))
	channelModelNatural := make(map[string]int, len(existingChannelModels)+len(dump.ChannelModels))
	existingChannelModelByID := make(map[int]model.ChannelModel, len(existingChannelModels))
	for _, cm := range existingChannelModels {
		_, parentExists := existingChannelByID[cm.ChannelID]
		channelModelIdentityUsable[cm.ID] = parentExists
		channelModelNatural[channelModelNaturalKey(cm)] = cm.ID
		existingChannelModelByID[cm.ID] = cm
	}

	groupNames := make(map[string]struct{}, len(existingGroups)+len(dump.Groups))
	existingGroupItemIDs := make(map[int]struct{})
	groupsByID := make(map[int]model.Group, len(existingGroups)+len(dump.Groups))
	for _, g := range existingGroups {
		groupNames[g.Name] = struct{}{}
		groupsByID[g.ID] = g
		for _, item := range g.Items {
			existingGroupItemIDs[item.ID] = struct{}{}
		}
	}

	existingSettingKeys := make(map[string]struct{}, len(existingSettings))
	for _, s := range existingSettings {
		existingSettingKeys[string(s.Key)] = struct{}{}
	}

	existingClientStatIPs := make(map[string]struct{}, len(existingClientStats))
	for _, cs := range existingClientStats {
		existingClientStatIPs[cs.IP] = struct{}{}
	}

	existingUsageBucketIDs := make(map[int64]struct{}, len(existingUsageBuckets))
	existingUsageBucketNatural := make(map[string]int64, len(existingUsageBuckets)) // "bucket_at|model_name" → id
	for _, ub := range existingUsageBuckets {
		existingUsageBucketIDs[ub.ID] = struct{}{}
		existingUsageBucketNatural[usageBucketNaturalKey(ub)] = ub.ID
	}

	// --- 设置校验(与正常写接口同规则) ---
	seenSettingKeys := make(map[model.SettingKey]int, len(dump.Settings))
	for i, s := range dump.Settings {
		if previous, exists := seenSettingKeys[s.Key]; exists {
			preview.SettingsIssues = append(preview.SettingsIssues,
				fmt.Sprintf("设置 %q 在备份中重复(第 %d 行与第 %d 行)", s.Key, previous+1, i+1))
		} else {
			seenSettingKeys[s.Key] = i
		}
	}
	settingsFiltered := filterSecretSettings(dump.Settings)
	for i := range settingsFiltered {
		s := &settingsFiltered[i]
		if s.Key == model.SettingKeyHeaderTemplates {
			normalized, err := model.NormalizeHeaderTemplates(s.Value)
			if err != nil {
				preview.SettingsIssues = append(preview.SettingsIssues,
					fmt.Sprintf("设置 %q 校验失败: %v", s.Key, err))
				continue
			}
			s.Value = normalized
		}
		if err := s.Validate(); err != nil {
			preview.SettingsIssues = append(preview.SettingsIssues,
				fmt.Sprintf("设置 %q 校验失败: %v", s.Key, err))
		}
		// sync_llm_interval 上限: 与 setSetting handler 一致, 超大值乘 time.Hour
		// 会整型溢出成负间隔, 导入后 task.Update 会删除同步任务且运行期无法恢复。
		if s.Key == model.SettingKeySyncLLMInterval {
			if hours, err := strconv.Atoi(s.Value); err != nil || hours < 1 || hours > maxSyncLLMIntervalHours {
				preview.SettingsIssues = append(preview.SettingsIssues,
					fmt.Sprintf("设置 %q 需为 1-%d 之间的整数(小时)", s.Key, maxSyncLLMIntervalHours))
			}
		}
	}

	// dump 内敏感字段同样可能是旧版明文或新版密文; 先解到明文再做密钥校验与冲突比较,
	// 导入写入阶段会统一再加密。掩码值 "****" 解不开也无需解, 保持原样走后续流程。
	for i := range dump.Channels {
		if err := openChannelForCache(&dump.Channels[i]); err != nil {
			return nil, fmt.Errorf("读取备份渠道 %d 密钥失败: %w", dump.Channels[i].ID, err)
		}
	}
	for i := range dump.APIKeys {
		plain, err := seal.Open(dump.APIKeys[i].APIKey)
		if err != nil {
			return nil, fmt.Errorf("读取备份 API key 失败: %w", err)
		}
		dump.APIKeys[i].APIKey = strings.TrimSpace(plain)
	}

	// --- 渠道密钥校验 ---
	for i := range dump.Channels {
		ch := &dump.Channels[i]
		if len(ch.Models) != 0 {
			preview.SettingsIssues = append(preview.SettingsIssues,
				fmt.Sprintf("渠道 %d 的模型必须放在备份的 channel_models 列表中", ch.ID))
		}
		keys, err := normalizeChannelKeys(ch.Keys)
		if err != nil {
			preview.SettingsIssues = append(preview.SettingsIssues,
				fmt.Sprintf("渠道 %d 密钥校验失败: %v", ch.ID, err))
		} else {
			ch.Keys = keys
		}
		// 现行导出的渠道 Key 与 API Key 是明文, 可以还原调用。
		// 精确 "****" 的 Key 只来自旧文件或手改, 不能密封成凭据。
		// 代理和自定义头的 "****" 是现行导出的打码结果, 不恢复, 也不因此拒绝整份备份。
		dropRedactedNonKeyCredentials(ch)
		if ch.Key == redactedSecret {
			preview.InvalidRefs = append(preview.InvalidRefs, model.DBImportInvalidRef{
				Table: "channels",
				ID:    ch.ID,
				Desc:  "渠道 Key 已脱敏(****)，无法作为凭据导入；请替换为真实密钥后再导入",
			})
		}
		for _, key := range ch.Keys {
			if key.Key == redactedSecret {
				preview.InvalidRefs = append(preview.InvalidRefs, model.DBImportInvalidRef{
					Table: "channels",
					ID:    ch.ID,
					Desc:  "渠道多 Key 已脱敏(****)，无法作为凭据导入；请替换为真实密钥后再导入",
				})
				break
			}
		}
	}

	// --- 渠道 BaseURL 校验(与正常写接口同规则) ---
	// 非 custom 渠道会被 relay 直接用于上游访问, 这里复用的校验只强制 http/https、
	// host、无 userinfo 格式; 不做目标地址范围限制。
	for _, ch := range dump.Channels {
		if ch.Type == model.ChannelProviderCustom {
			continue
		}
		if err := ValidateChannelEgressBaseURL(ch.BaseURL); err != nil {
			preview.InvalidRefs = append(preview.InvalidRefs, model.DBImportInvalidRef{
				Table: "channels",
				ID:    ch.ID,
				Desc:  fmt.Sprintf("渠道 %d BaseURL 校验失败: %v", ch.ID, err),
			})
		}
	}

	// --- 分组模式校验 ---
	for _, g := range dump.Groups {
		if len(g.Items) != 0 {
			preview.SettingsIssues = append(preview.SettingsIssues,
				fmt.Sprintf("分组 %d 的成员必须放在备份的 group_items 列表中", g.ID))
		}
		mode := g.Mode
		if mode == "" {
			continue // 空模式将归一化为 manual, 合法
		}
		if mode != model.GroupModeManual && mode != model.GroupModeFailover {
			preview.SettingsIssues = append(preview.SettingsIssues,
				fmt.Sprintf("分组 %d 模式 %q 无效, 仅允许 manual 或 failover", g.ID, mode))
		}
	}

	plan := &importPlan{preview: preview}
	dumpChannelIDs := make(map[int]bool, len(dump.Channels))
	analyzeTableConflict(preview, "channels", len(dump.Channels), func(i int) bool {
		ch := dump.Channels[i]
		if ch.ID != 0 && dumpChannelIDs[ch.ID] {
			preview.InvalidRefs = append(preview.InvalidRefs, model.DBImportInvalidRef{
				Table: "channels", ID: ch.ID, Desc: fmt.Sprintf("备份中渠道 id=%d 重复，无法确定模型归属", ch.ID),
			})
			return true
		}
		dumpChannelIDs[ch.ID] = true
		if local, exists := existingChannelByID[ch.ID]; exists {
			channelIdentityUsable[ch.ID] = local.Name == ch.Name
			return true
		}
		if _, used := channelNames[ch.Name]; used {
			preview.Conflicts = append(preview.Conflicts, model.DBImportConflict{
				Table: "channels", ID: ch.ID, Desc: fmt.Sprintf("渠道 id=%d 名称 %q 冲突，将跳过", ch.ID, ch.Name),
			})
			return true
		}
		channelNames[ch.Name] = struct{}{}
		if ch.ID != 0 {
			channelIdentityUsable[ch.ID] = true
		}
		rows := plan.rows(ch.ID == 0)
		rows.channels = append(rows.channels, ch)
		return false
	})

	dumpGroupIDs := make(map[int]bool, len(dump.Groups))
	mismatchedGroups := make(map[int]bool)
	var selectedGroupRows []int
	analyzeTableConflict(preview, "groups", len(dump.Groups), func(i int) bool {
		g := dump.Groups[i]
		if g.ID != 0 {
			if dumpGroupIDs[g.ID] {
				preview.InvalidRefs = append(preview.InvalidRefs, model.DBImportInvalidRef{
					Table: "groups", ID: g.ID, Desc: fmt.Sprintf("备份中分组 id=%d 重复，无法确定成员归属", g.ID),
				})
				return true
			}
			dumpGroupIDs[g.ID] = true
		}
		if local, exists := groupsByID[g.ID]; exists {
			mismatchedGroups[g.ID] = local.Name != g.Name
			return true
		}
		if _, used := groupNames[g.Name]; used {
			preview.Conflicts = append(preview.Conflicts, model.DBImportConflict{
				Table: "groups", ID: g.ID, Desc: fmt.Sprintf("分组 id=%d 名称 %q 冲突，将跳过", g.ID, g.Name),
			})
			return true
		}
		if (g.Mode != model.GroupModeFailover && g.ActiveItemID != 0) || g.RelayConfig.EmergencyItemID != 0 {
			selectedGroupRows = append(selectedGroupRows, i)
		}
		groupNames[g.Name] = struct{}{}
		if g.ID != 0 {
			groupsByID[g.ID] = g
		}
		rows := plan.rows(g.ID == 0)
		rows.groups = append(rows.groups, g)
		return false
	})

	dumpModelIDs := make(map[int]bool, len(dump.ChannelModels))
	analyzeTableConflict(preview, "channel_models", len(dump.ChannelModels), func(i int) bool {
		cm := dump.ChannelModels[i]
		if cm.ID != 0 && dumpModelIDs[cm.ID] {
			preview.InvalidRefs = append(preview.InvalidRefs, model.DBImportInvalidRef{
				Table: "channel_models", ID: cm.ID, Desc: fmt.Sprintf("备份中渠道模型 id=%d 重复，无法确定成员引用", cm.ID),
			})
			return true
		}
		dumpModelIDs[cm.ID] = true
		if local, exists := existingChannelModelByID[cm.ID]; exists {
			channelModelIdentityUsable[cm.ID] = channelModelIdentityUsable[cm.ID] && local.ChannelID == cm.ChannelID && local.Name == cm.Name
			return true
		}
		key := channelModelNaturalKey(cm)
		if conflictID, used := channelModelNatural[key]; used {
			preview.Conflicts = append(preview.Conflicts, model.DBImportConflict{
				Table: "channel_models", ID: cm.ID,
				Desc: fmt.Sprintf("渠道模型 id=%d 与 id=%d 的渠道和模型名相同，将跳过", cm.ID, conflictID),
			})
			return true
		}
		channelModelNatural[key] = cm.ID
		if !channelIdentityUsable[cm.ChannelID] {
			preview.InvalidRefs = append(preview.InvalidRefs, model.DBImportInvalidRef{
				Table: "channel_models",
				ID:    cm.ID,
				Desc:  fmt.Sprintf("渠道模型 id=%d 引用的渠道 id=%d 不存在或身份不一致", cm.ID, cm.ChannelID),
			})
		} else if cm.ID != 0 {
			channelModelIdentityUsable[cm.ID] = true
		}
		rows := plan.rows(cm.ID == 0)
		rows.channelModels = append(rows.channelModels, cm)
		return false
	})

	// --- 分组成员引用校验 ---
	changedGroups := make(map[int]bool)
	dumpItemOwners := make(map[int]int, len(dump.GroupItems))
	for _, gi := range dump.GroupItems {
		gi.RefGroupName = strings.TrimSpace(gi.RefGroupName)
		if gi.ID != 0 {
			if _, claimed := dumpItemOwners[gi.ID]; claimed {
				preview.Summary.Skipped["group_items"]++
				preview.InvalidRefs = append(preview.InvalidRefs, model.DBImportInvalidRef{
					Table: "group_items",
					ID:    gi.ID,
					Desc:  fmt.Sprintf("备份中分组成员 id=%d 重复，无法确定有效成员", gi.ID),
				})
				continue
			}
			dumpItemOwners[gi.ID] = gi.GroupID
			if _, exists := existingGroupItemIDs[gi.ID]; exists {
				preview.Summary.Skipped["group_items"]++
				continue
			}
		}
		rows := plan.rows(gi.ID == 0)
		rows.groupItems = append(rows.groupItems, gi)
		preview.Summary.New["group_items"]++
		group, exists := groupsByID[gi.GroupID]
		if !exists || mismatchedGroups[gi.GroupID] {
			preview.InvalidRefs = append(preview.InvalidRefs, model.DBImportInvalidRef{
				Table: "group_items",
				ID:    gi.ID,
				Desc:  fmt.Sprintf("分组成员 id=%d 所属分组 id=%d 不存在或身份不一致", gi.ID, gi.GroupID),
			})
			continue
		}
		if !gi.IsGroupRef() && (gi.ChannelModelID <= 0 || gi.RefGroupName != "") {
			preview.InvalidRefs = append(preview.InvalidRefs, model.DBImportInvalidRef{
				Table: "group_items",
				ID:    gi.ID,
				Desc:  fmt.Sprintf("分组成员 id=%d 必须且只能引用一个渠道模型或分组", gi.ID),
			})
			continue
		}
		if gi.ChannelModelID != 0 && !channelModelIdentityUsable[gi.ChannelModelID] {
			preview.InvalidRefs = append(preview.InvalidRefs, model.DBImportInvalidRef{
				Table: "group_items",
				ID:    gi.ID,
				Desc:  fmt.Sprintf("分组成员 id=%d 引用的渠道模型 id=%d 不存在或身份不一致", gi.ID, gi.ChannelModelID),
			})
		}
		if refName := gi.RefGroupName; refName != "" {
			if _, ok := groupNames[refName]; !ok {
				preview.InvalidRefs = append(preview.InvalidRefs, model.DBImportInvalidRef{
					Table: "group_items",
					ID:    gi.ID,
					Desc:  fmt.Sprintf("分组成员 id=%d 引用的分组 %q 不存在", gi.ID, refName),
				})
			}
		}
		group.Items = append(group.Items, gi)
		groupsByID[gi.GroupID] = group
		changedGroups[gi.GroupID] = true
	}
	for id := range changedGroups {
		if err := validateGroupItemDuplicates(groupsByID[id].Items); err != nil {
			preview.InvalidRefs = append(preview.InvalidRefs, model.DBImportInvalidRef{
				Table: "groups", ID: id, Desc: fmt.Sprintf("分组 id=%d 存在重复成员: %v", id, err),
			})
		}
	}
	ownsImportedItem := func(groupID, itemID int) bool {
		_, skipped := existingGroupItemIDs[itemID]
		return !skipped && groupID > 0 && itemID > 0 && dumpItemOwners[itemID] == groupID
	}
	for _, row := range selectedGroupRows {
		g := dump.Groups[row]
		if g.Mode != model.GroupModeFailover && g.ActiveItemID != 0 && !ownsImportedItem(g.ID, g.ActiveItemID) {
			preview.InvalidRefs = append(preview.InvalidRefs, model.DBImportInvalidRef{
				Table: "groups",
				ID:    g.ID,
				Desc:  fmt.Sprintf("手动分组 id=%d 的生效成员 id=%d 不属于该分组或导入后不可用", g.ID, g.ActiveItemID),
			})
		}
		if id := g.RelayConfig.EmergencyItemID; id != 0 && !ownsImportedItem(g.ID, id) {
			preview.InvalidRefs = append(preview.InvalidRefs, model.DBImportInvalidRef{
				Table: "groups",
				ID:    g.ID,
				Desc:  fmt.Sprintf("分组 id=%d 的紧急兜底成员 id=%d 不属于该分组或导入后不可用", g.ID, id),
			})
		}
	}

	cycles, err := groupReferenceIssues(groupsByID)
	preview.Cycles = cycles
	if err != nil {
		preview.InvalidRefs = append(preview.InvalidRefs, model.DBImportInvalidRef{Table: "groups", Desc: err.Error()})
	}

	// --- API Key 领域校验与唯一性 ---
	// 现行导出的 API Key 是明文。精确 "****" 只来自旧文件或手改, 不能当可用密钥导入。
	// 其余 Key 沿用创建/更新接口的 validateAPIKeyCustom 最小长度规则。
	dumpAPIKeyValues := make(map[string]int, len(dump.APIKeys))
	for _, ak := range dump.APIKeys {
		if ak.APIKey == "****" {
			preview.InvalidRefs = append(preview.InvalidRefs, model.DBImportInvalidRef{
				Table: "api_keys",
				ID:    ak.ID,
				Desc:  "API key 已脱敏(****)，无法作为可用密钥导入；请在导入后重新生成或编辑该 Key",
			})
			continue
		}
		if err := validateAPIKeyCustom(ak.APIKey); err != nil {
			preview.SettingsIssues = append(preview.SettingsIssues,
				fmt.Sprintf("API key id=%d 校验失败: %v", ak.ID, err))
			continue
		}
		if prevID, dup := dumpAPIKeyValues[ak.APIKey]; dup {
			preview.InvalidRefs = append(preview.InvalidRefs, model.DBImportInvalidRef{
				Table: "api_keys",
				ID:    ak.ID,
				Desc:  fmt.Sprintf("API key 明文与 dump 内 id=%d 重复", prevID),
			})
		} else {
			dumpAPIKeyValues[ak.APIKey] = ak.ID
		}
	}

	analyzeTableConflict(preview, "api_keys", len(dump.APIKeys), func(i int) bool {
		ak := dump.APIKeys[i]
		if _, ok := existingAPIKeys.byID[ak.ID]; ok && ak.ID != 0 {
			return true
		}
		if _, valClash := existingAPIKeys.byKey[ak.APIKey]; valClash {
			preview.Conflicts = append(preview.Conflicts, model.DBImportConflict{
				Table: "api_keys", ID: ak.ID,
				Desc: fmt.Sprintf("API key id=%d 明文与现存 key 冲突, 将跳过", ak.ID),
			})
			return true
		}
		existingAPIKeys.byID[ak.ID] = ak
		rows := plan.rows(ak.ID == 0)
		rows.apiKeys = append(rows.apiKeys, ak)
		return false
	})
	// client_stats: 以 IP 为主键, DO NOTHING。
	analyzeTableConflict(preview, "client_stats", len(dump.ClientStats), func(i int) bool {
		stat := dump.ClientStats[i]
		if _, exists := existingClientStatIPs[stat.IP]; exists {
			return true
		}
		existingClientStatIPs[stat.IP] = struct{}{}
		plan.clientStats = append(plan.clientStats, stat)
		return false
	})
	// usage_buckets: 以 ID 为主键, 同时有 (bucket_at, model_name) 唯一键, DO NOTHING 均为冲突跳过。
	analyzeTableConflict(preview, "usage_buckets", len(dump.UsageBuckets), func(i int) bool {
		ub := dump.UsageBuckets[i]
		if _, exists := existingUsageBucketIDs[ub.ID]; ub.ID != 0 && exists {
			return true
		}
		key := usageBucketNaturalKey(ub)
		if conflictID, naturalDup := existingUsageBucketNatural[key]; naturalDup {
			preview.Conflicts = append(preview.Conflicts, model.DBImportConflict{
				Table: "usage_buckets", ID: int(ub.ID),
				Desc: fmt.Sprintf("用量桶 id=%d 的 (bucket_at=%s, model_name=%q) 与 id=%d 唯一键冲突，将跳过", ub.ID, ub.BucketAt.Format(time.RFC3339), ub.ModelName, conflictID),
			})
			return true
		}
		existingUsageBucketIDs[ub.ID] = struct{}{}
		existingUsageBucketNatural[key] = ub.ID
		rows := plan.rows(ub.ID == 0)
		rows.usageBuckets = append(rows.usageBuckets, ub)
		return false
	})
	// settings 按 key upsert: 已存在的 key 计为 Updated, 否则 New。
	settings := omitUnrestorableSettings(settingsFiltered)
	if skipped := len(settingsFiltered) - len(settings); skipped > 0 {
		preview.Summary.Skipped["settings"] = int64(skipped)
	}
	for _, s := range settings {
		if _, exists := existingSettingKeys[string(s.Key)]; exists {
			preview.Summary.Updated["settings"]++
		} else {
			preview.Summary.New["settings"]++
		}
	}

	// --- 排序冲突与无效引用, 保证输出稳定 ---
	sort.Slice(preview.Conflicts, func(i, j int) bool {
		if preview.Conflicts[i].Table != preview.Conflicts[j].Table {
			return preview.Conflicts[i].Table < preview.Conflicts[j].Table
		}
		return preview.Conflicts[i].ID < preview.Conflicts[j].ID
	})
	sort.Slice(preview.InvalidRefs, func(i, j int) bool {
		if preview.InvalidRefs[i].Table != preview.InvalidRefs[j].Table {
			return preview.InvalidRefs[i].Table < preview.InvalidRefs[j].Table
		}
		return preview.InvalidRefs[i].ID < preview.InvalidRefs[j].ID
	})

	preview.CanImport = len(preview.SettingsIssues) == 0 &&
		len(preview.InvalidRefs) == 0 &&
		len(preview.Cycles) == 0
	plan.settings = settings
	return plan, nil
}

// channelModelNaturalKey 组装 channel_models 表的 (channel_id, name) 唯一键。
func channelModelNaturalKey(cm model.ChannelModel) string {
	return fmt.Sprintf("%d\x00%s", cm.ChannelID, cm.Name)
}

// usageBucketNaturalKey 组装 usage_buckets 表的 (bucket_at, model_name) 唯一键。
// 时间先按纳秒格式化, 保证与数据库时间戳比较时仅同一时刻才视为重复。
func usageBucketNaturalKey(ub model.UsageBucket) string {
	return fmt.Sprintf("%s\x00%s", ub.BucketAt.UTC().Format(time.RFC3339Nano), ub.ModelName)
}

// analyzeTableConflict 统计单表的新增/跳过行数; exists 返回 true 表示该行因主键或唯一键冲突将跳过。
func analyzeTableConflict(preview *model.DBImportPreview, table string, count int, exists func(i int) bool) {
	for i := 0; i < count; i++ {
		if exists(i) {
			preview.Summary.Skipped[table]++
		} else {
			preview.Summary.New[table]++
		}
	}
}

// 渠道批量写入受参数上限约束。
const batchSize = 1000

func createDoNothing[T any](tx *gorm.DB, rows []T) (int64, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	result := tx.Clauses(clause.OnConflict{DoNothing: true}).CreateInBatches(&rows, batchSize)
	return result.RowsAffected, result.Error
}

// createUpsertAll 按指定冲突列执行 upsert。保留为通用工具; 导入路径已统一为 DO NOTHING。
func createUpsertAll[T any](tx *gorm.DB, rows []T, columns []clause.Column) (int64, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	result := tx.Clauses(clause.OnConflict{
		Columns:   columns,
		UpdateAll: true,
	}).CreateInBatches(&rows, batchSize)
	return result.RowsAffected, result.Error
}

// sealSettingsForDB 加密导入设置中仍会落库的敏感列(目前是 header_templates)。
// auth_jwt_secret、proxy_url、proxy_pool 在调用前已被滤掉。
func sealSettingsForDB(rows []model.Setting) ([]model.Setting, error) {
	if len(rows) == 0 {
		return rows, nil
	}
	stored := make([]model.Setting, len(rows))
	for i, row := range rows {
		stored[i] = row
		sealed, err := sealSettingValue(row.Key, row.Value)
		if err != nil {
			return nil, err
		}
		stored[i].Value = sealed
	}
	return stored, nil
}

func createUpsertSettings(tx *gorm.DB, rows []model.Setting) (int64, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	result := tx.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "key"}},
		DoUpdates: clause.AssignmentColumns([]string{"value"}),
	}).Create(&rows)
	return result.RowsAffected, result.Error
}

// filterSecretSettings 过滤掉仅内部管理的设置项(如 JWT 密钥), 防止其随备份导出或导入覆盖
func filterSecretSettings(rows []model.Setting) []model.Setting {
	filtered := make([]model.Setting, 0, len(rows))
	for _, row := range rows {
		switch row.Key {
		case model.SettingKeyAuthJWTSecret, model.SettingKeyProxyURL, model.SettingKeyProxyPool:
			continue
		}
		filtered = append(filtered, row)
	}
	return filtered
}
