package backup

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"paperly/internal/domain"
	"paperly/internal/repository"
)

// fakeOpsRepo records calls and can inject failures.
type fakeOpsRepo struct {
	onVerify     func(string)
	onVacuum     func()
	vacuumErr    error
	verifyResult string
	verifyErr    error
	vacuumPaths  []string
}

func (f *fakeOpsRepo) VacuumInto(_ context.Context, dest string) error {
	if f.onVacuum != nil {
		f.onVacuum()
	}
	f.vacuumPaths = append(f.vacuumPaths, dest)
	if f.vacuumErr != nil {
		if err := os.WriteFile(dest, []byte("partial"), 0o600); err != nil {
			return err
		}
		return f.vacuumErr
	}
	// Simulate VACUUM INTO actually producing an openable SQLite file.
	return os.WriteFile(dest, []byte("SQLite format 3\x00fake"), 0o600)
}

func (*fakeOpsRepo) FinishBackupTask(context.Context, string, int64) error { return nil }

func (*fakeOpsRepo) CheckBackupPages(context.Context, string, func(domain.Page) error) error {
	return nil
}

func (f *fakeOpsRepo) VerifyFileIntegrity(_ context.Context, path string) (string, error) {
	if f.onVerify != nil {
		f.onVerify(path)
	}
	if f.verifyErr != nil {
		return "", f.verifyErr
	}
	if f.verifyResult == "" {
		return "ok", nil
	}
	return f.verifyResult, nil
}

// fakeMetricRepo records the Inc/SetMax sequence.
type fakeMetricRepo struct {
	incs   []string
	maxSet map[string]int
	latest time.Time
	found  bool
	err    error
	incErr error
}

// count returns how many times a metric was Inc'd.
func (f *fakeMetricRepo) count(name string) int {
	n := 0
	for _, m := range f.incs {
		if m == name {
			n++
		}
	}
	return n
}

func newFakeMetricRepo() *fakeMetricRepo {
	return &fakeMetricRepo{maxSet: map[string]int{}}
}

func (f *fakeMetricRepo) Inc(_ context.Context, name string) error {
	f.incs = append(f.incs, name)
	return f.incErr
}

func (f *fakeMetricRepo) SetMax(_ context.Context, name string, n int) error {
	if n > f.maxSet[name] {
		f.maxSet[name] = n
	}
	return nil
}

func (f *fakeMetricRepo) LatestAt(_ context.Context, name string) (time.Time, bool, error) {
	if f.err != nil {
		return time.Time{}, false, f.err
	}
	if name == domain.MetricBackupLastAt {
		return f.latest, f.found, nil
	}
	return time.Time{}, false, nil
}

func (f *fakeMetricRepo) SetGauge(context.Context, string, int64) error { return nil }

func (f *fakeMetricRepo) DeleteOlderThan(context.Context, string) (int64, error) { return 0, nil }

func (f *fakeMetricRepo) DeleteGaugeOlderThan(context.Context, string) (int64, error) { return 0, nil }
func (f *fakeMetricRepo) GaugeSeries(context.Context, []string, int) ([]domain.GaugePoint, error) {
	return nil, nil
}

// newTestService builds a backup service with a fixed time.
func newTestService(t *testing.T, now time.Time) (*Service, *fakeOpsRepo, *fakeMetricRepo, string) {
	t.Helper()
	ops := &fakeOpsRepo{}
	met := newFakeMetricRepo()
	dir := t.TempDir()
	svc := NewService(ops, met, dir)
	svc.nowFn = func() time.Time { return now }
	return svc, ops, met, dir
}

func TestAutomaticBackupRestoreDoesNotReplayItself(t *testing.T) {
	ctx := t.Context()
	svc, _, _, root := newTestService(t, fixedNow())
	db, err := repository.Open(ctx, filepath.Join(root, "main.db"))
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	svc.opsRepo = repository.NewOpsRepoSQLite(db)
	tasks := repository.NewTaskRepoSQLite(db)
	backup := &domain.Task{Kind: domain.TaskKindBackup, Detail: "{}"}
	inserted, err := tasks.InsertBackupOnce(ctx, 20260101, backup)
	require.NoError(t, err)
	require.True(t, inserted)
	task, err := tasks.Claim(ctx)
	require.NoError(t, err)
	_, _, err = svc.CreateAutomatic(ctx, task.ID+1)
	require.ErrorIs(t, err, domain.ErrNotFound)
	markers, err := filepath.Glob(filepath.Join(svc.backupRoot(), "*", "*.creating"))
	require.NoError(t, err)
	require.Empty(t, markers)

	m, _, err := svc.CreateAutomatic(ctx, task.ID)
	require.NoError(t, err)
	live, err := tasks.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, domain.TaskStatusRunning, live.Status)
	path := filepath.Join(svc.backupRoot(), m.Tier, m.DBFile)
	require.NoFileExists(t, path+"-wal")
	require.NoFileExists(t, path+"-shm")
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	restored := filepath.Join(root, "restored.db")
	require.NoError(t, os.WriteFile(restored, data, 0o600))
	copyDB, err := repository.Open(ctx, restored)
	require.NoError(t, err)
	defer func() { require.NoError(t, copyDB.Close()) }()
	queue := repository.NewTaskRepoSQLite(copyDB)
	require.NoError(t, queue.RecoverInterrupted(ctx))
	inserted, err = queue.InsertBackupOnce(ctx, 20260102, backup)
	require.NoError(t, err)
	require.True(t, inserted)
	counts, err := queue.CountByStatus(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, counts[domain.TaskStatusPending])
	completed, err := queue.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, domain.TaskStatusDone, completed.Status)
	require.NotNil(t, completed.FinishedAt)
}

