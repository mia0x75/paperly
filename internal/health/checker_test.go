package health

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"paperly/internal/backup"
	"paperly/internal/domain"
)

// fakeOpsRepo allows injecting counts and errors.
type fakeOpsRepo struct {
	integrity    string
	integrityErr error
	size         int64
	sizeErr      error
	tag          string
	tagErr       error
}

func (f *fakeOpsRepo) VacuumInto(context.Context, string) error { return nil }
func (f *fakeOpsRepo) Optimize(context.Context) error           { return nil }
func (f *fakeOpsRepo) VerifyFileIntegrity(context.Context, string) (string, error) {
	return "ok", nil
}
func (f *fakeOpsRepo) IntegrityCheck(context.Context) (string, error) {
	return f.integrity, f.integrityErr
}
func (f *fakeOpsRepo) DBSize(context.Context) (int64, error) { return f.size, f.sizeErr }
func (f *fakeOpsRepo) ListSchemaMigrations(context.Context) ([]*domain.SchemaMigration, error) {
	return []*domain.SchemaMigration{}, nil
}

func (f *fakeOpsRepo) SchemaDisplayTag(context.Context) (string, error) {
	return f.tag, f.tagErr
}

// fakeMetricRepo provides the last successful backup time.
type fakeMetricRepo struct {
	latest map[string]time.Time
	found  map[string]bool
	err    error
}

func newFakeMetricRepo() *fakeMetricRepo {
	return &fakeMetricRepo{
		latest: map[string]time.Time{},
		found:  map[string]bool{},
	}
}

func (f *fakeMetricRepo) Inc(context.Context, string) error                      { return nil }
func (f *fakeMetricRepo) SetMax(context.Context, string, int) error              { return nil }
func (f *fakeMetricRepo) SetGauge(context.Context, string, int64) error          { return nil }
func (f *fakeMetricRepo) DeleteOlderThan(context.Context, string) (int64, error) { return 0, nil }

func (f *fakeMetricRepo) DeleteGaugeOlderThan(context.Context, string) (int64, error) { return 0, nil }
func (f *fakeMetricRepo) GaugeSeries(context.Context, []string, int) ([]domain.GaugePoint, error) {
	return nil, nil
}
func (f *fakeMetricRepo) LatestAt(_ context.Context, name string) (time.Time, bool, error) {
	if f.err != nil {
		return time.Time{}, false, f.err
	}
	return f.latest[name], f.found[name], nil
}

// fakeCursorRepo returns a fixed cursor.
type fakeCursorRepo struct {
	c   *domain.MaintenanceCursor
	err error
}

func (f *fakeCursorRepo) Get(context.Context, string) (*domain.MaintenanceCursor, error) {
	if f.err != nil {
		return nil, f.err
	}
	if f.c == nil {
		return nil, domain.ErrNotFound
	}
	return f.c, nil
}
func (f *fakeCursorRepo) Upsert(context.Context, *domain.MaintenanceCursor) error { return nil }
func (f *fakeCursorRepo) List(context.Context) ([]*domain.MaintenanceCursor, error) {
	return nil, nil
}

var testNow = time.Date(2026, 9, 28, 3, 0, 0, 0, time.UTC)

// newHealthy builds an all-green environment.
func newHealthy(t *testing.T) (*Service, *fakeOpsRepo, *fakeMetricRepo, *fakeCursorRepo, string) {
	t.Helper()
	ops := &fakeOpsRepo{integrity: "ok", size: 48 << 20, tag: "v1.0.0"}
	met := newFakeMetricRepo()
	met.found[domain.MetricBackupLastAt] = true
	met.latest[domain.MetricBackupLastAt] = testNow.Add(-2 * time.Hour)
	cur := &fakeCursorRepo{c: &domain.MaintenanceCursor{
		TaskName: domain.CursorTaskDailyMaintenance, LastID: 1250,
		LastStatus: domain.CursorStatusCompleted, LastRunAt: &testNow,
	}}
	dir := t.TempDir()

	svc := NewService(ops, met, cur, dir, func() ([]backup.Info, error) {
		return []backup.Info{{Integrity: "ok", CreatedAt: testNow.Add(-2*time.Hour).Format(time.RFC3339)}}, nil
	})
	svc.nowFn = func() time.Time { return testNow }
	return svc, ops, met, cur, dir
}

func find(r *Report, key string) Check {
	for _, c := range r.Checks {
		if c.Key == key {
			return c
		}
	}
	return Check{Key: "MISSING:" + key}
}

func TestHealthAllGreen(t *testing.T) {
	svc, _, _, _, _ := newHealthy(t)
	r := svc.Check(context.Background())
	require.Equal(t, StatusOK, r.Status, "全绿应为 ok；异常项: %+v", r.Checks)
	require.Len(t, r.Checks, 5)
	require.NotEmpty(t, r.Summary)
}

