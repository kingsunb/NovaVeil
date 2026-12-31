package handlers

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/log"
	"github.com/gin-gonic/gin"
	"github.com/kingsunb/NovaVeil/internal/helper"
	"github.com/kingsunb/NovaVeil/internal/model"
	"github.com/kingsunb/NovaVeil/internal/op"
	"github.com/kingsunb/NovaVeil/internal/relay"
	"github.com/kingsunb/NovaVeil/internal/server/middleware"
	"github.com/kingsunb/NovaVeil/internal/server/resp"
	"github.com/kingsunb/NovaVeil/internal/server/router"
	"github.com/kingsunb/NovaVeil/internal/task"
)

func init() {
	router.NewGroupRouter("/api/v1/setting").
		Use(middleware.Auth()).
		AddRoute(
			router.NewRoute("/list", http.MethodGet).
				Handle(getSettingList),
		).
		AddRoute(
			router.NewRoute("/get", http.MethodGet).
				Handle(getSetting),
		).
		AddRoute(
			router.NewRoute("/header-templates/secret", http.MethodPost).
				Handle(getHeaderTemplateSecret),
		).
		AddRoute(
			router.NewRoute("/set", http.MethodPost).
				Use(middleware.RequireJSON()).
				Handle(setSetting),
		).
		AddRoute(
			router.NewRoute("/codex-version", http.MethodGet).
				Handle(getCodexVersionStatus),
		).
		AddRoute(
			router.NewRoute("/codex-version/check", http.MethodPost).
				Handle(checkCodexVersion),
		).
		AddRoute(
			router.NewRoute("/codex-version/apply", http.MethodPost).
				Handle(applyCodexVersion),
		).
		AddRoute(
			router.NewRoute("/codex-version/auto-sync", http.MethodPost).
				Use(middleware.RequireJSON()).
				Handle(setCodexVersionAutoSync),
		).
		AddRoute(
			router.NewRoute("/token-density/list", http.MethodGet).
				Handle(listTokenDensities),
		).
		AddRoute(
			router.NewRoute("/token-density/delete", http.MethodPost).
				Use(middleware.RequireJSON()).
				Handle(deleteTokenDensity),
		).
		AddRoute(
			router.NewRoute("/token-density/clear", http.MethodPost).
				Handle(clearTokenDensities),
		).
		AddRoute(
			router.NewRoute("/export", http.MethodPost).
				Handle(exportDB),
		).
		AddRoute(
			router.NewRoute("/import", http.MethodPost).
				Handle(importDB),
		)
}

func getSettingList(c *gin.Context) {
	settings, err := op.SettingList(c.Request.Context())
	if err != nil {
		resp.Error(c, http.StatusInternalServerError, err.Error())
		return
	}
	resp.Success(c, settings)
}

// 返回头模板明文。
func getHeaderTemplateSecret(c *gin.Context) {
	resp.NoStore(c)
	log.Warnf("header template reveal ip=%s", c.ClientIP())
	value, err := op.SettingGetString(model.SettingKeyHeaderTemplates)
	if err != nil {
		resp.Error(c, http.StatusInternalServerError, err.Error())
		return
	}
	resp.Success(c, gin.H{"value": value})
}

type tokenDensityDeleteRequest struct {
	ChannelID int    `json:"channel_id" binding:"required"`
	Model     string `json:"model" binding:"required"`
}

// listTokenDensities 返回密度列表。
func listTokenDensities(c *gin.Context) {
	rows, err := op.TokenDensityList(c.Request.Context())
	if err != nil {
		resp.Error(c, http.StatusInternalServerError, err.Error())
		return
	}
	resp.Success(c, rows)
}

// deleteTokenDensity 删除密度并清缓存。
func deleteTokenDensity(c *gin.Context) {
	var req tokenDensityDeleteRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		resp.Error(c, http.StatusBadRequest, "请求参数错误")
		return
	}
	if err := op.TokenDensityDelete(c.Request.Context(), req.ChannelID, req.Model); err != nil {
		resp.Error(c, http.StatusInternalServerError, err.Error())
		return
	}
	resp.Success(c, nil)
}

// clearTokenDensities 清空密度并清缓存。
func clearTokenDensities(c *gin.Context) {
	if err := op.TokenDensityClear(c.Request.Context()); err != nil {
		resp.Error(c, http.StatusInternalServerError, err.Error())
		return
	}
	resp.Success(c, nil)
}