func TestCreateChecksSnapshotPagesBeforePublishing(t *testing.T) {
	svc, _, metrics, root := newTestService(t, fixedNow())
	db, err := repository.Open(t.Context(), filepath.Join(root, "main.db"))
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	svc.opsRepo = repository.NewOpsRepoSQLite(db)
	dir := filepath.Join(svc.backupRoot(), "weekly")
	require.NoError(t, os.MkdirAll(dir, 0o750))
	for i := 1; i <= WeeklyKeep; i++ {
		ts := fixedNow().Add(-time.Duration(i) * time.Hour).Format(backupTimestampLayout)
		dbPath := filepath.Join(dir, backupFilePrefix+ts+".db")
		_, err = db.Write().Exec(`VACUUM INTO ?`, dbPath)
		require.NoError(t, err)
		info, err := os.Stat(dbPath)
		require.NoError(t, err)
		m := Manifest{Timestamp: ts, Tier: "weekly", DBFile: backupFilePrefix + ts + ".db",
			DBBytes: info.Size(), DBIntegrity: "ok", CreatedAt: fixedNow().Format(time.RFC3339)}
		require.NoError(t, svc.writeManifest(dir, ts, &m))
	}
	_, err = db.Write().Exec(`INSERT INTO exams(id, uploaded_by) VALUES (1,1)`)
	require.NoError(t, err)
	_, err = db.Write().Exec(`INSERT INTO pages(exam_id,page_index,file_path,sha256) VALUES (1,1,'assets/page.webp',?)`, fmt.Sprintf("%x", sha256.Sum256([]byte("good"))))
	require.NoError(t, err)
	reject := func(reason string) {
		t.Helper()
		m, n, err := svc.Create(t.Context())
		require.ErrorContains(t, err, reason)
		require.Nil(t, m)
		require.Zero(t, n)
		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		require.Len(t, entries, WeeklyKeep*2)
		require.Zero(t, metrics.count(domain.MetricBackupSuccess))
	}
	reject("page.webp")
	stale := filepath.Join(dir, copiedDirName("assets", fixedNow().Format(backupTimestampLayout)))
	require.NoError(t, os.Mkdir(stale, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(stale, "page.webp"), []byte("good"), 0o600))
	_, _, err = svc.Create(t.Context())
	require.ErrorIs(t, err, os.ErrExist)
	require.NoError(t, os.RemoveAll(stale))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "assets"), 0o750))
	page := filepath.Join(root, "assets", "page.webp")
	require.NoError(t, os.WriteFile(page, []byte("oops"), 0o600))
	reject("SHA-256")
	require.NoError(t, os.WriteFile(page, []byte("good"), 0o600))
	_, err = db.Write().Exec(`INSERT INTO tasks(kind) VALUES (?)`, domain.TaskKindReorderPages)
	require.NoError(t, err)
	// A premature copy would fail on the broken link before reporting the reorder.
	broken := filepath.Join(root, "assets", "broken")
	require.NoError(t, os.Symlink("missing", broken))
	reject("reorder")
	require.NoError(t, os.Remove(broken))
	require.True(t, svc.AssetLock.TryLock())
	svc.AssetLock.Unlock()
	_, err = db.Write().Exec(`UPDATE tasks SET status=? WHERE kind=?`, domain.TaskStatusDone, domain.TaskKindReorderPages)
	require.NoError(t, err)
	m, n, err := svc.Create(t.Context())
	require.NoError(t, err)
	require.Equal(t, 1, n)
	t.Run("export checks snapshot page digest", func(t *testing.T) {
		require.NoError(t, os.Remove(page))
		r, err := svc.StreamExport(t.Context(), m.DBFile)
		require.NoError(t, err)
		tarNames(t, r)
		require.NoError(t, os.WriteFile(filepath.Join(stale, "page.webp"), []byte("oops"), 0o600))
		r, err = svc.StreamExport(t.Context(), m.DBFile)
		if r != nil {
			require.NoError(t, r.Close())
		}
		require.ErrorContains(t, err, "SHA-256")
	})
}

func TestBackupLegacyPagePath(t *testing.T) {
	svc, _, _, root := newTestService(t, fixedNow())
	db, err := repository.Open(t.Context(), filepath.Join(root, "main.db"))
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	svc.opsRepo = repository.NewOpsRepoSQLite(db)
	_, err = db.Write().Exec(`INSERT INTO exams(id, uploaded_by) VALUES (1,1)`)
	require.NoError(t, err)
	_, err = db.Write().Exec(`INSERT INTO pages(exam_id,page_index,file_path,sha256) VALUES (1,1,?,?)`,
		`C:\old\assets\exams\1\page_002.webp`, fmt.Sprintf("%x", sha256.Sum256([]byte("good"))))
	require.NoError(t, err)
	dir := filepath.Join(root, "assets", "exams", "1")
	require.NoError(t, os.MkdirAll(dir, 0o750))
	for _, name := range []string{"page_001.webp", "page_002.webp"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("good"), 0o600))
	}
	_, _, err = svc.Create(t.Context())
	require.ErrorContains(t, err, "invalid page path")
	_, err = db.Write().Exec(`UPDATE pages SET file_path=? WHERE exam_id=1`, `C:\old\assets\exams\1\page_001.webp`)
	require.NoError(t, err)
	_, _, err = svc.Create(t.Context())
	require.NoError(t, err)
}

type cancelDuringCopy struct {
	context.Context
	cancel context.CancelFunc
	target string
	bytes  int64
}

func (c *cancelDuringCopy) Err() error {
	if st, err := os.Stat(c.target); err == nil && st.Size() > 0 {
		c.bytes = st.Size()
		c.cancel()
	}
	return c.Context.Err()
}

func TestCreateCancelsDuringAssetCopy(t *testing.T) {
	svc, _, metrics, root := newTestService(t, fixedNow())
	assets := filepath.Join(root, "assets")
	require.NoError(t, os.Mkdir(assets, 0o750))
	const size = 1 << 20
	require.NoError(t, os.WriteFile(filepath.Join(assets, "page"), make([]byte, size), 0o600))
	dir := filepath.Join(svc.backupRoot(), "weekly")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	request := &cancelDuringCopy{Context: ctx, cancel: cancel, target: filepath.Join(dir, "assets_20260928_030000", "page")}
	_, _, err := svc.Create(request)
	require.ErrorIs(t, err, context.Canceled)
	require.Positive(t, request.bytes)
	require.Less(t, request.bytes, int64(size))
	require.True(t, svc.AssetLock.TryLock())
	svc.AssetLock.Unlock()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries)
	require.Zero(t, metrics.count(domain.MetricBackupSuccess))
}