func TestHealthCoversRequiredItems(t *testing.T) {
	svc, _, _, _, _ := newHealthy(t)
	r := svc.Check(context.Background())
	keys := map[string]bool{}
	for _, c := range r.Checks {
		keys[c.Key] = true
	}
	for _, k := range []string{
		"database", "schema_version", "last_backup",
		"filesystem", "maintenance_cursor",
	} {
		require.True(t, keys[k], "缺少体检项 %s", k)
	}
}

func TestHealthSchemaVersionY4Dynamic(t *testing.T) {
	svc, ops, _, _, _ := newHealthy(t)
	ops.tag = "v1.0.0"
	r := svc.Check(context.Background())
	c := find(r, "schema_version")
	require.Equal(t, StatusOK, c.Status)
	require.Equal(t, "v1.0.0", c.Value, "必须动态读，不硬编码")

	// unknown -> warn rather than error/crash
	ops.tag = "unknown"
	r = svc.Check(context.Background())
	c = find(r, "schema_version")
	require.Equal(t, StatusWarn, c.Status, "空库应告警而非崩")
	require.Contains(t, c.Detail, "迁移")
}

func TestHealthDatabaseOversize(t *testing.T) {
	svc, ops, _, _, _ := newHealthy(t)
	ops.size = 5 << 30 // 5GB
	r := svc.Check(context.Background())
	c := find(r, "database")
	require.Equal(t, StatusWarn, c.Status)
	require.Contains(t, c.Value, "GB")
}

func TestHealthDatabaseIntegrityFail(t *testing.T) {
	svc, ops, _, _, _ := newHealthy(t)
	ops.integrity = "page 42 corrupt"
	r := svc.Check(context.Background())
	require.Equal(t, StatusError, r.Status)
	c := find(r, "database")
	require.Equal(t, StatusError, c.Status)
	require.Contains(t, c.Detail, "page 42 corrupt")
}

func TestHealthReadableBackupAge(t *testing.T) {
	svc, _, _, _, _ := newHealthy(t)
	created := testNow.Add(-25*time.Hour - time.Second)
	svc.listBackups = func() ([]backup.Info, error) {
		return []backup.Info{{CreatedAt: created.Format(time.RFC3339)}}, nil
	}
	require.Equal(t, StatusWarn, svc.checkLastBackup(t.Context()).Status)
	created = created.Add(time.Second)
	require.Equal(t, StatusOK, svc.checkLastBackup(t.Context()).Status)
	created = testNow.Add(time.Minute)
	require.Equal(t, StatusWarn, svc.checkLastBackup(t.Context()).Status)
}

func TestHealthRecentBackupMissing(t *testing.T) {
	svc, _, met, _, _ := newHealthy(t)
	svc.listBackups = backup.NewService(nil, met, svc.dataDir).List
	met.latest[domain.MetricBackupLastAt] = testNow.Add(-30 * time.Minute)
	require.Equal(t, StatusWarn, svc.checkLastBackup(t.Context()).Status)
}

func TestHealthLastBackupStaleAndNever(t *testing.T) {
	svc, _, met, _, _ := newHealthy(t)
	// 3 days ago -> warn
	met.latest[domain.MetricBackupLastAt] = testNow.AddDate(0, 0, -3)
	c := find(svc.Check(context.Background()), "last_backup")
	require.Equal(t, StatusWarn, c.Status)
	require.Contains(t, c.Detail, "超过")

	// Never backed up -> warn and prompt to back up immediately
	met.found[domain.MetricBackupLastAt] = false
	c = find(svc.Check(context.Background()), "last_backup")
	require.Equal(t, StatusWarn, c.Status)
	require.Equal(t, "从未备份", c.Value)
}

func TestHealthLastBackupFutureIsInvalid(t *testing.T) {
	svc, _, met, _, _ := newHealthy(t)
	met.latest[domain.MetricBackupLastAt] = testNow.Add(30 * 24 * time.Hour) // 720h ahead
	c := find(svc.Check(context.Background()), "last_backup")
	require.Equal(t, StatusWarn, c.Status, "future timestamp must warn, never report healthy")
	require.Contains(t, c.Detail, "晚于当前时间")
	require.Contains(t, c.Detail, "720h")
	require.NotContains(t, c.Detail, "距今")
}

func TestHealthMaintenanceCursorErrors(t *testing.T) {
	svc, _, _, cur, _ := newHealthy(t)
	cur.c.LastStatus = domain.CursorStatusFailed
	require.Equal(t, StatusError, svc.Check(t.Context()).Status)
	cur.c.LastStatus = domain.CursorStatusPending
	require.Equal(t, "未运行", svc.checkMaintenanceCursor(t.Context()).Value)
	cur.err = errors.New("table locked")
	c := svc.checkMaintenanceCursor(t.Context())
	require.Equal(t, StatusError, c.Status)
	require.Equal(t, "读取失败", c.Value)
	require.Contains(t, c.Detail, "table locked")
}

