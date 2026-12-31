package op

import (
	"fmt"
	"testing"
	"time"

	"github.com/kingsunb/NovaVeil/internal/db"
	"github.com/kingsunb/NovaVeil/internal/model"
	"github.com/stretchr/testify/require"
)

// TestUpsertOpencodeGeneratedAccountsBeyondParamLimit 守住宽表落账的参数上限:
// 2000 行 × 18 列 = 36000 个绑定参数, 超过 SQLite 的 32766, 必须靠分批收窄。
func TestUpsertOpencodeGeneratedAccountsBeyondParamLimit(t *testing.T) {
	const channelID = 980001
	t.Cleanup(func() {
		_ = db.GetDB().Where("channel_id = ?", channelID).Delete(&model.OpencodeProxyAccount{}).Error
	})

	accounts := make([]string, 0, 2000)
	for i := range 2000 {
		accounts = append(accounts, fmt.Sprintf("acct_%05d", i))
	}

	require.NoError(t, UpsertOpencodeGeneratedAccounts(channelID, accounts))

	var count int64
	require.NoError(t, db.GetDB().Model(&model.OpencodeProxyAccount{}).
		Where("channel_id = ?", channelID).Count(&count).Error)
	require.EqualValues(t, len(accounts), count)

	// 重复落账走 DO NOTHING, 不新增行也不报错。
	require.NoError(t, UpsertOpencodeGeneratedAccounts(channelID, accounts))
	require.NoError(t, db.GetDB().Model(&model.OpencodeProxyAccount{}).
		Where("channel_id = ?", channelID).Count(&count).Error)
	require.EqualValues(t, len(accounts), count)
}

func TestSaveOpencodeProxyRateLimitMergesCountsMonotonically(t *testing.T) {
	const channelID = 980003
	const keyID = "rate-limit-key"
	const account = "rate-limit-account"
	t.Cleanup(func() {
		_ = db.GetDB().Where("channel_id = ?", channelID).Delete(&model.OpencodeProxyAccount{}).Error
	})
	dayOne := time.Date(2026, 12, 31, 23, 30, 0, 0, time.UTC)
	dayTwo := time.Date(2027, 1, 1, 0, 1, 0, 0, time.UTC)
	firstUntil := dayOne.Add(10 * time.Minute)
	secondUntil := dayOne.Add(30 * time.Minute)
	nextDayUntil := dayTwo.Add(10 * time.Minute)

	require.NoError(t, SaveOpencodeProxyRateLimitForKey(channelID, keyID, account, dayOne, 1, firstUntil))
	require.NoError(t, SaveOpencodeProxyRateLimitForKey(channelID, keyID, account, dayOne.Add(time.Minute), 2, secondUntil))
	require.NoError(t, SaveOpencodeProxyRateLimitForKey(channelID, keyID, account, dayOne, 1, firstUntil))

	rows, err := LoadOpencodeProxyAccountsForKey(channelID, keyID)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "2026-12-31", rows[0].RateLimitDay)
	require.Equal(t, 2, rows[0].RateLimitCount)
	require.WithinDuration(t, secondUntil, rows[0].CooldownUntil, time.Second)

	require.NoError(t, SaveOpencodeProxyRateLimitForKey(channelID, keyID, account, dayTwo, 1, nextDayUntil))
	require.NoError(t, SaveOpencodeProxyRateLimitForKey(channelID, keyID, account, dayOne.Add(2*time.Minute), 4, dayOne.Add(62*time.Minute)))
	rows, err = LoadOpencodeProxyAccountsForKey(channelID, keyID)
	require.NoError(t, err)
	require.Equal(t, "2027-01-01", rows[0].RateLimitDay)
	require.Equal(t, 1, rows[0].RateLimitCount)
	require.WithinDuration(t, nextDayUntil, rows[0].CooldownUntil, time.Second)
}