func TestBackupLocksAssets(t *testing.T) {
	svc, ops, _, _ := newTestService(t, fixedNow())
	ops.onVacuum = func() { require.False(t, svc.AssetLock.TryLock()) }
	_, _, err := svc.Create(t.Context())
	require.NoError(t, err)
	require.True(t, svc.AssetLock.TryLock())
	svc.AssetLock.Unlock()
}

func TestCancelDuringRetentionStopsBeforePruning(t *testing.T) {
	svc, ops, _, _ := newTestService(t, fixedNow())
	dir := filepath.Join(svc.backupRoot(), "weekly")
	require.NoError(t, os.MkdirAll(dir, 0o750))
	for i := 1; i <= WeeklyKeep+1; i++ {
		seedSnapshot(t, dir, fixedNow().Add(-time.Duration(i)*time.Second).Format(backupTimestampLayout))
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	checks := 0
	ops.onVerify = func(string) { checks++; cancel() }
	_, _, err := svc.Create(ctx)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, checks)
	items, err := svc.List()
	require.NoError(t, err)
	require.Len(t, items, WeeklyKeep+1)
}

func TestBackupCreationSerializedDuringRetention(t *testing.T) {
	svc, ops, _, _ := newTestService(t, fixedNow())
	first, _, err := svc.Create(t.Context())
	require.NoError(t, err)
	svc.nowFn = func() time.Time { return fixedNow().Add(time.Hour) }
	checked := 0
	ops.onVerify = func(path string) {
		if filepath.Base(path) != first.DBFile {
			return
		}
		checked++
		require.True(t, svc.AssetLock.TryLock())
		svc.AssetLock.Unlock()
		require.False(t, svc.createMu.TryLock(), "retention must exclude other creators")
	}
	_, _, err = svc.CreateAutomatic(t.Context(), 1)
	require.NoError(t, err)
	require.Zero(t, checked, "no deletion possible below the retention limit")
	for i := 2; i <= WeeklyKeep; i++ {
		svc.nowFn = func() time.Time { return fixedNow().Add(time.Duration(i) * time.Hour) }
		_, _, err = svc.Create(t.Context())
		require.NoError(t, err)
	}
	require.Equal(t, 1, checked, "verify before pruning only")
}

func TestBackupRetentionOutsideAssetLock(t *testing.T) {
	svc, _, _, root := newTestService(t, fixedNow())
	db, err := repository.Open(t.Context(), filepath.Join(root, "main.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	svc.opsRepo = repository.NewOpsRepoSQLite(db)
	// Pre-populate the weekly tier to its retention limit.
	dir := filepath.Join(svc.backupRoot(), "weekly")
	require.NoError(t, os.MkdirAll(dir, 0o750))
	for i := 1; i <= WeeklyKeep; i++ {
		ts := fixedNow().Add(-time.Duration(i) * time.Hour).Format(backupTimestampLayout)
		dbPath := filepath.Join(dir, backupFilePrefix+ts+".db")
		_, err = db.Write().Exec(`VACUUM INTO ?`, dbPath)
		require.NoError(t, err)
		info, err := os.Stat(dbPath)
		require.NoError(t, err)
		m := Manifest{Timestamp: ts, Tier: "weekly", DBFile: backupFilePrefix + ts + ".db",
			DBBytes: info.Size(), DBIntegrity: "ok", CreatedAt: fixedNow().Format(time.RFC3339)}
		require.NoError(t, svc.writeManifest(dir, ts, &m))
	}
	_, pruned, err := svc.Create(t.Context())
	require.NoError(t, err)
	require.Positive(t, pruned, "post-publish retention pruned the overflow")
	require.True(t, svc.AssetLock.TryLock(), "lock must be free after create returns")
	svc.AssetLock.Unlock()
}

func TestListUsesCheapCheck(t *testing.T) {
	svc, _, _, dir := newTestService(t, fixedNow())
	d := filepath.Join(dir, "backup", "weekly")
	require.NoError(t, os.MkdirAll(d, 0o750))
	// Two valid snapshots.
	for _, ts := range []string{"20260926_030000", "20260927_030000"} {
		name := backupFilePrefix + ts + ".db"
		require.NoError(t, os.WriteFile(filepath.Join(d, name), []byte("x"), 0o600))
		m := Manifest{Timestamp: ts, Tier: "weekly", DBFile: name, DBBytes: 1,
			DBIntegrity: "ok", CreatedAt: fixedNow().Format(time.RFC3339)}
		require.NoError(t, svc.writeManifest(d, ts, &m))
	}
	items, err := svc.List()
	require.NoError(t, err)
	require.Len(t, items, 2, "both snapshots pass the cheap size check")
	// Corrupt the db of the first (oldest) snapshot to a different size.
	// The list should still show 1 (the intact one) but flag the damaged one.
	corrupt := items[1].FileName // oldest is last in descending order
	require.NoError(t, os.WriteFile(filepath.Join(d, corrupt), []byte("xy"), 0o600))
	items2, err := svc.List()
	require.ErrorContains(t, err, corrupt)
	require.Len(t, items2, 1, "size-mismatched snapshot is excluded by cheap check")
	require.Equal(t, "20260927_030000", items2[0].Timestamp)
	require.NoError(t, os.Remove(filepath.Join(d, corrupt)))
	items2, err = svc.List()
	require.ErrorContains(t, err, corrupt)
	require.Len(t, items2, 1)
	m := Manifest{Timestamp: items2[0].Timestamp, Tier: "weekly", DBFile: items2[0].FileName,
		DBBytes: 1, AssetsBytes: 10, DBIntegrity: "ok", CreatedAt: items2[0].CreatedAt}
	require.NoError(t, svc.writeManifest(d, m.Timestamp, &m))
	items2, err = svc.List()
	require.ErrorContains(t, err, m.DBFile)
	require.Empty(t, items2)
}

func TestBackupCreateHappyPath(t *testing.T) {
	now := time.Date(2026, 9, 28, 3, 0, 0, 0, time.UTC) // 2026-09-28 is Monday
	svc, ops, met, dir := newTestService(t, now)

	m, pruned, err := svc.Create(context.Background())
	require.NoError(t, err)
	require.Equal(t, 0, pruned)
	require.Equal(t, string(tierWeekly), m.Tier)
	require.Equal(t, "20260928_030000", m.Timestamp)
	require.Equal(t, "ok", m.DBIntegrity)
	require.Greater(t, m.DBBytes, int64(0))

	require.FileExists(t, filepath.Join(dir, "backup", "weekly", "paperly_20260928_030000.db"))
	require.FileExists(t, filepath.Join(dir, "backup", "weekly", "paperly_20260928_030000.manifest.json"))
	require.Len(t, ops.vacuumPaths, 1)

	require.Contains(t, met.incs, domain.MetricBackupSuccess)
	require.Equal(t, 1, met.maxSet[domain.MetricBackupLastAt], "备份成功要写 last_at 标记")

	blob, err := os.ReadFile(filepath.Join(dir, "backup", "weekly", "paperly_20260928_030000.manifest.json"))
	require.NoError(t, err)
	var back Manifest
	require.NoError(t, json.Unmarshal(blob, &back))
	require.Equal(t, m.Timestamp, back.Timestamp)
}

func TestCreateSameSecondPreservesBackup(t *testing.T) {
	svc, ops, _, dir := newTestService(t, fixedNow())
	require.NoError(t, os.Mkdir(filepath.Join(dir, "assets"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "assets", "page.png"), []byte("original"), 0o600))
	m, _, err := svc.Create(t.Context())
	require.NoError(t, err)
	ops.verifyErr = errors.New("second verification failed")
	_, _, err = svc.Create(t.Context())
	require.Error(t, err)
	d := filepath.Join(svc.backupRoot(), m.Tier)
	require.FileExists(t, filepath.Join(d, m.DBFile))
	require.FileExists(t, filepath.Join(d, backupFilePrefix+m.Timestamp+".manifest.json"))
	page, err := os.ReadFile(filepath.Join(d, "assets_"+m.Timestamp, "page.png"))
	require.NoError(t, err)
	require.Equal(t, "original", string(page))
	require.Len(t, ops.vacuumPaths, 1)
}

func TestBackupCreateTierRouting(t *testing.T) {
	cases := []struct {
		name string
		when time.Time
		want tier
	}{
		{"月初归 monthly", time.Date(2026, 9, 1, 3, 0, 0, 0, time.UTC), tierMonthly},
		{"周一归 weekly", time.Date(2026, 9, 7, 3, 0, 0, 0, time.UTC), tierWeekly},
		{"平日归 daily", time.Date(2026, 9, 10, 3, 0, 0, 0, time.UTC), tierDaily},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			require.Equal(t, c.want, tierFor(c.when))
		})
	}
	// The 1st falling on a Monday -> goes to monthly (keeps the most copies),
	// so weekly is not left empty from never being assigned.
	require.Equal(t, tierMonthly, tierFor(time.Date(2026, 6, 1, 3, 0, 0, 0, time.UTC)))
}

