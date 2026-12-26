package maintenance

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"paperly/internal/backup"
	"paperly/internal/domain"
	"paperly/internal/health"
	"paperly/internal/repository"
)

var errRunFailed = errors.New("maintenance failed")

// fakeCursorRepo is an in-memory MaintainerCursorRepo.
type fakeCursorRepo struct {
	cur      *domain.MaintenanceCursor
	err      error
	upserted []*domain.MaintenanceCursor
}

func (f *fakeCursorRepo) Get(_ context.Context, _ string) (*domain.MaintenanceCursor, error) {
	if f.err != nil {
		return nil, f.err
	}
	if f.cur == nil {
		return nil, domain.ErrNotFound
	}
	return f.cur, nil
}

func (f *fakeCursorRepo) Upsert(_ context.Context, c *domain.MaintenanceCursor) error {
	f.upserted = append(f.upserted, c)
	return nil
}

// countingRunner records the number of Run calls.
type countingRunner struct {
	backups int
	onRun   func()
	runs    int
	err     error
}

func (r *countingRunner) enqueueBackup(context.Context) error {
	r.backups++
	return nil
}

func (r *countingRunner) Run(context.Context) error {
	r.runs++
	if r.onRun != nil {
		r.onRun()
	}
	return r.err
}

// newScheduler assembles a Scheduler: fake runner + mutable clock.
func newScheduler(runner *countingRunner, cursors *fakeCursorRepo, now *time.Time) *Scheduler {
	s := NewScheduler(runner, cursors, discardSlog())
	s.WithClock(func() time.Time { return *now })
	return s
}

func TestSchedulerHealthCursor(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	db, err := repository.Open(ctx, filepath.Join(dir, "paperly.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	cursors := repository.NewMaintenanceCursorRepoSQLite(db)
	ops, met := repository.NewOpsRepoSQLite(db), repository.NewSystemMetricRepoSQLite(db)
	svc := health.NewService(ops, met, cursors, dir, backup.NewService(ops, met, dir).List)
	runner := &countingRunner{err: errRunFailed}
	s := NewScheduler(runner, cursors, discardSlog())
	check := func(status health.CheckStatus, value string) {
		t.Helper()
		for _, c := range svc.Check(ctx).Checks {
			if c.Key == "maintenance_cursor" {
				require.Equal(t, status, c.Status, "%+v", c)
				require.Equal(t, value, c.Value)
				return
			}
		}
		t.Fatal("缺少每日维护游标")
	}
	check(health.StatusWarn, "未运行")
	s.runIfDue(ctx)
	check(health.StatusError, "失败")
	runner.err = nil
	s.runIfDue(ctx)
	check(health.StatusOK, "已完成")
}

func TestSchedulerRunsWhenCursorMissing(t *testing.T) {
	now := time.Date(2026, 10, 8, 0, 0, 0, 0, time.UTC)
	runner := &countingRunner{}
	cursors := &fakeCursorRepo{}
	s := newScheduler(runner, cursors, &now)

	s.runIfDue(context.Background())
	require.Equal(t, 1, runner.runs, "首次（无游标）应立即执行")
	require.Len(t, cursors.upserted, 1)
	require.Equal(t, domain.CursorTaskDailyMaintenance, cursors.upserted[0].TaskName)
	require.Equal(t, domain.CursorStatusCompleted, cursors.upserted[0].LastStatus)
	require.NotNil(t, cursors.upserted[0].LastRunAt)
	require.Equal(t, now, *cursors.upserted[0].LastRunAt)
}

func TestSchedulerSkipsWhenRecent(t *testing.T) {
	now := time.Date(2026, 10, 8, 0, 0, 0, 0, time.UTC)
	oneHourAgo := now.Add(-time.Hour)
	runner := &countingRunner{}
	cursors := &fakeCursorRepo{cur: &domain.MaintenanceCursor{
		TaskName: domain.CursorTaskDailyMaintenance, LastRunAt: &oneHourAgo,
		LastStatus: domain.CursorStatusCompleted,
	}}
	s := newScheduler(runner, cursors, &now)

	s.runIfDue(context.Background())
	require.Equal(t, 0, runner.runs, "1 小时前刚跑过，不应再跑")
	require.Empty(t, cursors.upserted)
}

func TestSchedulerBacksUpOnNewLocalDayBeforeMaintenanceDue(t *testing.T) {
	last := time.Date(2026, 1, 31, 23, 45, 0, 0, time.FixedZone("UTC+8", 8*60*60))
	now := last.Add(30 * time.Minute)
	tasks := &fakeTaskStore{backupDay: 20260131}
	clock := func() time.Time { return now }
	svc := NewService(nil, nil, tasks, nil, nil, t.TempDir(), discardSlog()).WithClock(clock)
	cursors := &fakeCursorRepo{cur: &domain.MaintenanceCursor{LastRunAt: &last, LastStatus: domain.CursorStatusCompleted}}
	s := NewScheduler(svc, cursors, discardSlog()).WithClock(clock)
	s.runIfDue(t.Context())
	s.runIfDue(t.Context())
	require.Equal(t, 20260201, tasks.backupDay)
	require.Len(t, tasks.inserted, 1)
	require.Equal(t, domain.TaskKindBackup, tasks.inserted[0].Kind)
	require.Zero(t, tasks.clearedDays)
	require.Empty(t, cursors.upserted)
}

func TestSchedulerRunsAfterClockRollback(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.Local)
	future := now.AddDate(0, 0, 30)
	runner := &countingRunner{}
	cursors := &fakeCursorRepo{cur: &domain.MaintenanceCursor{
		LastRunAt: &future, LastStatus: domain.CursorStatusCompleted,
	}}
	s := newScheduler(runner, cursors, &now)
	s.runIfDue(t.Context())
	require.Equal(t, 1, runner.runs)
	require.Len(t, cursors.upserted, 1)
	cursors.cur = cursors.upserted[0]
	require.Equal(t, now, *cursors.cur.LastRunAt)
	s.runIfDue(t.Context())
	require.Equal(t, 1, runner.runs)
}

func TestSchedulerRunsWhenOverdue(t *testing.T) {
	now := time.Date(2026, 10, 8, 0, 0, 0, 0, time.UTC)
	overdue := now.Add(-25 * time.Hour)
	runner := &countingRunner{}
	cursors := &fakeCursorRepo{cur: &domain.MaintenanceCursor{
		TaskName: domain.CursorTaskDailyMaintenance, LastRunAt: &overdue,
		LastStatus: domain.CursorStatusCompleted,
	}}
	s := newScheduler(runner, cursors, &now)

	s.runIfDue(context.Background())
	require.Equal(t, 1, runner.runs, "超过 24h 视为逾期")
	require.Len(t, cursors.upserted, 1)
}

func TestRetryFailedSeptemberMaintenance(t *testing.T) {
	now := time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)
	last := now.Add(-time.Hour)
	cur := &domain.MaintenanceCursor{LastRunAt: &last, LastStatus: domain.CursorStatusFailed}
	runner := &countingRunner{}
	s := newScheduler(runner, &fakeCursorRepo{cur: cur}, &now)
	s.runIfDue(t.Context())
	require.Equal(t, 1, runner.runs)
}

