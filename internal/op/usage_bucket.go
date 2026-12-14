package op

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/charmbracelet/log"
	"github.com/kingsunb/NovaVeil/internal/db"
	"github.com/kingsunb/NovaVeil/internal/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// 用量分桶: 请求终态把 token 用量 UPSERT 累加到 (UTC 小时 × 上游模型) 一行,
// 一张表同时支撑主页趋势图、模型用量 Top 与总量 KPI。桶粒度取小时:
// 24h 档 1 小时/点, 7d 档 6 小时/点(28 点), 30d 档 24 小时/点(30 点)。

// UsageBucketHour 桶粒度; 导出供测试与未来按日归档扩展使用。
const UsageBucketHour = time.Hour

// usageBucketNow 取桶时钟; 可注入以便测试冻结时间(参照 conversationDiskHasRoom 模式)。
var usageBucketNow = time.Now

const (
	usageBucketQueueCapacity = 4096
	usageBucketBatchSize     = 100
	usageBucketFlushInterval = 500 * time.Millisecond
)

type usageBucketKey struct {
	bucketAt  time.Time
	modelName string
}

type usageBucketWriter struct {
	mu       sync.Mutex
	stopped  bool
	queue    chan model.UsageBucket
	stopCh   chan struct{}
	doneCh   chan struct{}
	stopOnce sync.Once
	errMu    sync.Mutex
	lastErr  error
}

var (
	usageWriterMu sync.Mutex
	usageWriter   *usageBucketWriter
	usageFallback atomic.Int64
)

// StartUsageBucketWriter 启动后台用量写协程, 重复调用无副作用。
func StartUsageBucketWriter() {
	usageWriterMu.Lock()
	defer usageWriterMu.Unlock()
	if usageWriter != nil {
		return
	}
	writer := &usageBucketWriter{
		queue:  make(chan model.UsageBucket, usageBucketQueueCapacity),
		stopCh: make(chan struct{}),
		doneCh: make(chan struct{}),
	}
	usageWriter = writer
	go writer.run()
}

// StopUsageBucketWriter 停止写协程并排空队列, 超时返回 ctx 错误。
func StopUsageBucketWriter(ctx context.Context) error {
	usageWriterMu.Lock()
	writer := usageWriter
	usageWriter = nil
	usageWriterMu.Unlock()
	if writer == nil {
		return nil
	}
	return writer.stop(ctx)
}

// UsageBucketFallbackCount 返回满队列回退次数。
func UsageBucketFallbackCount() int64 {
	return usageFallback.Load()
}