func TestBackupCreateVacuumFailRecordsFail(t *testing.T) {
	svc, ops, met, dir := newTestService(t, time.Date(2026, 9, 10, 3, 0, 0, 0, time.UTC))
	ops.vacuumErr = errors.New("disk full")

	_, _, err := svc.Create(context.Background())
	require.Error(t, err)
	require.Contains(t, met.incs, domain.MetricBackupFail)
	require.NotContains(t, met.incs, domain.MetricBackupSuccess)
	require.NoFileExists(t, filepath.Join(dir, "backup", "daily", "paperly_20260910_030000.db"))
}

func TestCreateReclaimsOnlyMarkedUnpublishedCopies(t *testing.T) {
	svc, ops, _, _ := newTestService(t, fixedNow())
	dir := filepath.Join(svc.backupRoot(), "weekly")
	require.NoError(t, os.MkdirAll(dir, 0o750))
	stem := func(ts string) string { return filepath.Join(dir, backupFilePrefix+ts) }
	mark := func(ts string) {
		require.NoError(t, os.WriteFile(stem(ts)+".creating", []byte("weekly/paperly_"+ts+".db"), 0o600))
	}
	const interrupted = "20260928_020000"
	mark(interrupted)
	require.NoError(t, os.WriteFile(stem(interrupted)+".db", []byte("partial"), 0o600))
	assets := filepath.Join(dir, "assets_"+interrupted)
	require.NoError(t, os.Mkdir(assets, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(assets, "page"), []byte("partial"), 0o600))
	const published = "20260928_010000"
	seedSnapshot(t, dir, published)
	mark(published)
	legacy := stem("20260928_000000")
	require.NoError(t, os.WriteFile(legacy+".db", []byte("original"), 0o600))
	require.NoError(t, os.WriteFile(legacy+".creating", []byte("unknown"), 0o600))
	ops.onVacuum = func() {
		require.NoDirExists(t, assets)
		require.NoFileExists(t, stem(interrupted)+".db")
		require.NoFileExists(t, stem(interrupted)+".creating")
		data, err := os.ReadFile(stem("20260928_030000") + ".creating")
		require.NoError(t, err)
		require.Equal(t, "weekly/paperly_20260928_030000.db", string(data))
	}
	_, n, err := svc.Create(t.Context())
	require.NoError(t, err)
	require.Zero(t, n)
	require.FileExists(t, legacy+".db")
	require.FileExists(t, stem(published)+".db")
	require.NoFileExists(t, stem("20260928_030000")+".creating")
}

func TestBackupCreateIntegrityFailDeletesBadFile(t *testing.T) {
	svc, ops, met, dir := newTestService(t, time.Date(2026, 9, 10, 3, 0, 0, 0, time.UTC))
	ops.verifyResult = "corrupt page 42"

	_, _, err := svc.Create(context.Background())
	require.ErrorContains(t, err, "corrupt page 42")
	require.Contains(t, met.incs, domain.MetricBackupFail)
	// A bad backup must be deleted immediately; it must not linger in the
	// retention directory pretending to be a valid backup.
	require.NoFileExists(t, filepath.Join(dir, "backup", "daily", "paperly_20260910_030000.db"))
}

