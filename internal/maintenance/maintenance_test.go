package maintenance

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"paperly/internal/domain"
	"paperly/internal/metrics"
	"paperly/internal/repository"
)

// discardSlog is a silent logger for tests.
func discardSlog() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// fakeMetricsRepo is an in-memory Repo: it records gauge writes, result counts,
// and cleanup calls.
type fakeMetricsRepo struct {
	gauges     map[string]int64
	incs       []string
	delCounter []string
	delGauge   []string
	err        error
}

func (f *fakeMetricsRepo) SetGauge(_ context.Context, name string, value int64) error {
	if f.gauges == nil {
		f.gauges = map[string]int64{}
	}
	f.gauges[name] = value
	return nil
}

func (f *fakeMetricsRepo) Inc(_ context.Context, name string) error {
	f.incs = append(f.incs, name)
	return nil
}

func (f *fakeMetricsRepo) DeleteOlderThan(_ context.Context, cutoff string) (int64, error) {
	f.delCounter = append(f.delCounter, cutoff)
	if f.err != nil {
		return 0, f.err
	}
	return 2, nil
}

func (f *fakeMetricsRepo) DeleteGaugeOlderThan(_ context.Context, cutoff string) (int64, error) {
	f.delGauge = append(f.delGauge, cutoff)
	return 0, nil
}

// fakeDBLocator returns a fixed main DB byte count.
type fakeDBLocator struct{ size int64 }

func (f *fakeDBLocator) DBSize(context.Context) (int64, error) { return f.size, nil }

// fakeTaskStore is an in-memory TaskStore: it records cleanup and collects enqueues.
type fakeTaskStore struct {
	backupDay   int
	years       map[int64]int
	clearedDays int
	inserted    []*domain.Task
	err         error
}

func (f *fakeTaskStore) ClearOlderThan(_ context.Context, days int) (int64, error) {
	f.clearedDays = days
	if f.err != nil {
		return 0, f.err
	}
	return 1, nil
}

func (f *fakeTaskStore) InsertGradeOnce(ctx context.Context, id int64, year int, task *domain.Task) (bool, error) {
	if f.years == nil {
		f.years = make(map[int64]int)
	}
	if f.years[id] >= year {
		return false, nil
	}
	_, err := f.Insert(ctx, task)
	if err == nil {
		f.years[id] = year
	}
	return err == nil, err
}

func (f *fakeTaskStore) InsertBackupOnce(ctx context.Context, day int, task *domain.Task) (bool, error) {
	if day == f.backupDay {
		return false, nil
	}
	f.backupDay = day
	_, err := f.Insert(ctx, task)
	return true, err
}

func (f *fakeTaskStore) Insert(_ context.Context, t *domain.Task) (int64, error) {
	f.inserted = append(f.inserted, t)
	return int64(len(f.inserted)), nil
}

// fakeKidRoster is an in-memory KidRoster.
type fakeKidRoster struct {
	kids      []*domain.Kid
	gotFilter domain.ListKidsFilter
}

func (f *fakeKidRoster) CorrectFutureGraduations(_ context.Context, year int) (int64, error) {
	var n int64
	for _, k := range f.kids {
		if k.Status == domain.KidStatusGraduated && k.GradeYear > year {
			k.Status = domain.KidStatusActive
			k.GradeYear = year
			n++
		}
	}
	return n, nil
}

func (f *fakeKidRoster) List(_ context.Context, filter domain.ListKidsFilter) ([]*domain.Kid, error) {
	f.gotFilter = filter
	out := make([]*domain.Kid, 0, len(f.kids))
	for _, k := range f.kids {
		if filter.Status != 0 && k.Status != filter.Status {
			continue
		}
		out = append(out, k)
	}
	return out, nil
}

// fakeOptimizer records how many times PRAGMA optimize was invoked.
type fakeOptimizer struct {
	calls int
	err   error
}

func (f *fakeOptimizer) Optimize(context.Context) error {
	f.calls++
	return f.err
}

// newService assembles a Service with minimal dependencies (temp dataDir + fixed clock).
func newService(t *testing.T, now time.Time) (*Service, *fakeMetricsRepo, *fakeTaskStore, *fakeKidRoster) {
	repo := &fakeMetricsRepo{}
	tasks := &fakeTaskStore{}
	kids := &fakeKidRoster{}
	optimizer := &fakeOptimizer{}
	dir := t.TempDir()
	svc := NewService(repo, &fakeDBLocator{size: 4096}, tasks, kids, optimizer, dir, discardSlog())
	svc.WithClock(func() time.Time { return now })
	return svc, repo, tasks, kids
}