func (w *usageBucketWriter) stop(ctx context.Context) error {
	w.mu.Lock()
	w.stopped = true
	w.mu.Unlock()
	w.stopOnce.Do(func() { close(w.stopCh) })
	select {
	case <-w.doneCh:
		w.errMu.Lock()
		defer w.errMu.Unlock()
		return w.lastErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (w *usageBucketWriter) setLastErr(err error) {
	w.errMu.Lock()
	w.lastErr = err
	w.errMu.Unlock()
}

func (w *usageBucketWriter) enqueue(bucket model.UsageBucket) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopped {
		return false
	}
	select {
	case w.queue <- bucket:
		return true
	default:
		fallbacks := usageFallback.Add(1)
		if fallbacks == 1 || fallbacks%1000 == 0 {
			log.Warnf("usage bucket queue full, falling back to synchronous writes (%d records)", fallbacks)
		}
		return false
	}
}

func (w *usageBucketWriter) run() {
	defer close(w.doneCh)
	ticker := time.NewTicker(usageBucketFlushInterval)
	defer ticker.Stop()
	pending := make(map[usageBucketKey]model.UsageBucket)
	flush := func() {
		if len(pending) == 0 {
			return
		}
		gormDB := db.GetDB()
		if gormDB == nil {
			w.setLastErr(fmt.Errorf("usage bucket flush: database not initialized"))
			return
		}
		buckets := make([]model.UsageBucket, 0, len(pending))
		for _, bucket := range pending {
			buckets = append(buckets, bucket)
		}
		if err := writeUsageBuckets(gormDB, buckets); err != nil {
			log.Warnf("flush usage buckets failed, will retry: %v", err)
			w.setLastErr(err)
			return
		}
		clear(pending)
		w.setLastErr(nil)
	}
	for {
		select {
		case bucket := <-w.queue:
			mergeUsageBucket(pending, bucket)
			if len(pending) >= usageBucketBatchSize {
				flush()
			}
		case <-ticker.C:
			flush()
		case <-w.stopCh:
			for {
				select {
				case bucket := <-w.queue:
					mergeUsageBucket(pending, bucket)
				default:
					flush()
					return
				}
			}
		}
	}
}

func enqueueUsageBucket(bucket model.UsageBucket) bool {
	usageWriterMu.Lock()
	writer := usageWriter
	usageWriterMu.Unlock()
	if writer == nil {
		return false
	}
	return writer.enqueue(bucket)
}

func mergeUsageBucket(pending map[usageBucketKey]model.UsageBucket, delta model.UsageBucket) {
	key := usageBucketKey{bucketAt: delta.BucketAt, modelName: delta.ModelName}
	current := pending[key]
	current.BucketAt = delta.BucketAt
	current.ModelName = delta.ModelName
	current.InputTokens += delta.InputTokens
	current.OutputTokens += delta.OutputTokens
	current.ReasoningTokens += delta.ReasoningTokens
	current.CachedTokens += delta.CachedTokens
	current.Cost += delta.Cost
	current.DurationMs += delta.DurationMs
	current.RequestCount += delta.RequestCount
	current.ErrorCount += delta.ErrorCount
	pending[key] = current
}

func writeUsageBuckets(gormDB *gorm.DB, buckets []model.UsageBucket) error {
	return gormDB.Transaction(func(tx *gorm.DB) error {
		for i := range buckets {
			if err := upsertUsageBucket(tx, &buckets[i]); err != nil {
				return err
			}
		}
		return nil
	})
}

func upsertUsageBucket(gormDB *gorm.DB, bucket *model.UsageBucket) error {
	add := func(name string, delta any) clause.Expr {
		return gorm.Expr("? + ?", clause.Column{Table: clause.CurrentTable, Name: name}, delta)
	}
	return gormDB.Clauses(clause.OnConflict{
		Columns: []clause.Column{
			{Name: "bucket_at"},
			{Name: "model_name"},
		},
		DoUpdates: clause.Assignments(map[string]any{
			"input_tokens":     add("input_tokens", bucket.InputTokens),
			"output_tokens":    add("output_tokens", bucket.OutputTokens),
			"reasoning_tokens": add("reasoning_tokens", bucket.ReasoningTokens),
			"cached_tokens":    add("cached_tokens", bucket.CachedTokens),
			"cost":             add("cost", bucket.Cost),
			"duration_ms":      add("duration_ms", bucket.DurationMs),
			"request_count":    add("request_count", bucket.RequestCount),
			"error_count":      add("error_count", bucket.ErrorCount),
		}),
	}).Create(bucket).Error
}

// RecordUsageBucket 累加一次请求用量到小时桶。
// 跳过无 DB/空模型/双零; 负值钳零。
// 队列未启动或已满时同步落库。
func RecordUsageBucket(targetModel string, input, output, reasoning, cached int64, cost float64, durationMs int64) {
	gormDB := db.GetDB()
	if gormDB == nil || targetModel == "" || (input <= 0 && output <= 0) {
		return
	}
	if input < 0 {
		input = 0
	}
	if output < 0 {
		output = 0
	}
	if reasoning < 0 {
		reasoning = 0
	}
	if cached < 0 {
		cached = 0
	}
	if durationMs < 0 {
		durationMs = 0
	}
	if cost < 0 {
		cost = 0
	}
	if input == 0 && output == 0 {
		return
	}
	bucket := model.UsageBucket{
		BucketAt:        usageBucketNow().UTC().Truncate(UsageBucketHour),
		ModelName:       targetModel,
		InputTokens:     input,
		OutputTokens:    output,
		ReasoningTokens: reasoning,
		CachedTokens:    cached,
		Cost:            cost,
		DurationMs:      durationMs,
		RequestCount:    1,
	}
	if enqueueUsageBucket(bucket) {
		return
	}
	if err := upsertUsageBucket(gormDB, &bucket); err != nil {
		log.Warnf("record usage bucket failed: %v", err)
	}
}

// UsageTrendPoint 趋势图单点: t 为采样区间起点(Unix 毫秒), in/out 为该区间
// 全部模型的 token 合计。
type UsageTrendPoint struct {
	T   int64 `json:"t"`
	In  int64 `json:"in"`
	Out int64 `json:"out"`
}

// usageWindow 各 range 档位的聚合参数: 窗口总时长与单点步长。
type usageWindow struct {
	span time.Duration // 窗口总时长
	step time.Duration // 单点覆盖的桶时长
}

func (w usageWindow) bounds() (time.Time, time.Time) {
	end := usageBucketNow().UTC().Truncate(UsageBucketHour).Add(UsageBucketHour)
	return end.Add(-w.span), end
}

var usageWindows = map[string]usageWindow{
	"24h":     {span: 24 * time.Hour, step: time.Hour},
	"7d":      {span: 7 * 24 * time.Hour, step: 6 * time.Hour},
	"30d":     {span: 30 * 24 * time.Hour, step: 24 * time.Hour},
	"1y":      {span: 365 * 24 * time.Hour, step: 7 * 24 * time.Hour},
	"3y":      {span: 3 * 365 * 24 * time.Hour, step: 30 * 24 * time.Hour},
	"forever": {span: 10 * 365 * 24 * time.Hour, step: 30 * 24 * time.Hour},
}

// ValidUsageRange 校验趋势查询档位, 供 handler 层 400 判定使用。
func ValidUsageRange(r string) bool {
	_, ok := usageWindows[r]
	return ok
}

// UsageTrendPoints 返回 range 档位的时间序列: 拉取窗口内的全部桶行,
// 在 Go 内存按步长聚合为 count 个点。点从窗口起点开始、到当前小时收尾,
// 末点包含仍在进行中的当前小时桶; 窗口内无数据的点输出 0, 保证 X 轴连续。
// 返回的 error 在 DB 查询失败时非 nil: 此时 points 仍为按档位填好的零值时间轴
// (保留 X 轴连续), 调用方可据此区分"窗口内无流量"(err==nil 且全零)与"统计不可用"(err!=nil)。
// 数据库未初始化(无 DB 单测环境)返回零值时间轴与 nil error, 按优雅降级处理。
func UsageTrendPoints(ctx context.Context, rangeKey string) ([]UsageTrendPoint, error) {
	window, ok := usageWindows[rangeKey]
	if !ok {
		rangeKey = "7d"
		window = usageWindows[rangeKey]
	}
	start, end := window.bounds()
	// 不足一个步长的尾段也计入。
	count := int((window.span + window.step - 1) / window.step)
	points := make([]UsageTrendPoint, count)
	for i := range points {
		points[i].T = start.Add(time.Duration(i) * window.step).UnixMilli()
	}

	gormDB := db.GetDB()
	if gormDB == nil {
		return points, nil
	}

	buckets := make([]model.UsageBucket, 0)
	err := gormDB.WithContext(ctx).
		Where("bucket_at >= ? AND bucket_at < ?", start, end).
		Find(&buckets).Error
	if err != nil {
		log.Warnf("query usage buckets failed: %v", err)
		return points, err
	}
	for _, b := range buckets {
		idx := int(b.BucketAt.Sub(start) / window.step)
		if idx < 0 || idx >= len(points) {
			return nil, fmt.Errorf("用量桶时间 %s 超出统计窗口", b.BucketAt)
		}
		points[idx].In += b.InputTokens
		points[idx].Out += b.OutputTokens
	}
	return points, nil
}

// UsageTotals 返回全表 input/output token 总和(跨全部历史, 非 24h 窗口),
// 供 now-version 的 Token KPI 使用; 空表返回零值。
// 受用量保留天数设置约束: 非 0 保留时仅聚合保留窗口内的分桶, 0(永久)聚合全量。
// DB 查询失败时返回 0/0 与非 nil error, 让调用方区分"无流量"与"统计不可用";
// 数据库未初始化返回 0/0 与 nil error, 按优雅降级处理。
func UsageTotals(ctx context.Context) (totalInput, totalOutput int64, err error) {
	gormDB := db.GetDB()
	if gormDB == nil {
		return 0, 0, nil
	}
	var row struct {
		Input  int64
		Output int64
	}
	sql := "SELECT COALESCE(SUM(input_tokens), 0) AS input, COALESCE(SUM(output_tokens), 0) AS output FROM usage_buckets"
	var args []any
	if cutoff := usageRetentionCutoff(); !cutoff.IsZero() {
		sql += " WHERE bucket_at >= ?"
		args = append(args, cutoff)
	}
	err = gormDB.WithContext(ctx).Raw(sql, args...).Scan(&row).Error
	if err != nil {
		log.Warnf("aggregate usage totals failed: %v", err)
		return 0, 0, err
	}
	return row.Input, row.Output, nil
}

// UsageWindowSince 返回 rangeKey 档位的统计下界时刻:
//   - "forever" 或非法档位返回零值时间, 调用方据此走全量口径;
//   - 其余档位与趋势图使用相同小时边界。
//
// 供 handler 层为 client_stats / error_logs 等非 usage_buckets 表计算窗口下界,
// 让 KPI 卡片共享同一时间口径。
func UsageWindowSince(rangeKey string) time.Time {
	window, ok := usageWindows[rangeKey]
	if !ok || rangeKey == "forever" {
		return time.Time{}
	}
	start, _ := window.bounds()
	return start
}

// UsageKPIsByRange 返回指定时间窗口内的 Token 用量与请求计数汇总, 供仪表盘 KPI
// 按趋势档位联动。rangeKey 为 "forever" 时不加窗口条件(全表聚合, token 口径等同
// UsageTotals, 额外返回 request_count 全表合计)。
// 其余档位与趋势图使用相同的小时桶。
// forever 仍受用量保留天数约束, 与
// UsageTotals 保持一致; 非 forever 不再叠加保留下界(表内分桶已被 UsageBucketCleanExpired
// 清理至保留窗口内, 窗口条件已隐含)。
// DB 查询失败返回零值与非 nil error, 让调用方区分"无流量"与"统计不可用";
// 数据库未初始化返回零值与 nil error, 按优雅降级处理。
func UsageKPIsByRange(ctx context.Context, rangeKey string) (input, output, requestCount int64, err error) {
	gormDB := db.GetDB()
	if gormDB == nil {
		return 0, 0, 0, nil
	}
	window, ok := usageWindows[rangeKey]
	if !ok {
		rangeKey = "forever"
		window = usageWindows[rangeKey]
	}
	var row struct {
		Input  int64
		Output int64
		ReqCnt int64
	}
	sql := "SELECT COALESCE(SUM(input_tokens), 0) AS input, COALESCE(SUM(output_tokens), 0) AS output, " +
		"COALESCE(SUM(request_count), 0) AS req_cnt FROM usage_buckets"
	var args []any
	if rangeKey != "forever" {
		start, end := window.bounds()
		sql += " WHERE bucket_at >= ? AND bucket_at < ?"
		args = append(args, start, end)
	} else if cutoff := usageRetentionCutoff(); !cutoff.IsZero() {
		// forever: 全量口径, 仅受用量保留天数约束, 与 UsageTotals 保持一致。
		sql += " WHERE bucket_at >= ?"
		args = append(args, cutoff)
	}
	err = gormDB.WithContext(ctx).Raw(sql, args...).Scan(&row).Error
	if err != nil {
		log.Warnf("aggregate usage KPIs by range failed: %v", err)
		return 0, 0, 0, err
	}
	return row.Input, row.Output, row.ReqCnt, nil
}

// UsageTotalsByModel 返回按模型聚合的 input/output 总和, 按合计降序取前 10,
// 供 now-version 的模型用量 Top 使用。
// 受用量保留天数设置约束: 非 0 保留时仅聚合保留窗口内的分桶, 0(永久)聚合全量。
// DB 查询失败时返回空切片与非 nil error, 让调用方区分"无流量"与"统计不可用";
// 数据库未初始化返回空切片与 nil error, 按优雅降级处理。
func UsageTotalsByModel(ctx context.Context) ([]ModelTokenUsage, error) {
	byModel := make([]ModelTokenUsage, 0)
	gormDB := db.GetDB()
	if gormDB == nil {
		return byModel, nil
	}
	sql := "SELECT model_name AS name, COALESCE(SUM(input_tokens), 0) AS input, COALESCE(SUM(output_tokens), 0) AS output " +
		"FROM usage_buckets GROUP BY model_name " +
		"ORDER BY (COALESCE(SUM(input_tokens), 0) + COALESCE(SUM(output_tokens), 0)) DESC LIMIT 10"
	var args []any
	if cutoff := usageRetentionCutoff(); !cutoff.IsZero() {
		sql = "SELECT model_name AS name, COALESCE(SUM(input_tokens), 0) AS input, COALESCE(SUM(output_tokens), 0) AS output " +
			"FROM usage_buckets WHERE bucket_at >= ? GROUP BY model_name " +
			"ORDER BY (COALESCE(SUM(input_tokens), 0) + COALESCE(SUM(output_tokens), 0)) DESC LIMIT 10"
		args = append(args, cutoff)
	}
	err := gormDB.WithContext(ctx).Raw(sql, args...).Scan(&byModel).Error
	if err != nil {
		log.Warnf("aggregate usage by model failed: %v", err)
		return byModel, err
	}
	return byModel, nil
}

// RecordErrorBucket 把一次业务失败累加到 (小时, 模型) 桶的 error_count。
// 与错误日志表的条数上限解耦, 供仪表盘错误 KPI 按时间窗口统计。
// 队列未启动或已满时同步落库。
func RecordErrorBucket(targetModel string) {
	gormDB := db.GetDB()
	if gormDB == nil || targetModel == "" {
		return
	}
	bucket := model.UsageBucket{
		BucketAt:   usageBucketNow().UTC().Truncate(UsageBucketHour),
		ModelName:  targetModel,
		ErrorCount: 1,
	}
	if enqueueUsageBucket(bucket) {
		return
	}
	if err := upsertUsageBucket(gormDB, &bucket); err != nil {
		log.Warnf("record error bucket failed: %v", err)
	}
}

// UsageErrorCountByRange 返回时间窗口内 error_count 合计。
func UsageErrorCountByRange(ctx context.Context, rangeKey string) (int64, error) {
	gormDB := db.GetDB()
	if gormDB == nil {
		return 0, nil
	}
	window, ok := usageWindows[rangeKey]
	if !ok {
		rangeKey = "forever"
		window = usageWindows[rangeKey]
	}
	var total int64
	sql := "SELECT COALESCE(SUM(error_count), 0) FROM usage_buckets"
	var args []any
	if rangeKey != "forever" {
		start, end := window.bounds()
		sql += " WHERE bucket_at >= ? AND bucket_at < ?"
		args = append(args, start, end)
	} else if cutoff := usageRetentionCutoff(); !cutoff.IsZero() {
		sql += " WHERE bucket_at >= ?"
		args = append(args, cutoff)
	}
	if err := gormDB.WithContext(ctx).Raw(sql, args...).Scan(&total).Error; err != nil {
		return 0, err
	}
	return total, nil
}

// UsageTotalsByModelRange 按时间窗口聚合模型用量 Top, 与 KPI 档位一致。
func UsageTotalsByModelRange(ctx context.Context, rangeKey string) ([]ModelTokenUsage, error) {
	if rangeKey == "" || rangeKey == "forever" {
		return UsageTotalsByModel(ctx)
	}
	window, ok := usageWindows[rangeKey]
	if !ok {
		return UsageTotalsByModel(ctx)
	}
	byModel := make([]ModelTokenUsage, 0)
	gormDB := db.GetDB()
	if gormDB == nil {
		return byModel, nil
	}
	start, end := window.bounds()
	sql := "SELECT model_name AS name, COALESCE(SUM(input_tokens), 0) AS input, COALESCE(SUM(output_tokens), 0) AS output " +
		"FROM usage_buckets WHERE bucket_at >= ? AND bucket_at < ? GROUP BY model_name " +
		"ORDER BY (COALESCE(SUM(input_tokens), 0) + COALESCE(SUM(output_tokens), 0)) DESC LIMIT 10"
	if err := gormDB.WithContext(ctx).Raw(sql, start, end).Scan(&byModel).Error; err != nil {
		log.Warnf("aggregate usage by model range failed: %v", err)
		return byModel, err
	}
	return byModel, nil
}

// usageRetentionDays 返回当前生效的用量分桶保留天数:
// 设置缺失或非法时回退默认值(0=永久保留); 负值按 0 处理。0 表示永久保留,
// 非 0 值受 model.UsageRetentionDaysMin 约束(校验在设置写入时拦截, 此处仅兜底)。
func usageRetentionDays() int {
	days, err := SettingGetInt(model.SettingKeyUsageRetentionDays)
	if err != nil {
		return model.DefaultUsageRetentionDays
	}
	if days < 0 {
		return 0
	}
	return days
}

// usageRetentionCutoff 返回用量保留下界时刻; 永久保留(0)返回零值时间,
// 调用方据此跳过 WHERE 子句, 保持全量聚合与历史行为一致。
func usageRetentionCutoff() time.Time {
	days := usageRetentionDays()
	if days <= 0 {
		return time.Time{}
	}
	return usageBucketNow().UTC().AddDate(0, 0, -days)
}

// UsageBucketCleanExpired 按用量保留天数设置清理过期分桶, 返回删除行数。
// 保留天数为 0(永久保留)或非法负值时不做任何清理。模式参照 ErrorLogCleanExpired。
func UsageBucketCleanExpired(ctx context.Context) (int64, error) {
	days := usageRetentionDays()
	if days <= 0 {
		return 0, nil
	}
	cutoff := usageBucketNow().UTC().AddDate(0, 0, -days)
	result := db.GetDB().WithContext(ctx).Where("bucket_at < ?", cutoff).Delete(&model.UsageBucket{})
	if result.Error != nil {
		return 0, fmt.Errorf("清理过期用量分桶失败: %w", result.Error)
	}
	return result.RowsAffected, nil
}

// ──────────────────────────────────────────────────────────────────────────────
// 详细指标 & 热力图查询 (参考 TokenArena 的 Usage 总览 / 详细指标 / 预计消耗 / 使用时长 / 热力图)
// ──────────────────────────────────────────────────────────────────────────────

// UsageDetailByRange 返回指定时间窗口内的详细指标汇总: input/output/reasoning/cached
// token、预计消耗(cost)、使用时长(duration_ms)与请求计数, 供仪表盘详细指标卡片使用。
// rangeKey 为 "forever" 时不加窗口条件(全表聚合); 其余档位按 usageWindows 的 span 过滤。
// DB 查询失败返回零值与非 nil error; 数据库未初始化返回零值与 nil error(优雅降级)。
func UsageDetailByRange(ctx context.Context, rangeKey string) (detail UsageDetail, err error) {
	gormDB := db.GetDB()
	if gormDB == nil {
		return UsageDetail{}, nil
	}
	window, ok := usageWindows[rangeKey]
	if !ok {
		rangeKey = "forever"
		window = usageWindows[rangeKey]
	}
	var row struct {
		Input     int64
		Output    int64
		Reasoning int64
		Cached    int64
		Cost      float64
		Duration  int64
		ReqCnt    int64
	}
	sql := "SELECT COALESCE(SUM(input_tokens), 0) AS input, COALESCE(SUM(output_tokens), 0) AS output, " +
		"COALESCE(SUM(reasoning_tokens), 0) AS reasoning, COALESCE(SUM(cached_tokens), 0) AS cached, " +
		"COALESCE(SUM(cost), 0) AS cost, COALESCE(SUM(duration_ms), 0) AS duration, " +
		"COALESCE(SUM(request_count), 0) AS req_cnt FROM usage_buckets"
	var args []any
	if rangeKey != "forever" {
		start, end := window.bounds()
		sql += " WHERE bucket_at >= ? AND bucket_at < ?"
		args = append(args, start, end)
	} else if cutoff := usageRetentionCutoff(); !cutoff.IsZero() {
		sql += " WHERE bucket_at >= ?"
		args = append(args, cutoff)
	}
	err = gormDB.WithContext(ctx).Raw(sql, args...).Scan(&row).Error
	if err != nil {
		log.Warnf("aggregate usage detail by range failed: %v", err)
		return UsageDetail{}, err
	}
	return UsageDetail{
		InputTokens:     row.Input,
		OutputTokens:    row.Output,
		ReasoningTokens: row.Reasoning,
		CachedTokens:    row.Cached,
		Cost:            row.Cost,
		DurationMs:      row.Duration,
		RequestCount:    row.ReqCnt,
	}, nil
}

// UsageDetail 详细指标汇总行, 供仪表盘详细指标卡片与 API 响应使用。
type UsageDetail struct {
	InputTokens     int64   `json:"input_tokens"`
	OutputTokens    int64   `json:"output_tokens"`
	ReasoningTokens int64   `json:"reasoning_tokens"`
	CachedTokens    int64   `json:"cached_tokens"`
	Cost            float64 `json:"cost"`
	DurationMs      int64   `json:"duration_ms"`
	RequestCount    int64   `json:"request_count"`
}

// UsageHeatmapPoint 热力图单点: date 为 UTC 日期(YYYY-MM-DD), tokens 为该日全部模型
// 的 input+output 合计, cost 为该日预计消耗, count 为该日请求数。
type UsageHeatmapPoint struct {
	Date   string  `json:"date"`
	Tokens int64   `json:"tokens"`
	Cost   float64 `json:"cost"`
	Count  int64   `json:"count"`
}

// UsageHeatmapData 返回最近 days 天的每日用量汇总, 供仪表盘 GitHub 风格热力图使用。
// 按 UTC 日期分桶聚合, 无数据的日期输出零值点, 保证热力图日期连续。
// days 默认 365, 上限 730(两年), 下限 7。DB 查询失败返回空切片与非 nil error;
// 数据库未初始化返回空切片与 nil error(优雅降级)。
func UsageHeatmapData(ctx context.Context, days int) ([]UsageHeatmapPoint, error) {
	if days < 7 {
		days = 7
	}
	if days > 730 {
		days = 730
	}
	gormDB := db.GetDB()
	if gormDB == nil {
		return make([]UsageHeatmapPoint, 0), nil
	}

	now := usageBucketNow().UTC()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	start := today.AddDate(0, 0, -(days - 1))

	// 按小时汇总后统一换算 UTC 日期。
	var rows []struct {
		BucketAt time.Time
		Tokens   int64
		Cost     float64
		Count    int64
	}
	err := gormDB.WithContext(ctx).Raw(
		`SELECT bucket_at,
		        COALESCE(SUM(input_tokens + output_tokens), 0) AS tokens,
		        COALESCE(SUM(cost), 0) AS cost,
		        COALESCE(SUM(request_count), 0) AS count
		 FROM usage_buckets
		 WHERE bucket_at >= ? AND bucket_at < ?
		 GROUP BY bucket_at
		 ORDER BY bucket_at ASC`,
		start, today.AddDate(0, 0, 1),
	).Scan(&rows).Error
	if err != nil {
		log.Warnf("query usage heatmap failed: %v", err)
		return make([]UsageHeatmapPoint, 0), err
	}

	points := make([]UsageHeatmapPoint, days)
	for i := range points {
		points[i].Date = start.AddDate(0, 0, i).Format(time.DateOnly)
	}
	for _, row := range rows {
		day := int(row.BucketAt.UTC().Sub(start) / (24 * time.Hour))
		if day < 0 || day >= days {
			return nil, fmt.Errorf("用量分桶超出查询区间: %v", row.BucketAt)
		}
		points[day].Tokens += row.Tokens
		points[day].Cost += row.Cost
		points[day].Count += row.Count
	}
	return points, nil
}