func TestBackupCreateVerifyErrDeletesFile(t *testing.T) {
	svc, ops, met, dir := newTestService(t, time.Date(2026, 9, 10, 3, 0, 0, 0, time.UTC))
	ops.verifyErr = errors.New("cannot open")

	_, _, err := svc.Create(context.Background())
	require.Error(t, err)
	require.Contains(t, met.incs, domain.MetricBackupFail)
	require.NoFileExists(t, filepath.Join(dir, "backup", "daily", "paperly_20260910_030000.db"))
}

func TestIncompleteBackupExcluded(t *testing.T) {
	svc, _, _, dir := newTestService(t, fixedNow())
	d := filepath.Join(dir, "backup", "weekly")
	require.NoError(t, os.MkdirAll(d, 0o750))
	name := "paperly_20260928_030000.db"
	require.NoError(t, os.WriteFile(filepath.Join(d, name), []byte("x"), 0o600))
	items, err := svc.List()
	require.NoError(t, err)
	require.Empty(t, items)
	_, err = svc.StreamExport(t.Context(), name)
	require.ErrorIs(t, err, ErrBackupNotFound)
}

func seedSnapshot(t *testing.T, dir, ts string) {
	t.Helper()
	name := backupFilePrefix + ts + ".db"
	require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600))
	m := Manifest{Timestamp: ts, Tier: filepath.Base(dir), DBFile: name, DBBytes: 1, DBIntegrity: "ok", CreatedAt: fixedNow().Format(time.RFC3339)}
	require.NoError(t, new(Service).writeManifest(dir, ts, &m))
}

func TestRetentionRetriesAssetRemoval(t *testing.T) {
	svc, _, _, _ := newTestService(t, fixedNow())
	dir := filepath.Join(svc.backupRoot(), "weekly")
	require.NoError(t, os.MkdirAll(dir, 0o750))
	for i := 0; i <= WeeklyKeep; i++ {
		seedSnapshot(t, dir, fixedNow().Add(time.Duration(i)*time.Second).Format(backupTimestampLayout))
	}
	ts := fixedNow().Format(backupTimestampLayout)
	assets := filepath.Join(dir, copiedDirName("assets", ts))
	require.NoError(t, os.Mkdir(assets, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(assets, "page"), []byte("page"), 0o600))
	stem := filepath.Join(dir, backupFilePrefix+ts)
	blob, err := os.ReadFile(stem + ".manifest.json")
	require.NoError(t, err)
	var m Manifest
	require.NoError(t, json.Unmarshal(blob, &m))
	m.AssetsBytes = 4
	require.NoError(t, new(Service).writeManifest(dir, ts, &m))
	require.NoError(t, os.Chmod(assets, 0o500))
	defer func() { _ = os.Chmod(assets, 0o750) }()
	if err := os.WriteFile(filepath.Join(assets, "probe"), nil, 0o600); err == nil {
		t.Skip("filesystem permits writes to read-only directories")
	}
	n, err := svc.applyRetention(t.Context(), nil)
	require.ErrorIs(t, err, os.ErrPermission)
	require.Zero(t, n)
	require.NoFileExists(t, stem+".db")
	require.FileExists(t, stem+".pruning")
	require.NoError(t, os.Chmod(assets, 0o750))
	n, err = svc.applyRetention(t.Context(), nil)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	require.NoDirExists(t, assets)
	require.NoFileExists(t, stem+".pruning")
}

func TestRetentionResumesInterruptedPrune(t *testing.T) {
	svc, _, metrics, root := newTestService(t, fixedNow())
	dir := filepath.Join(svc.backupRoot(), "weekly")
	require.NoError(t, os.MkdirAll(dir, 0o750))
	ts := fixedNow().Add(-time.Hour).Format(backupTimestampLayout)
	seedSnapshot(t, dir, ts)
	stem := filepath.Join(dir, backupFilePrefix+ts)
	assets := filepath.Join(dir, copiedDirName("assets", ts))
	require.NoError(t, os.Mkdir(assets, 0o750))
	require.NoError(t, os.Rename(stem+".manifest.json", stem+".pruning"))
	// A nonempty directory makes removal fail even as root.
	require.NoError(t, os.Remove(stem+".db"))
	require.NoError(t, os.MkdirAll(stem+".db/block", 0o750))
	m, n, err := svc.Create(t.Context())
	require.NoError(t, err)
	require.NotNil(t, m)
	require.Zero(t, n)
	require.Equal(t, 1, metrics.count(domain.MetricBackupFail))
	require.FileExists(t, stem+".pruning")
	_, err = svc.StreamExport(t.Context(), filepath.Base(stem)+".db")
	require.ErrorIs(t, err, ErrBackupNotFound)
	require.NoError(t, os.RemoveAll(stem+".db"))
	// Simulate restarting after the DB was removed but assets remain.
	svc = NewService(&fakeOpsRepo{}, metrics, root)
	n, err = svc.applyRetention(t.Context(), nil)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	require.NoDirExists(t, assets)
	require.NoFileExists(t, stem+".pruning")
	require.FileExists(t, filepath.Join(dir, m.DBFile))
}

func TestRetentionIgnoresUntrustedMarkers(t *testing.T) {
	svc, _, _, _ := newTestService(t, fixedNow())
	m, _, err := svc.Create(t.Context())
	require.NoError(t, err)
	dir := filepath.Join(svc.backupRoot(), m.Tier)
	stem := filepath.Join(dir, backupFilePrefix+m.Timestamp)
	blob, err := os.ReadFile(stem + ".manifest.json")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(stem+".pruning", blob, 0o600))
	_, err = svc.applyRetention(t.Context(), nil)
	require.Error(t, err)
	require.FileExists(t, stem+".db")
	require.FileExists(t, stem+".manifest.json")
	require.NoError(t, os.Remove(stem+".manifest.json"))
	require.NoError(t, os.WriteFile(stem+".db", []byte("different"), 0o600))
	_, err = svc.applyRetention(t.Context(), nil)
	require.Error(t, err)
	require.FileExists(t, stem+".db")
}