func TestSchedulerMarksFailedWhenRunFails(t *testing.T) {
	now := time.Date(2026, 10, 8, 0, 0, 0, 0, time.UTC)
	runner := &countingRunner{err: errRunFailed}
	cursors := &fakeCursorRepo{}
	s := newScheduler(runner, cursors, &now)

	s.runIfDue(context.Background())
	require.Equal(t, 1, runner.runs)
	require.Len(t, cursors.upserted, 1)
	require.Equal(t, domain.CursorStatusFailed, cursors.upserted[0].LastStatus,
		"失败要回写 Failed，给体检页一个可见的失败信号")
}

func TestSchedulerCursorReadErrorStopsRun(t *testing.T) {
	runner := &countingRunner{}
	now := time.Date(2026, 10, 8, 0, 0, 0, 0, time.UTC)
	cursors := &fakeCursorRepo{err: errors.New("read db failed")}
	s := newScheduler(runner, cursors, &now)

	s.runIfDue(context.Background())
	require.Equal(t, 0, runner.runs)
	require.Equal(t, 1, runner.backups)
	require.Len(t, cursors.upserted, 1)
	require.Equal(t, domain.CursorStatusFailed, cursors.upserted[0].LastStatus)
}

func TestSchedulerRunLoopStartsImmediately(t *testing.T) {
	now := time.Date(2026, 10, 8, 0, 0, 0, 0, time.UTC)
	runner := &countingRunner{}
	cursors := &fakeCursorRepo{}
	s := newScheduler(runner, cursors, &now)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	runner.onRun = cancel
	s.Run(ctx)
	require.Equal(t, 1, runner.runs, "启动即跑一次")
}