// getSetting 按 key 返回单条配置项（web-next RetentionField 等场景需要）。
// 与 list 的差别：单条响应对前端 useQuery 更友好（一个 key 一个 query，
// 不传整个 map）；未配置的 key 返回 404 + 「setting not found」，让前端能区分
// 「未设置」与「已设为 0」。
func getSetting(c *gin.Context) {
	key := strings.TrimSpace(c.Query("key"))
	if key == "" {
		resp.Error(c, http.StatusBadRequest, "缺少 key 参数")
		return
	}
	value, err := op.SettingGetStringMasked(model.SettingKey(key))
	if err != nil {
		resp.Error(c, http.StatusNotFound, err.Error())
		return
	}
	resp.Success(c, model.Setting{
		Key:   model.SettingKey(key),
		Value: value,
	})
}

// maxSyncLLMIntervalHours 同步间隔上限(一年): 超过会溢出 time.Duration 且无运维意义。
const maxSyncLLMIntervalHours = 8760

func setSetting(c *gin.Context) {
	var setting model.Setting
	if err := c.ShouldBindJSON(&setting); err != nil {
		resp.Error(c, http.StatusBadRequest, err.Error())
		return
	}
	if setting.Key == model.SettingKeyMaskConfig {
		resp.Error(c, http.StatusBadRequest, "请通过 /api/v1/mask/config 携带最新版本保存脱敏配置")
		return
	}
	if setting.Key == model.SettingKeyCodexVersionState {
		resp.Error(c, http.StatusBadRequest, "请通过 /api/v1/setting/codex-version 接口更新 Codex 版本状态")
		return
	}
	if setting.Key == model.SettingKeyCodexVersionAutoSync {
		resp.Error(c, http.StatusBadRequest, "请通过 /api/v1/setting/codex-version/auto-sync 接口更新 Codex 自动同步开关")
		return
	}
	if err := setting.Validate(); err != nil {
		resp.Error(c, http.StatusBadRequest, err.Error())
		return
	}
	// 同步间隔写库前校验: 0/负值会让任务注册直接删除且运行期无法恢复,
	// 超大值乘 time.Hour 会整型溢出成负间隔, 一旦落库重启后依旧生效。
	if setting.Key == model.SettingKeySyncLLMInterval {
		if hours, err := strconv.Atoi(setting.Value); err != nil || hours < 1 || hours > maxSyncLLMIntervalHours {
			resp.Error(c, http.StatusBadRequest, "sync_llm_interval 需为 1-8760 之间的整数(小时)")
			return
		}
	}
	if err := op.SettingSetString(setting.Key, setting.Value); err != nil {
		// 未知 key 或设置项不存在属于客户端错误, 返回 400 而非 500。
		errMsg := err.Error()
		if strings.Contains(errMsg, "不存在") || strings.Contains(errMsg, "not found") {
			resp.Error(c, http.StatusBadRequest, errMsg)
			return
		}
		resp.Error(c, http.StatusInternalServerError, errMsg)
		return
	}
	switch setting.Key {
	case model.SettingKeySyncLLMInterval:
		hours, _ := strconv.Atoi(setting.Value)
		task.Update(string(setting.Key), time.Duration(hours)*time.Hour)
	}
	resp.Success(c, setting)
}

func getCodexVersionStatus(c *gin.Context) {
	status, err := op.CodexVersionStatusGet()
	if err != nil {
		resp.Error(c, http.StatusInternalServerError, err.Error())
		return
	}
	resp.Success(c, status)
}

func checkCodexVersion(c *gin.Context) {
	status, err := helper.CheckCodexVersion(c.Request.Context())
	if err != nil {
		resp.ErrorExposed(c, http.StatusBadGateway, err.Error())
		return
	}
	resp.Success(c, status)
}

func applyCodexVersion(c *gin.Context) {
	status, err := op.CodexVersionApplyLatest()
	if err != nil {
		statusCode := http.StatusInternalServerError
		if errors.Is(err, op.ErrCodexLatestVersionUnavailable) {
			statusCode = http.StatusBadRequest
		}
		resp.Error(c, statusCode, err.Error())
		return
	}
	resp.Success(c, status)
}