func TestRetentionKeepsNewBackupAfterClockRollback(t *testing.T) {
	now := time.Date(2026, 9, 10, 3, 0, 0, 0, time.UTC)
	svc, _, _, _ := newTestService(t, now)
	dir := filepath.Join(svc.backupRoot(), "daily")
	require.NoError(t, os.MkdirAll(dir, 0o750))
	for i := 1; i <= DailyKeep; i++ {
		seedSnapshot(t, dir, now.Add(time.Duration(i)*time.Hour).Format(backupTimestampLayout))
	}
	m, n, err := svc.Create(t.Context())
	require.NoError(t, err)
	require.Equal(t, 1, n)
	snapshots, err := listBackupFiles(dir)
	require.NoError(t, err)
	require.Len(t, snapshots, DailyKeep)
	require.Contains(t, snapshots, *m)
}

func TestBackupListUsesCreationOrderAcrossTiersAfterClockRollback(t *testing.T) {
	now := time.Date(2026, 9, 10, 3, 0, 0, 0, time.UTC)
	svc, _, _, _ := newTestService(t, now)
	dailyDir := filepath.Join(svc.backupRoot(), "daily")
	weeklyDir := filepath.Join(svc.backupRoot(), "weekly")
	require.NoError(t, os.MkdirAll(dailyDir, 0o750))
	require.NoError(t, os.MkdirAll(weeklyDir, 0o750))
	dailyTS := now.Add(time.Hour).Format(backupTimestampLayout)
	weeklyTS := now.Add(2 * time.Hour).Format(backupTimestampLayout)
	seedSnapshot(t, dailyDir, dailyTS)
	seedSnapshot(t, weeklyDir, weeklyTS)

	newest, _, err := svc.Create(t.Context())
	require.NoError(t, err)
	require.Greater(t, newest.RetentionOrder, int64(0), "rollback backup must be ordered after existing copies")
	require.Less(t, newest.Timestamp, weeklyTS, "newest creation has an older wall-clock timestamp")

	items, err := svc.List()
	require.NoError(t, err)
	require.Len(t, items, 3)
	require.Equal(t, newest.DBFile, items[0].FileName, "newest creation must be listed first")
	require.Equal(t, backupFilePrefix+weeklyTS+".db", items[1].FileName)
	require.Equal(t, backupFilePrefix+dailyTS+".db", items[2].FileName)
}

func TestBackupListRejectsInvalidCreatedAt(t *testing.T) {
	svc, _, _, _ := newTestService(t, fixedNow())
	dir := filepath.Join(svc.backupRoot(), "daily")
	require.NoError(t, os.MkdirAll(dir, 0o750))
	ts := fixedNow().Format(backupTimestampLayout)
	seedSnapshot(t, dir, ts)
	stem := filepath.Join(dir, backupFilePrefix+ts)
	blob, err := os.ReadFile(stem + ".manifest.json")
	require.NoError(t, err)
	var m Manifest
	require.NoError(t, json.Unmarshal(blob, &m))
	m.CreatedAt = "not-a-time"
	require.NoError(t, new(Service).writeManifest(dir, ts, &m))

	items, err := svc.List()
	require.ErrorIs(t, err, ErrDamagedSnapshot)
	require.Empty(t, items)
}

func TestBackupRetentionKeepsTierLimits(t *testing.T) {
	// 2026-09-10 is Thursday -> daily tier
	now := time.Date(2026, 9, 10, 3, 0, 0, 0, time.UTC)
	svc, _, met, dir := newTestService(t, now)

	// Create 10 historical backups (file names with increasing timestamps)
	dailyDir := filepath.Join(dir, "backup", "daily")
	require.NoError(t, os.MkdirAll(dailyDir, 0o750))
	for i := 1; i <= 10; i++ {
		ts := now.AddDate(0, 0, -i).Format(backupTimestampLayout)
		seedSnapshot(t, dailyDir, ts)
	}

	// The 11th backup triggers the retention policy
	_, pruned, err := svc.Create(context.Background())
	require.NoError(t, err)
	require.Equal(t, 4, pruned, "11 份 - 保留 7 份 = 删 4 份")

	names, err := listBackupFiles(dailyDir)
	require.NoError(t, err)
	require.Len(t, names, DailyKeep, "保留上限 %d 生效", DailyKeep)
	require.Contains(t, met.incs, "backup_pruned")

	// The manifest of a pruned backup must be cleared too, leaving no orphan
	var manifests int
	entries, err := os.ReadDir(dailyDir)
	require.NoError(t, err)
	for _, e := range entries {
		if filepath.Ext(e.Name()) == ".json" {
			manifests++
		}
	}
	require.Equal(t, DailyKeep, manifests, "manifest 数应与备份数一致")
}

func TestBackupRetentionTiersIndependent(t *testing.T) {
	now := time.Date(2026, 9, 10, 3, 0, 0, 0, time.UTC)
	svc, _, _, dir := newTestService(t, now)

	// Create 3 daily (under 7, kept) and 6 weekly (over 4, prune 2)
	for tierName, n := range map[string]int{"daily": 3, "weekly": 6} {
		d := filepath.Join(dir, "backup", tierName)
		require.NoError(t, os.MkdirAll(d, 0o750))
		for i := 1; i <= n; i++ {
			ts := now.AddDate(0, 0, -i).Format(backupTimestampLayout)
			seedSnapshot(t, d, ts)
		}
	}

	_, pruned, err := svc.Create(context.Background())
	require.NoError(t, err)
	require.Equal(t, 2, pruned, "只 weekly 超限")

	weekly, err := listBackupFiles(filepath.Join(dir, "backup", "weekly"))
	require.NoError(t, err)
	require.Len(t, weekly, WeeklyKeep)
	daily, err := listBackupFiles(filepath.Join(dir, "backup", "daily"))
	require.NoError(t, err)
	require.Len(t, daily, 4, "daily 3+1=4 未超 7 不该删")
}