func TestUintBytesToKB(t *testing.T) {
	require.Zero(t, uintBytesToKB(1023))
	require.EqualValues(t, 1, uintBytesToKB(1024))
	require.Equal(t, int64(^uint64(0)/1024), uintBytesToKB(^uint64(0)))
}

func TestInvalidAssetsDirectorySkipsGauge(t *testing.T) {
	svc, repo, _, _ := newService(t, time.Now())
	require.NoError(t, os.WriteFile(filepath.Join(svc.dataDir, "assets"), nil, 0600))
	require.NoError(t, svc.Run(t.Context()))
	require.NotContains(t, repo.gauges, metrics.MetricAssetsSizeKB)
	require.Contains(t, repo.gauges, metrics.MetricDBSizeKB)
}

func TestServiceRunNonSep1NoEnqueue(t *testing.T) {
	svc, repo, tasks, _ := newService(t, time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC))

	err := svc.Run(context.Background())
	require.NoError(t, err)
	require.Equal(t, 30, tasks.clearedDays, "按常量 30 天清理")
	// Every day enqueues exactly one backup task (kind=3), regardless of the date.
	require.Len(t, tasks.inserted, 1, "每日入队 1 条 backup")
	require.Equal(t, domain.TaskKindBackup, tasks.inserted[0].Kind)
	require.Equal(t, backupEnqueuePriority, tasks.inserted[0].Priority)
	require.Equal(t, domain.TaskStatusPending, tasks.inserted[0].Status)
	require.JSONEq(t, `{}`, tasks.inserted[0].Detail)
	require.Contains(t, repo.incs, metrics.MetricMaintenanceSuccess)
	require.NotContains(t, repo.incs, metrics.MetricMaintenanceFail)
	for _, m := range []string{
		metrics.MetricDBSizeKB, metrics.MetricAssetsSizeKB,
		metrics.MetricFSFreeKB, metrics.MetricFSTotalKB,
	} {
		require.Contains(t, repo.gauges, m, "应打 %s 快照", m)
	}
}

func TestServiceRunSep1EnqueuesGradeAdvance(t *testing.T) {
	svc, repo, tasks, kids := newService(t, time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC))
	kids.kids = []*domain.Kid{
		{ID: 7, Grade: 7, GradeYear: 2025, Status: domain.KidStatusActive},
		{ID: 8, Grade: 12, GradeYear: 2025, Status: domain.KidStatusActive},
		{ID: 9, Grade: 7, Status: domain.KidStatusGraduated}, // not active, not enqueued
	}

	err := svc.Run(context.Background())
	require.NoError(t, err)

	require.Equal(t, domain.KidStatusActive, kids.gotFilter.Status, "只捞在读学生")
	require.Len(t, tasks.inserted, 3, "2 条年级推进 + 1 条 backup")

	// Grade-advance tasks are enqueued first; the backup task is appended last.
	for i, want := range []struct {
		kidID, enrYear, grade, target string
	}{
		{kidID: "7", enrYear: "2026", grade: "7", target: "8"},
		{kidID: "8", enrYear: "2026", grade: "12", target: "13"},
	} {
		it := tasks.inserted[i]
		require.Equal(t, domain.TaskKindAdvanceGrade, it.Kind)
		require.Equal(t, taskEnqueuePriority, it.Priority)
		require.Equal(t, domain.TaskStatusPending, it.Status)
		require.JSONEq(t,
			`{"kid_id":`+want.kidID+`,"enrolled_year":`+want.enrYear+
				`,"enrolled_grade":`+want.grade+`,"target_grade":`+want.target+`}`,
			it.Detail)
	}
	require.Equal(t, domain.TaskKindBackup, tasks.inserted[2].Kind, "末尾补一条 backup")
	require.Contains(t, repo.incs, metrics.MetricMaintenanceSuccess)
}

func TestFutureGradeYearRequiresConfirmation(t *testing.T) {
	svc, _, tasks, kids := newService(t, time.Date(2026, 9, 2, 9, 0, 0, 0, time.UTC))
	var logs bytes.Buffer
	svc.log = slog.New(slog.NewTextHandler(&logs, nil))
	kids.kids = []*domain.Kid{{ID: 7, Grade: 9, GradeYear: 2029, Status: domain.KidStatusActive}}
	require.NoError(t, svc.Run(t.Context()))
	require.Len(t, tasks.inserted, 1)
	require.Equal(t, domain.TaskKindBackup, tasks.inserted[0].Kind)
	require.Contains(t, logs.String(), "kid_id=7 grade_year=2029 school_year=2026")
}