func TestHealthCompletedMaintenanceAge(t *testing.T) {
	svc, _, _, cur, _ := newHealthy(t)
	for age, want := range map[time.Duration]CheckStatus{
		21 * 24 * time.Hour: StatusWarn, 25 * time.Hour: StatusOK,
		25*time.Hour + time.Second: StatusWarn, -time.Hour: StatusWarn,
	} {
		last := testNow.Add(-age)
		cur.c.LastRunAt = &last
		require.Equal(t, want, svc.checkMaintenanceCursor(t.Context()).Status, "age %s", age)
	}
	cur.c.LastRunAt = nil
	require.Equal(t, StatusWarn, svc.checkMaintenanceCursor(t.Context()).Status)
}

func TestHealthMaintenanceCursorRunning(t *testing.T) {
	svc, _, _, cur, _ := newHealthy(t)
	cur.c.LastStatus = domain.CursorStatusRunning
	c := find(svc.Check(context.Background()), "maintenance_cursor")
	require.Equal(t, StatusWarn, c.Status, "未跑完 = 可续跑，应告警")
	require.Contains(t, c.Value, "1250")

	cur.c = nil // never ran
	c = find(svc.Check(context.Background()), "maintenance_cursor")
	require.Equal(t, StatusWarn, c.Status)
	require.Equal(t, "未运行", c.Value)
}

func TestHealthMetricReadErrorDegrades(t *testing.T) {
	svc, _, met, _, _ := newHealthy(t)
	met.err = errors.New("table locked")
	r := svc.Check(context.Background())
	// A single item failing does not interrupt the whole — the rest still reach
	// their conclusions
	require.Equal(t, StatusError, r.Status)
	require.Equal(t, StatusError, find(r, "last_backup").Status)
	// Unaffected items stay ok
	require.Equal(t, StatusOK, find(r, "schema_version").Status)
	require.Equal(t, StatusOK, find(r, "database").Status)
}

func TestHealthFilesystemIgnoresBackupTree(t *testing.T) {
	svc, _, _, _, dir := newHealthy(t)
	usage := DiskUsage{Total: 100 << 30, Free: 5 << 30}
	before := svc.checkFilesystem(usage, true)
	backup := filepath.Join(dir, "backup", "daily")
	require.NoError(t, os.MkdirAll(backup, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(backup, "snapshot.db"), make([]byte, 4096), 0o600))
	require.Equal(t, before, svc.checkFilesystem(usage, true))
}

func TestFilesystemWarnsOnWholeDiskUsage(t *testing.T) {
	svc, _, _, _, _ := newHealthy(t)
	for _, tc := range []struct {
		free    uint64
		status  CheckStatus
		percent string
	}{
		{11, StatusOK, "89.0%"}, {10, StatusOK, "90.0%"},
		{9, StatusWarn, "91.0%"}, {1, StatusWarn, "99.0%"}, {0, StatusWarn, "100.0%"},
	} {
		c := svc.checkFilesystem(DiskUsage{Total: 100 << 30, Free: tc.free << 30}, true)
		require.Equal(t, tc.status, c.Status)
		require.Contains(t, c.Value, tc.percent)
	}
	require.Equal(t, StatusWarn, svc.checkFilesystem(DiskUsage{Total: 1, Free: 2}, true).Status)
	require.Equal(t, StatusWarn, svc.checkFilesystem(DiskUsage{}, true).Status)
	require.Equal(t, StatusOK, svc.checkFilesystem(DiskUsage{}, false).Status)
	svc.dataDir = filepath.Join(svc.dataDir, "missing")
	require.Equal(t, StatusWarn, svc.checkFilesystem(DiskUsage{}, false).Status)
}

func TestHumanBytes(t *testing.T) {
	cases := map[int64]string{
		512:                    "512 B",
		1024:                   "1.0 KB",
		48 * 1024 * 1024:       "48.0 MB",
		5 * 1024 * 1024 * 1024: "5.0 GB",
	}
	for in, want := range cases {
		require.Equal(t, want, HumanBytes(in), "HumanBytes(%d)", in)
	}
}

func (m *fakeOpsRepo) WithTx(tx domain.Tx) domain.OpsRepository { return m }

func (m *fakeCursorRepo) WithTx(tx domain.Tx) domain.MaintenanceCursorRepository { return m }

func (m *fakeMetricRepo) WithTx(tx domain.Tx) domain.SystemMetricsRepository { return m }