func TestRetentionDoesNotLetDamagedSnapshotsDisplaceHealthyCopy(t *testing.T) {
	svc, _, _, root := newTestService(t, time.Date(2026, 9, 7, 3, 0, 0, 0, time.UTC))
	now := time.Date(2026, 9, 7, 3, 0, 0, 0, time.UTC)
	svc.nowFn = func() time.Time { return now }
	require.NoError(t, os.Mkdir(filepath.Join(root, "assets"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(root, "assets", "page.png"), []byte("x"), 0o600))

	var manifests []Manifest
	for range WeeklyKeep {
		m, _, err := svc.Create(t.Context())
		require.NoError(t, err)
		manifests = append(manifests, *m)
		now = now.AddDate(0, 0, 7)
	}
	// Damage the three newer snapshots by removing their copied image; the directory remains.
	for _, m := range manifests[1:] {
		require.NoError(t, os.Remove(filepath.Join(svc.backupRoot(), m.Tier, copiedDirName("assets", m.Timestamp), "page.png")))
	}
	svc.nowFn = func() time.Time { return now }
	newest, _, err := svc.Create(t.Context())
	require.NoError(t, err)

	_, statErr := os.Stat(filepath.Join(svc.backupRoot(), manifests[0].Tier, manifests[0].DBFile))
	require.NoError(t, statErr, "oldest healthy snapshot must not be pruned")
	items, listErr := svc.List()
	require.ErrorIs(t, listErr, ErrDamagedSnapshot)
	require.Len(t, items, 2)
	require.Equal(t, newest.DBFile, items[0].FileName)
}

func TestBackupTierFailureIsIsolated(t *testing.T) {
	svc, _, _, _ := newTestService(t, fixedNow())
	weekly := filepath.Join(svc.backupRoot(), "weekly")
	require.NoError(t, os.MkdirAll(weekly, 0o750))
	for i := 0; i <= WeeklyKeep; i++ {
		seedSnapshot(t, weekly, fixedNow().Add(time.Duration(i)*time.Second).Format(backupTimestampLayout))
	}
	// A file in place of a tier directory makes ReadDir fail even as root.
	require.NoError(t, os.WriteFile(filepath.Join(svc.backupRoot(), "daily"), nil, 0o600))
	const name = "paperly_20260928_030004.db"
	t.Run("list", func(t *testing.T) {
		items, err := svc.List()
		require.ErrorContains(t, err, "daily")
		require.NotEmpty(t, items)
		require.Equal(t, name, items[0].FileName)
	})
	t.Run("export", func(t *testing.T) {
		r, err := svc.StreamExport(t.Context(), name)
		require.NoError(t, err)
		require.Contains(t, tarNames(t, r), "weekly/"+name)
		_, err = svc.StreamExport(t.Context(), "paperly_20260929_000000.db")
		require.ErrorContains(t, err, "daily")
		require.NotErrorIs(t, err, ErrBackupNotFound)
	})
	t.Run("retention", func(t *testing.T) {
		n, err := svc.applyRetention(t.Context(), nil)
		require.ErrorContains(t, err, "daily")
		require.Equal(t, 1, n)
		require.NoFileExists(t, filepath.Join(weekly, "paperly_20260928_030000.db"))
		require.FileExists(t, filepath.Join(weekly, name))
	})
}

func TestMalformedPublishedManifestWarnsWithHealthySibling(t *testing.T) {
	svc, _, _, _ := newTestService(t, fixedNow())
	dir := filepath.Join(svc.backupRoot(), "weekly")
	require.NoError(t, os.MkdirAll(dir, 0o750))
	seedSnapshot(t, dir, "20260928_030000")
	stem := filepath.Join(dir, "paperly_20260928_030001.manifest.")
	require.NoError(t, os.WriteFile(stem+"tmp", []byte("{"), 0o600))
	_, err := svc.List()
	require.NoError(t, err)
	require.NoError(t, os.Rename(stem+"tmp", stem+"json"))
	items, err := svc.List()
	require.ErrorIs(t, err, ErrDamagedSnapshot)
	require.Len(t, items, 1)
}

func TestBackupUnreadableManifestKeepsReadableSibling(t *testing.T) {
	svc, _, _, _ := newTestService(t, fixedNow())
	dir := filepath.Join(svc.backupRoot(), "weekly")
	require.NoError(t, os.MkdirAll(dir, 0o750))
	seedSnapshot(t, dir, "20260928_030000")
	seedSnapshot(t, dir, "20260928_030001")
	p := filepath.Join(dir, "paperly_20260928_030000.manifest.json")
	require.NoError(t, os.Chmod(p, 0))
	defer func() { require.NoError(t, os.Chmod(p, 0o600)) }()
	if _, err := os.ReadFile(p); err == nil {
		t.Skip("filesystem permits reading mode 000 files")
	}
	items, err := svc.List()
	require.ErrorIs(t, err, os.ErrPermission)
	require.Len(t, items, 1)
	r, err := svc.StreamExport(t.Context(), items[0].FileName)
	require.NoError(t, err)
	require.Contains(t, tarNames(t, r), "weekly/paperly_20260928_030001.db")
	_, err = svc.StreamExport(t.Context(), "paperly_20260928_030000.db")
	require.ErrorIs(t, err, os.ErrPermission)
}

func TestBackupListCrossTierSortedByTime(t *testing.T) {
	now := time.Date(2026, 9, 10, 3, 0, 0, 0, time.UTC)
	svc, _, _, dir := newTestService(t, now)

	// Create one daily (newer) and one weekly (older)
	dailyDir := filepath.Join(dir, "backup", "daily")
	weeklyDir := filepath.Join(dir, "backup", "weekly")
	require.NoError(t, os.MkdirAll(dailyDir, 0o750))
	require.NoError(t, os.MkdirAll(weeklyDir, 0o750))
	newer := now.Format(backupTimestampLayout)
	older := now.AddDate(0, 0, -3).Format(backupTimestampLayout)
	seedSnapshot(t, dailyDir, newer)
	seedSnapshot(t, weeklyDir, older)

	items, err := svc.List()
	require.NoError(t, err)
	require.Len(t, items, 2)
	require.Equal(t, newer, items[0].Timestamp, "按时间戳统一降序，不按层级分组")
	require.Equal(t, string(tierDaily), items[0].Tier)
}

func TestBackupListEmptyNoError(t *testing.T) {
	svc, _, _, _ := newTestService(t, time.Now())
	items, err := svc.List()
	require.NoError(t, err)
	require.Empty(t, items, "无备份目录应返回空而非报错")
}

func TestBackupLastBackupAt(t *testing.T) {
	svc, _, met, _ := newTestService(t, time.Now())
	met.found = true
	met.latest = time.Date(2026, 9, 27, 8, 0, 0, 0, time.UTC)
	ts, found, err := svc.LastBackupAt(context.Background())
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, 2026, ts.Year())

	met.found = false
	_, found, err = svc.LastBackupAt(context.Background())
	require.NoError(t, err)
	require.False(t, found)
}