func TestServiceRunAfterMissedSeptember(t *testing.T) {
	svc, _, tasks, kids := newService(t, time.Date(2026, 9, 2, 9, 0, 0, 0, time.UTC))
	kids.kids = []*domain.Kid{
		{ID: 7, Grade: 7, GradeYear: 2024, Status: domain.KidStatusActive},
		{ID: 8, Grade: 7, GradeYear: 2026, Status: domain.KidStatusActive},
		{ID: 9, Grade: 7, GradeYear: 2027, Status: domain.KidStatusActive},
		{ID: 10, Grade: 7, GradeYear: 2024, Status: domain.KidStatusDeleted},
	}

	err := svc.Run(context.Background())
	require.NoError(t, err)
	require.Len(t, tasks.inserted, 2)
	require.JSONEq(t, `{"kid_id":7,"enrolled_year":2026,"enrolled_grade":7,"target_grade":9}`, tasks.inserted[0].Detail)
	require.Equal(t, domain.TaskKindBackup, tasks.inserted[1].Kind)
}

func TestServiceRunFailureIncrementsFail(t *testing.T) {
	svc, repo, tasks, _ := newService(t, time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC))
	tasks.err = errors.New("db unavailable")

	err := svc.Run(context.Background())
	require.Error(t, err)
	require.Contains(t, repo.incs, metrics.MetricMaintenanceFail)
	require.NotContains(t, repo.incs, metrics.MetricMaintenanceSuccess)
	require.Len(t, tasks.inserted, 1, "task cleanup failure must not block backup")
	require.Equal(t, domain.TaskKindBackup, tasks.inserted[0].Kind)
}

func TestServiceRunBackupIndependentOfCleanup(t *testing.T) {
	svc, repo, tasks, _ := newService(t, time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC))
	repo.err = errors.New("cleanup failed")

	err := svc.Run(context.Background())
	require.ErrorContains(t, err, "cleanup failed")
	require.Len(t, tasks.inserted, 1)
	require.Equal(t, domain.TaskKindBackup, tasks.inserted[0].Kind)
	require.ErrorContains(t, svc.Run(context.Background()), "cleanup failed")
	require.Len(t, tasks.inserted, 1, "backup retry still deduplicates by day")
}

// TestServiceRunOptimizes: a successful pass runs PRAGMA optimize exactly once.
func TestServiceRunOptimizes(t *testing.T) {
	svc, _, _, _ := newService(t, time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC))
	opt := svc.optimizer.(*fakeOptimizer)

	require.NoError(t, svc.Run(context.Background()))
	require.Equal(t, 1, opt.calls, "每日维护应执行一次 PRAGMA optimize")
}

// TestServiceRunOptimizeFailureIsSoft: a PRAGMA optimize failure only logs and
// must not fail the whole maintenance pass.
func TestServiceRunOptimizeFailureIsSoft(t *testing.T) {
	svc, repo, _, _ := newService(t, time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC))
	svc.optimizer.(*fakeOptimizer).err = errors.New("optimize boom")

	require.NoError(t, svc.Run(context.Background()), "optimize 失败不应让维护整体失败")
	require.Contains(t, repo.incs, metrics.MetricMaintenanceSuccess)
}

// TestEnqueueGradeAdvanceIsResilientPerKid: a single child's enqueue failure does
// not block the rest.
func TestEnqueueGradeAdvanceIsResilientPerKid(t *testing.T) {
	_, _, _, kids := newService(t, time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC))
	kids.kids = []*domain.Kid{
		{ID: 7, Grade: 7, GradeYear: 2025, Status: domain.KidStatusActive},
		{ID: 8, Grade: 8, GradeYear: 2025, Status: domain.KidStatusActive},
	}

	svc := &Service{
		clock: func() time.Time { return time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC) },
		kids:  kids,
		tasks: &flakyInsertStore{okAt: 2},
		log:   discardSlog(),
	}
	err := svc.enqueueGradeAdvance(context.Background())
	require.ErrorContains(t, err, "insert failed")
	require.Equal(t, 2, svc.tasks.(*flakyInsertStore).n, "仍尝试其他孩子")
}

// flakyInsertStore succeeds only on the okAt-th Insert; the rest fail.
type flakyInsertStore struct {
	fakeTaskStore
	okAt int
	n    int
}

func (f *flakyInsertStore) ClearOlderThan(context.Context, int) (int64, error) {
	return 0, errors.New("cleanup should not be reached")
}

