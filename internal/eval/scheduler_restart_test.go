package eval

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/kingsunb/NovaVeil/internal/db"
	"github.com/kingsunb/NovaVeil/internal/model"
	"github.com/kingsunb/NovaVeil/internal/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestMain(m *testing.M) {
	cleanup, err := testutil.InitTestDB()
	if err != nil {
		panic(err)
	}
	defer cleanup()
	os.Exit(m.Run())
}

func TestSchedulerStopRequeuesUnfinishedNotCompleted(t *testing.T) {
	started := time.Now().UTC().Add(-time.Minute).Truncate(time.Millisecond)
	running := insertEvalTask(t, 980100, 1, model.QueueTaskRunning, started)
	done := insertEvalTask(t, 980101, 2, model.QueueTaskDone, started)
	other := insertEvalTask(t, 980102, 3, model.QueueTaskRunning, started)
	require.NoError(t, db.GetDB().Model(&model.ModelEvalQueueTask{}).Where("id = ?", done.ID).Update("eval_id", int64(91)).Error)

	s := NewScheduler()
	s.ctx, s.cancel = context.WithCancel(context.Background())
	s.cancel()
	require.True(t, s.executeTask(*running), "停机取消应留下 running，而不是定稿")

	var mid model.ModelEvalQueueTask
	require.NoError(t, db.GetDB().First(&mid, running.ID).Error)
	assert.Equal(t, model.QueueTaskRunning, mid.Status)
	var evals int64
	require.NoError(t, db.GetDB().Model(&model.ModelEval{}).Where("channel_id = ?", running.ChannelID).Count(&evals).Error)
	assert.Zero(t, evals, "未发出的评估不能记一条失败历史再重跑")

	s.started = true
	s.track(*running)
	s.track(*done)
	stale := *other
	stale.StartedAt = started.Add(-time.Hour)
	s.track(stale)
	previous := *running
	previous.StartedAt = stale.StartedAt
	s.untrack(previous)
	require.NoError(t, s.Stop())
	assert.False(t, s.started)

	var gotRun, gotDone, gotOther model.ModelEvalQueueTask
	require.NoError(t, db.GetDB().First(&gotRun, running.ID).Error)
	require.NoError(t, db.GetDB().First(&gotDone, done.ID).Error)
	require.NoError(t, db.GetDB().First(&gotOther, other.ID).Error)
	assert.Equal(t, model.QueueTaskQueued, gotRun.Status, "本进程未完成的 running 应退回 queued")
	assert.Equal(t, model.QueueTaskDone, gotDone.Status, "已完成任务不能在停机时再次入队")
	assert.Equal(t, int64(91), gotDone.EvalID)
	assert.Equal(t, model.QueueTaskRunning, gotOther.Status, "停机不能退回其它实例的 running")
}

func TestSchedulerSaveResultKeepsCompletedTaskOnRankFailure(t *testing.T) {
	task := insertEvalTask(t, 980103, 1, model.QueueTaskRunning, time.Now().UTC().Truncate(time.Millisecond))
	s := NewScheduler()
	s.ctx, s.cancel = context.WithCancel(context.Background())
	s.cancel()
	s.started = true
	s.track(*task)
	record := model.ModelEval{ModelEvalSummary: model.ModelEvalSummary{
		ChannelID:      task.ChannelID,
		ChannelModelID: task.ChannelModelID,
		ModelName:      task.ModelName,
		Outcome:        model.ModelEvalOK,
	}}
	require.False(t, s.saveResult(*task, record))
	require.NoError(t, s.Stop())
	var got model.ModelEvalQueueTask
	require.NoError(t, db.GetDB().First(&got, task.ID).Error)
	require.Equal(t, model.QueueTaskDone, got.Status)
	require.NotZero(t, got.EvalID)
	var saved model.ModelEval
	require.NoError(t, db.GetDB().First(&saved, got.EvalID).Error)
	assert.Equal(t, model.ModelEvalOK, saved.Outcome)
	var ranks int64
	require.NoError(t, db.GetDB().Model(&model.ModelEvalRank{}).Where("channel_id = ?", task.ChannelID).Count(&ranks).Error)
	assert.Zero(t, ranks)
}

func TestSchedulerWorkerPanicAfterCommitPreservesResult(t *testing.T) {
	task := insertEvalTask(t, 980104, 1, model.QueueTaskRunning, time.Now().UTC().Truncate(time.Millisecond))
	queries := db.GetDB().Callback().Query()
	const callback = "test_panic_during_eval_prune"
	panicked := false
	require.NoError(t, queries.Before("gorm:query").Register(callback, func(tx *gorm.DB) {
		if !panicked && tx.Statement.Schema != nil && tx.Statement.Schema.Table == "model_evals" {
			panicked = true
			panic("prune failed")
		}
	}))
	t.Cleanup(func() { require.NoError(t, queries.Remove(callback)) })
	s := NewScheduler()
	s.ctx = context.Background()
	s.track(*task)
	s.running.Add(1)
	s.workerWG.Add(1)
	s.runWorker(*task)
	require.True(t, panicked)
	assert.Empty(t, s.inflight)
	assert.Zero(t, s.running.Load())
	var got model.ModelEvalQueueTask
	require.NoError(t, db.GetDB().First(&got, task.ID).Error)
	require.Equal(t, model.QueueTaskDone, got.Status)
	require.NotZero(t, got.EvalID)
	var saved model.ModelEval
	require.NoError(t, db.GetDB().First(&saved, got.EvalID).Error)
	assert.Equal(t, model.ModelEvalError, saved.Outcome)
	assert.Equal(t, saved.Error, got.Error)
	assert.NotContains(t, got.Error, "prune failed")
}

func insertEvalTask(t *testing.T, chID, pos int, status model.QueueTaskStatus, started time.Time) *model.ModelEvalQueueTask {
	t.Helper()
	tk := &model.ModelEvalQueueTask{
		ChannelID:      chID,
		ChannelModelID: chID,
		ChannelName:    "sched-restart",
		ModelName:      "sched-restart-model",
		Status:         status,
		Position:       pos,
		StartedAt:      started,
	}
	require.NoError(t, db.GetDB().Create(tk).Error)
	require.NoError(t, db.GetDB().First(tk, tk.ID).Error)
	t.Cleanup(func() {
		require.NoError(t, db.GetDB().Where("id = ?", tk.ID).Delete(&model.ModelEvalQueueTask{}).Error)
		require.NoError(t, db.GetDB().Where("channel_id = ?", chID).Delete(&model.ModelEval{}).Error)
		require.NoError(t, db.GetDB().Where("channel_id = ?", chID).Delete(&model.ModelEvalStats{}).Error)
		require.NoError(t, db.GetDB().Where("channel_id = ?", chID).Delete(&model.ModelEvalRank{}).Error)
	})
	return tk
}