func setCodexVersionAutoSync(c *gin.Context) {
	var request struct {
		Enabled *bool `json:"enabled" binding:"required"`
	}
	if err := c.ShouldBindJSON(&request); err != nil {
		resp.Error(c, http.StatusBadRequest, resp.ErrInvalidJSON)
		return
	}
	status, err := op.CodexVersionSetAutoSync(*request.Enabled)
	if err != nil {
		resp.Error(c, http.StatusInternalServerError, err.Error())
		return
	}
	resp.Success(c, status)
}

func exportDB(c *gin.Context) {
	resp.NoStore(c)
	log.Warnf("database export ip=%s", c.ClientIP())
	dump, err := op.DBExportAll(c.Request.Context())
	if err != nil {
		resp.Error(c, http.StatusInternalServerError, err.Error())
		return
	}

	body, err := encodeDBDump(dump)
	if err != nil {
		status := http.StatusInternalServerError
		var invalid *op.DBImportValidationError
		switch {
		case errors.Is(err, errDBImportTooLarge):
			status = http.StatusRequestEntityTooLarge
		case errors.As(err, &invalid):
			status = http.StatusUnprocessableEntity
		}
		resp.Error(c, status, err.Error())
		return
	}
	c.Header("Content-Disposition", "attachment; filename=\"novaveil-export-"+time.Now().Format("20060102150405")+".json\"")
	c.Data(http.StatusOK, "application/json", body)
}

const (
	maxDBImportBodyBytes      = 128 * 1024 * 1024
	maxDBImportConfigObjects  = 100_000
	maxDBImportHistoryObjects = 1_000_000
	maxMultipartOverhead      = 1 << 20
)

var errDBImportTooLarge = errors.New("备份超过限制（单文件 128 MiB、配置 10 万条、历史统计 100 万条），请使用数据库原生备份")

func encodeDBDump(dump *model.DBDump) ([]byte, error) {
	if err := validateDBDumpLimits(dump); err != nil {
		return nil, err
	}
	body, err := json.Marshal(dump)
	if err != nil {
		return nil, fmt.Errorf("编码数据库备份失败: %w", err)
	}
	if len(body) > maxDBImportBodyBytes {
		return nil, errDBImportTooLarge
	}
	if err := op.ValidateExportConfig(dump); err != nil {
		return nil, fmt.Errorf("备份无法在空库恢复，请修正配置或使用数据库原生备份: %w", err)
	}
	return body, nil
}

func importDB(c *gin.Context) {
	params, err := url.ParseQuery(c.Request.URL.RawQuery)
	if err != nil {
		resp.Error(c, http.StatusBadRequest, "导入查询参数格式无效")
		return
	}
	var dryRun bool
	if values, ok := params["dry_run"]; ok {
		if len(values) != 1 {
			resp.Error(c, http.StatusBadRequest, "dry_run 只能指定一次")
			return
		}
		dryRun, err = strconv.ParseBool(values[0])
		if err != nil {
			resp.Error(c, http.StatusBadRequest, "dry_run 必须是布尔值")
			return
		}
	}
	var dump model.DBDump

	if strings.Contains(c.GetHeader("Content-Type"), "multipart/form-data") {
		// 文件与表单封装分别限长。
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxDBImportBodyBytes+maxMultipartOverhead)
		fh, err := c.FormFile("file")
		if err != nil {
			var maxBytesErr *http.MaxBytesError
			if errors.As(err, &maxBytesErr) {
				resp.Error(c, http.StatusRequestEntityTooLarge, errDBImportTooLarge.Error())
			} else {
				resp.Error(c, http.StatusBadRequest, "缺少上传文件字段 file")
			}
			return
		}
		f, err := fh.Open()
		if err != nil {
			resp.Error(c, http.StatusBadRequest, err.Error())
			return
		}
		defer f.Close()
		body, err := io.ReadAll(io.LimitReader(f, maxDBImportBodyBytes+1))
		if err != nil {
			resp.Error(c, http.StatusBadRequest, err.Error())
			return
		}
		if int64(len(body)) > maxDBImportBodyBytes {
			resp.Error(c, http.StatusRequestEntityTooLarge, errDBImportTooLarge.Error())
			return
		}
		if err := decodeDBDump(body, &dump); err != nil {
			resp.Error(c, http.StatusBadRequest, err.Error())
			return
		}
	} else {
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxDBImportBodyBytes)
		body, err := io.ReadAll(c.Request.Body)
		if err != nil {
			var maxBytesErr *http.MaxBytesError
			if errors.As(err, &maxBytesErr) {
				resp.Error(c, http.StatusRequestEntityTooLarge, errDBImportTooLarge.Error())
			} else {
				resp.Error(c, http.StatusBadRequest, err.Error())
			}
			return
		}
		if int64(len(body)) > maxDBImportBodyBytes {
			resp.Error(c, http.StatusRequestEntityTooLarge, errDBImportTooLarge.Error())
			return
		}
		if err := decodeDBDump(body, &dump); err != nil {
			resp.Error(c, http.StatusBadRequest, err.Error())
			return
		}
	}

	if err := validateDBDumpLimits(&dump); err != nil {
		resp.Error(c, http.StatusRequestEntityTooLarge, err.Error())
		return
	}

	// dry-run: 仅预检不写入, 返回新增/跳过/冲突/无效引用/校验问题供确认。
	if dryRun {
		preview, err := op.DBImportPreview(c.Request.Context(), &dump)
		if err != nil {
			resp.Error(c, http.StatusBadRequest, err.Error())
			return
		}
		resp.Success(c, preview)
		return
	}

	result, err := op.DBImportIncremental(c.Request.Context(), &dump)
	if err != nil {
		// 校验失败时返回预检详情, 让前端展示具体问题而非笼统的 400。
		var valErr *op.DBImportValidationError
		if errors.As(err, &valErr) {
			resp.Error(c, http.StatusBadRequest, valErr.Error())
			return
		}
		resp.Error(c, http.StatusBadRequest, err.Error())
		return
	}

	// 补齐导入后的其他运行时缓存。
	// 失败时 DB 已提交但运行态部分旧, 返回 500 让运维感知并手动重建缓存。
	if err := op.InitCache(); err != nil {
		resp.Error(c, http.StatusInternalServerError, fmt.Sprintf("数据库已提交但缓存刷新失败, 请手动重启或重试: %v", err))
		return
	}

	// 应用任务副作用: 导入的设置若包含同步间隔, 更新运行期任务调度。
	applyImportedSettingSideEffects(&dump)

	// 仅新建渠道需要清理旧编号状态。
	for _, channelID := range result.ImportedChannelIDs {
		relay.CleanupChannelKeyState(channelID)
	}

	resp.Success(c, result)
}

