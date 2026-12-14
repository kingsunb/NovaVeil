package op

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/kingsunb/NovaVeil/internal/db"
	"github.com/kingsunb/NovaVeil/internal/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type clientStatEntry struct {
	model.ClientStat
	pending int64
}

var (
	clientStatMu      sync.Mutex
	clientStatFlushMu sync.Mutex
	clientStatCache   = make(map[string]*clientStatEntry)
	// 淘汰不丢待写增量。
	clientStatDirty = make(map[string]*clientStatEntry)
)

// 持统计锁时不能反向获取设置写锁。
func getClientStatMaxCount() int {
	raw, _ := settingCache.Get(model.SettingKeyClientStatMaxCount)
	v, err := strconv.Atoi(raw)
	if err != nil || v < 0 {
		return model.DefaultClientStatMaxCount
	}
	return v
}

// clientStatRetentionDays 数据库与内存中客户端统计的保留天数: 最后调用超过该天数即清理。
// 统计仅作面板展示与防滥用审计, 30 天足够; 保留期清理由每次 flush 顺带执行。
const clientStatRetentionDays = 30

// TrackClientStat UPSERT 一条客户端调用记录: 首次插入, 后续仅递增计数并更新时间。
// 写入内存缓存, 由定时任务批量刷入数据库(与其他统计一致), 避免每请求一次 DB 操作。
func TrackClientStat(ip string) {
	if ip == "" {
		return
	}
	clientStatMu.Lock()
	defer clientStatMu.Unlock()
	now := time.Now()
	row := clientStatCache[ip]
	if row == nil {
		maxCount := getClientStatMaxCount()
		if maxCount > 0 && len(clientStatCache) >= maxCount {
			evictClientStatLocked(now, maxCount)
		}
		row = clientStatDirty[ip]
		if row == nil {
			row = &clientStatEntry{ClientStat: model.ClientStat{IP: ip, FirstSeen: now}}
		}
		clientStatCache[ip] = row
	}
	row.LastSeen = now
	row.RequestCount++
	row.pending++
	clientStatDirty[ip] = row
}

// evictClientStatLocked 触顶时的淘汰路径: 先删除超过保留期的陈旧条目;
// 若仍达上限(单窗口内活跃唯一 IP 极端超标), 再逐出 LastSeen 最旧的一条。
// 仅在插入新 IP 且缓存已满时触发, 均摊开销可忽略。调用方必须持有 clientStatMu。
func evictClientStatLocked(now time.Time, maxCount int) {
	removeExpiredClientStatsLocked(now.AddDate(0, 0, -clientStatRetentionDays))
	if len(clientStatCache) < maxCount {
		return
	}
	var oldestIP string
	var oldest time.Time
	for ip, row := range clientStatCache {
		if oldestIP == "" || row.LastSeen.Before(oldest) {
			oldestIP = ip
			oldest = row.LastSeen
		}
	}
	if oldestIP != "" {
		delete(clientStatCache, oldestIP)
	}
}

func removeExpiredClientStatsLocked(cutoff time.Time) {
	for ip, row := range clientStatCache {
		if row.LastSeen.Before(cutoff) {
			delete(clientStatCache, ip)
		}
	}
}

func trimClientStatCacheLocked() {
	maxCount := getClientStatMaxCount()
	if maxCount == 0 || len(clientStatCache) <= maxCount {
		return
	}
	rows := make([]*clientStatEntry, 0, len(clientStatCache))
	for _, row := range clientStatCache {
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].LastSeen.Equal(rows[j].LastSeen) {
			return rows[i].IP < rows[j].IP
		}
		return rows[i].LastSeen.After(rows[j].LastSeen)
	})
	for _, row := range rows[maxCount:] {
		delete(clientStatCache, row.IP)
	}
}

// ClientStatList 返回按最后调用时间倒序的全部客户端统计。
func ClientStatList() []model.ClientStat {
	clientStatMu.Lock()
	out := make([]model.ClientStat, 0, len(clientStatCache))
	for _, v := range clientStatCache {
		out = append(out, v.ClientStat)
	}
	clientStatMu.Unlock()
	// 排序在锁外完成, 不阻塞每请求的计数写入; 快照为值拷贝, 与后续变更无竞争。
	sort.Slice(out, func(i, j int) bool { return out[i].LastSeen.After(out[j].LastSeen) })
	return out
}

// ClientStatCount 返回去重后的客户端 IP 数量。
// 与 relay.ClientIPCount 的区别: 本计数基于 clientStatCache, 后者在启动时由
// ClientStatLoad 从数据库加载历史记录, 重启后仍能反映历史调用方; relay.ClientIPCount
// 的进程内集合重启清零, 仅反映本次启动以来的新请求。
func ClientStatCount() int {
	clientStatMu.Lock()
	defer clientStatMu.Unlock()
	return len(clientStatCache)
}