func TestBackupCopiesAssets(t *testing.T) {
	now := time.Date(2026, 9, 10, 3, 0, 0, 0, time.UTC)
	svc, _, _, dir := newTestService(t, now)

	// Create the assets directory (exam page images)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "assets", "abc"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "assets", "abc", "p1.png"), []byte("PNG"), 0o600))
	stage := filepath.Join(dir, "assets", "tmp", "upload")
	require.NoError(t, os.MkdirAll(stage, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(stage, "new_0.webp"), []byte("pending"), 0o600))

	m, _, err := svc.Create(context.Background())
	require.NoError(t, err)
	require.Greater(t, m.AssetsBytes, int64(0), "assets 应被复制")
	items, err := svc.List()
	require.NoError(t, err)
	require.Len(t, items, 1)
	require.Equal(t, m.DBBytes, items[0].Bytes)
	blob, err := json.Marshal(items[0])
	require.NoError(t, err)
	var sizes struct {
		Total int64 `json:"total_bytes"`
	}
	require.NoError(t, json.Unmarshal(blob, &sizes))
	require.Equal(t, m.DBBytes+3, sizes.Total)

	ts := now.Format(backupTimestampLayout)
	require.FileExists(t, filepath.Join(dir, "backup", "daily", "assets_"+ts, "abc", "p1.png"))
	require.NoDirExists(t, filepath.Join(dir, "backup", "daily", "assets_"+ts, "tmp"))
}

func TestBackupCopiesMissingAssetsIsZero(t *testing.T) {
	now := time.Date(2026, 9, 10, 3, 0, 0, 0, time.UTC)
	svc, _, _, _ := newTestService(t, now)
	// A missing source directory is normal (no exams uploaded yet) -> 0 bytes, no
	// error
	m, _, err := svc.Create(context.Background())
	require.NoError(t, err)
	require.Equal(t, int64(0), m.AssetsBytes)
}

func TestCreatePreservesPreviousBackupArtifacts(t *testing.T) {
	for _, name := range []string{"assets_20260928_030000", "paperly_20260928_030000.manifest.json", "paperly_20260928_030000.pruning", "paperly_20260928_030000.creating", "paperly_20260928_030000.manifest.tmp"} {
		t.Run(name, func(t *testing.T) {
			svc, ops, _, root := newTestService(t, fixedNow())
			path := filepath.Join(root, "backup", "weekly", name)
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
			require.NoError(t, os.WriteFile(path, []byte("original"), 0o600))
			_, _, err := svc.Create(t.Context())
			require.ErrorIs(t, err, os.ErrExist)
			require.Empty(t, ops.vacuumPaths)
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, "original", string(data))
		})
	}
}

func TestCreateNoPartialBackupOnAssetsFailure(t *testing.T) {
	dir := t.TempDir()
	ops, met := &fakeOpsRepo{}, newFakeMetricRepo()
	svc := NewService(ops, met, dir)
	// 2026-09-27 is Sunday -> tier=daily (tierFor only switches on Monday/1st)
	svc.nowFn = func() time.Time { return time.Date(2026, 9, 27, 10, 0, 0, 0, time.UTC) }

	// The assets source dir must exist, otherwise copyDirInto takes the "no
	// exams uploaded yet" path and simply returns 0.
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "assets"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "assets", "a.png"), []byte("png"), 0o640))

	// Fail after the first page is copied, even when running as root.
	if err := os.Symlink("missing", filepath.Join(dir, "assets", "b.png")); err != nil {
		t.Skip(err)
	}
	bdir := filepath.Join(dir, "backup", "daily")

	_, _, err := svc.Create(context.Background())
	require.Error(t, err)

	// Key: the backup directory must not keep any artifact from this run
	entries, rerr := os.ReadDir(bdir)
	require.NoError(t, rerr)
	require.Empty(t, entries)
	require.Equal(t, 1, met.count(domain.MetricBackupFail), "失败必须记 backup_fail")
}

// TestCreateNoPartialBackupOnManifestFailure must also clean up when writing
// the manifest fails.
func TestCreateNoPartialBackupOnManifestFailure(t *testing.T) {
	dir := t.TempDir()
	ops, met := &fakeOpsRepo{}, newFakeMetricRepo()
	svc := NewService(ops, met, dir)
	svc.nowFn = func() time.Time { return time.Date(2026, 9, 27, 11, 0, 0, 0, time.UTC) }

	// The same-named .manifest.json is taken by a directory -> WriteFile will
	// fail with EISDIR
	bdir := filepath.Join(dir, "backup", "daily")
	ops.onVacuum = func() {
		require.NoError(t, os.Mkdir(filepath.Join(bdir, "paperly_20260927_110000.manifest.json"), 0o750))
	}

	_, _, err := svc.Create(context.Background())
	require.Error(t, err)
	_, statErr := os.Stat(filepath.Join(bdir, "paperly_20260927_110000.db"))
	require.True(t, os.IsNotExist(statErr), "manifest 写失败时 .db 也必须被清掉")
	require.Equal(t, 1, met.count(domain.MetricBackupFail))
}

// TestCreateSuccessDespiteMetricWriteFailure a broken metrics table must not
// report a successful backup as failed.
func TestCreateSuccessDespiteMetricWriteFailure(t *testing.T) {
	dir := t.TempDir()
	ops := &fakeOpsRepo{}
	met := newFakeMetricRepo()
	met.incErr = errors.New("system_metrics table is locked")
	svc := NewService(ops, met, dir)
	svc.nowFn = func() time.Time { return time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC) }

	m, pruned, err := svc.Create(context.Background())
	require.NoError(t, err, "备份已落盘且校验通过，不能因为指标写失败报 500")
	require.NotNil(t, m)
	require.Equal(t, 0, pruned)
	require.Equal(t, "ok", m.DBIntegrity)
}

func (m *fakeMetricRepo) WithTx(tx domain.Tx) domain.SystemMetricsRepository { return m }