func (f *flakyInsertStore) InsertGradeOnce(ctx context.Context, _ int64, _ int, task *domain.Task) (bool, error) {
	_, err := f.Insert(ctx, task)
	return err == nil, err
}

func (f *flakyInsertStore) Insert(_ context.Context, t *domain.Task) (int64, error) {
	f.n++
	if f.n == f.okAt {
		return int64(f.n), nil
	}
	return 0, errors.New("insert failed")
}

func TestServiceRunCorrectsFutureGraduation(t *testing.T) {
	svc, _, _, kids := newService(t, time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC))
	future := &domain.Kid{ID: 7, Name: "future", Grade: 12, GradeYear: 2027, Status: domain.KidStatusGraduated}
	normal := &domain.Kid{ID: 8, Name: "normal", Grade: 12, GradeYear: 2026, Status: domain.KidStatusGraduated}
	kids.kids = []*domain.Kid{future, normal}

	require.NoError(t, svc.Run(context.Background()))
	require.Equal(t, domain.KidStatusActive, future.Status)
	require.Equal(t, 12, future.Grade)
	require.Equal(t, 2026, future.GradeYear)
	require.Equal(t, domain.KidStatusGraduated, normal.Status, "normal graduation stays terminal")
	require.Equal(t, 2026, normal.GradeYear)
}

func TestServiceRunRetriesIndependentEnqueues(t *testing.T) {
	ctx := t.Context()
	db, err := repository.Open(ctx, filepath.Join(t.TempDir(), "paperly.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	now := time.Date(2026, 9, 1, 12, 0, 0, 0, time.Local)
	svc, _, _, kids := newService(t, now)
	kids.kids = []*domain.Kid{{ID: 7, Grade: 7, GradeYear: 2025, Status: domain.KidStatusActive}}
	tasks := repository.NewTaskRepoSQLite(db)
	svc.tasks = tasks
	_, err = db.Write().ExecContext(ctx, `CREATE TRIGGER reject_tasks BEFORE INSERT ON tasks
		BEGIN SELECT RAISE(ABORT, 'write failed'); END`)
	require.NoError(t, err)
	err = svc.Run(ctx)
	require.ErrorContains(t, err, "enqueue grade for kid 7")
	require.ErrorContains(t, err, "enqueue backup task")

	_, err = db.Write().ExecContext(ctx, `DROP TRIGGER reject_tasks;
		CREATE TRIGGER reject_grades BEFORE INSERT ON tasks WHEN NEW.kind <> 3
		BEGIN SELECT RAISE(ABORT, 'grade failed'); END`)
	require.NoError(t, err)
	require.ErrorContains(t, svc.Run(ctx), "grade failed")
	backup, err := tasks.Claim(ctx)
	require.NoError(t, err)
	require.Equal(t, domain.TaskKindBackup, backup.Kind)
	require.NoError(t, tasks.Finish(ctx, backup.ID))
	n, err := tasks.ClearFinished(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, n)

	_, err = db.Write().ExecContext(ctx, `DROP TRIGGER reject_grades`)
	require.NoError(t, err)
	svc.tasks = repository.NewTaskRepoSQLite(db)
	require.NoError(t, svc.Run(ctx))
	grade, err := tasks.Claim(ctx)
	require.NoError(t, err)
	require.Equal(t, domain.TaskKindAdvanceGrade, grade.Kind)
	_, err = tasks.Claim(ctx)
	require.ErrorIs(t, err, domain.ErrNotFound)

	svc.WithClock(func() time.Time { return now.AddDate(0, 0, 1) })
	require.NoError(t, svc.Run(ctx))
	backup, err = tasks.Claim(ctx)
	require.NoError(t, err)
	require.Equal(t, domain.TaskKindBackup, backup.Kind)
}

func TestServiceRunDoubleRunIsHarmless(t *testing.T) {
	svc, repo, tasks, kids := newService(t, time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC))
	kids.kids = []*domain.Kid{{ID: 7, Grade: 7, GradeYear: 2025, Status: domain.KidStatusActive}}

	require.NoError(t, svc.Run(context.Background()))
	require.Len(t, tasks.inserted, 2, "首次运行：1 条年级推进 + 1 条 backup")
	require.NoError(t, svc.Run(context.Background()))
	require.Len(t, tasks.inserted, 2, "同日重试不重复入队")

	require.Equal(t, 2, countStr(repo.incs, metrics.MetricMaintenanceSuccess))
}

func countStr(xs []string, want string) int {
	n := 0
	for _, x := range xs {
		if x == want {
			n++
		}
	}
	return n
}