// ClientStatCountSince 返回指定时间点后活跃(最后调用时间 last_seen >= since)的去重
// 客户端 IP 数, 供仪表盘"客户端 IP"KPI 按时间窗口联动统计。since 为零值时返回全表
// 去重 IP 数(不限时间窗口)。
// 走数据库查询而非内存缓存: 内存缓存仅反映本进程可见条目, 且按 maxClientStatCache
// 有界淘汰; 数据库 client_stats 表由 ClientStatFlush 周期落库并按保留期清理, 是跨重启
// 的权威来源。尚未 flush 的近期条目可能略少计入, 对面板 KPI 近似指示可接受。
// 数据库未初始化返回 0 与 nil error, 按优雅降级处理。
func ClientStatCountSince(ctx context.Context, since time.Time) (int64, error) {
	gormDB := db.GetDB()
	if gormDB == nil {
		return 0, nil
	}
	var count int64
	q := gormDB.WithContext(ctx).Model(&model.ClientStat{})
	if !since.IsZero() {
		q = q.Where("last_seen >= ?", since)
	}
	if err := q.Count(&count).Error; err != nil {
		return 0, fmt.Errorf("统计客户端 IP 失败: %w", err)
	}
	return count, nil
}

// ClientStatFlush 提交增量并刷新累计值。
func ClientStatFlush(ctx context.Context) error {
	clientStatFlushMu.Lock()
	defer clientStatFlushMu.Unlock()
	gormDB := db.GetDB()
	if gormDB == nil {
		return nil
	}

	clientStatMu.Lock()
	cutoff := time.Now().AddDate(0, 0, -clientStatRetentionDays)
	removeExpiredClientStatsLocked(cutoff)
	values := make([]model.ClientStat, 0, len(clientStatDirty))
	for _, entry := range clientStatDirty {
		delta := entry.ClientStat
		delta.RequestCount = entry.pending
		values = append(values, delta)
	}
	clientStatMu.Unlock()

	if len(values) > 0 {
		totals, err := upsertClientStats(gormDB.WithContext(ctx), values)
		if err != nil {
			return fmt.Errorf("保存客户端统计失败: %w", err)
		}
		clientStatMu.Lock()
		for _, delta := range values {
			entry := clientStatDirty[delta.IP]
			entry.pending -= delta.RequestCount
			entry.mergeStored(totals[delta.IP])
			if entry.pending == 0 {
				delete(clientStatDirty, delta.IP)
			}
		}
		clientStatMu.Unlock()
	}

	if err := gormDB.WithContext(ctx).Where("last_seen < ?", cutoff).Delete(&model.ClientStat{}).Error; err != nil {
		return fmt.Errorf("清理过期客户端统计失败: %w", err)
	}
	return nil
}

func (entry *clientStatEntry) mergeStored(stored model.ClientStat) {
	entry.RequestCount = stored.RequestCount + entry.pending
	if stored.FirstSeen.Before(entry.FirstSeen) {
		entry.FirstSeen = stored.FirstSeen
	}
	if stored.LastSeen.After(entry.LastSeen) {
		entry.LastSeen = stored.LastSeen
	}
}

func upsertClientStats(gormDB *gorm.DB, values []model.ClientStat) (map[string]model.ClientStat, error) {
	incoming := func(column string) string {
		if gormDB.Dialector.Name() == "mysql" {
			return "VALUES(" + column + ")"
		}
		return "excluded." + column
	}
	first, last := incoming("first_seen"), incoming("last_seen")
	conflict := clause.OnConflict{
		Columns: []clause.Column{{Name: "ip"}},
		DoUpdates: clause.Assignments(map[string]any{
			"request_count": gorm.Expr("client_stats.request_count + " + incoming("request_count")),
			"first_seen":    gorm.Expr("CASE WHEN client_stats.first_seen < " + first + " THEN client_stats.first_seen ELSE " + first + " END"),
			"last_seen":     gorm.Expr("CASE WHEN client_stats.last_seen > " + last + " THEN client_stats.last_seen ELSE " + last + " END"),
		}),
	}
	totals := make(map[string]model.ClientStat, len(values))
	err := gormDB.Transaction(func(tx *gorm.DB) error {
		const batchSize = 500
		for start := 0; start < len(values); start += batchSize {
			batch := values[start:min(start+batchSize, len(values))]
			if err := tx.Clauses(conflict).Create(&batch).Error; err != nil {
				return err
			}
			ips := make([]string, len(batch))
			for i := range batch {
				ips[i] = batch[i].IP
			}
			var stored []model.ClientStat
			if err := tx.Where("ip IN ?", ips).Find(&stored).Error; err != nil {
				return err
			}
			for _, row := range stored {
				totals[row.IP] = row
			}
			for _, ip := range ips {
				if _, ok := totals[ip]; !ok {
					return fmt.Errorf("未读回客户端统计 %s", ip)
				}
			}
		}
		return nil
	})
	return totals, err
}

// ClientStatLoad 合并历史与待写增量。
func ClientStatLoad(ctx context.Context) error {
	clientStatFlushMu.Lock()
	defer clientStatFlushMu.Unlock()
	var rows []model.ClientStat
	maxCount := getClientStatMaxCount()
	query := db.GetDB().WithContext(ctx).Order("last_seen DESC, ip ASC")
	if maxCount > 0 {
		query = query.Limit(maxCount)
	}
	if err := query.Find(&rows).Error; err != nil {
		return err
	}
	clientStatMu.Lock()
	defer clientStatMu.Unlock()
	for _, row := range rows {
		entry := clientStatCache[row.IP]
		if entry == nil {
			entry = clientStatDirty[row.IP]
		}
		if entry != nil {
			entry.mergeStored(row)
		} else {
			entry = &clientStatEntry{ClientStat: row}
		}
		clientStatCache[row.IP] = entry
	}
	trimClientStatCacheLocked()
	return nil
}