func validateDBDumpLimits(dump *model.DBDump) error {
	if dump == nil {
		return nil
	}
	configObjects := len(dump.Channels) + len(dump.Groups) + len(dump.ChannelModels) + len(dump.GroupItems) + len(dump.Settings) + len(dump.APIKeys)
	historyObjects := len(dump.ClientStats) + len(dump.UsageBuckets)
	if configObjects > maxDBImportConfigObjects || historyObjects > maxDBImportHistoryObjects {
		return errDBImportTooLarge
	}
	return nil
}

func decodeDBDump(body []byte, dump *model.DBDump) error {
	var input struct {
		model.DBDump
		Data *model.DBDump `json:"data"`
	}
	if err := json.Unmarshal(body, &input); err != nil {
		return err
	}
	// 兼容旧版响应包装。
	if input.Data != nil {
		if hasDumpFields(&input.DBDump) {
			return errors.New("备份不能同时包含顶层数据和 data 包装")
		}
		input.DBDump = *input.Data
	}
	if !hasDumpFields(&input.DBDump) {
		return errors.New("未找到有效的备份版本或数据表")
	}
	*dump = input.DBDump
	return nil
}

func hasDumpFields(dump *model.DBDump) bool {
	return dump.Version != 0 || dump.Channels != nil || dump.Groups != nil ||
		dump.ChannelModels != nil || dump.GroupItems != nil || dump.Settings != nil ||
		dump.APIKeys != nil || dump.ClientStats != nil || dump.UsageBuckets != nil
}

// applyImportedSettingSideEffects 对导入的设置应用与正常写接口相同的运行期副作用。
// 目前仅 sync_llm_interval 需要更新任务调度; 其余设置在 InitCache 刷新缓存时自然生效。
func applyImportedSettingSideEffects(dump *model.DBDump) {
	for _, s := range dump.Settings {
		if s.Key != model.SettingKeySyncLLMInterval {
			continue
		}
		hours, err := strconv.Atoi(s.Value)
		if err != nil || hours < 1 || hours > maxSyncLLMIntervalHours {
			continue // 导入校验已拒绝非法值, 此处防御性跳过
		}
		task.Update(string(s.Key), time.Duration(hours)*time.Hour)
	}
}
