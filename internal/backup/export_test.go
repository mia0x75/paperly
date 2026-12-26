package backup

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// tarNames unpacks the export stream and returns all entry names.
func tarNames(t *testing.T, r io.ReadCloser) []string {
	t.Helper()
	defer func() { require.NoError(t, r.Close()) }()

	gz, err := gzip.NewReader(r)
	require.NoError(t, err)
	defer func() { require.NoError(t, gz.Close()) }()

	var names []string
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		names = append(names, hdr.Name)
		_, err = io.Copy(io.Discard, tr)
		require.NoError(t, err)
	}
	return names
}

func TestPreflightKeepsLatestBackupAfterClockRollback(t *testing.T) {
	now := time.Date(2026, 9, 10, 3, 0, 0, 0, time.UTC)
	svc, ops, _, root := newTestService(t, now)
	svc.nowFn = func() time.Time { return now }
	first, _, err := svc.Create(t.Context())
	require.NoError(t, err)
	r, err := svc.StreamExport(t.Context(), first.DBFile)
	require.NoError(t, err)
	defer func() { require.NoError(t, r.Close()) }()
	for range DailyKeep - 1 {
		now = now.Add(time.Minute)
		_, _, err = svc.Create(t.Context())
		require.NoError(t, err)
	}
	now = now.Add(-time.Hour)
	latest, _, err := svc.Create(t.Context())
	require.NoError(t, err)
	_, err = io.Copy(io.Discard, r)
	require.NoError(t, err)
	now = now.Add(time.Minute)
	ops.vacuumErr = errors.New("disk full")
	svc = NewService(ops, newFakeMetricRepo(), root)
	svc.nowFn = func() time.Time { return now }
	_, _, err = svc.Create(t.Context())
	require.ErrorIs(t, err, ops.vacuumErr)
	require.FileExists(t, filepath.Join(root, "backup", "daily", latest.DBFile))
}

func TestCreateReclaimsReleasedExportBeforeVacuum(t *testing.T) {
	now := time.Date(2026, 9, 10, 3, 0, 0, 0, time.UTC)
	svc, ops, _, _ := newTestService(t, now)
	svc.nowFn = func() time.Time { return now }
	m, _, err := svc.Create(t.Context())
	require.NoError(t, err)
	r, err := svc.StreamExport(t.Context(), m.DBFile)
	require.NoError(t, err)
	defer func() { require.NoError(t, r.Close()) }()
	for range DailyKeep {
		now = now.Add(time.Second)
		_, n, err := svc.Create(t.Context())
		require.NoError(t, err)
		require.Zero(t, n)
	}
	_, err = io.Copy(io.Discard, r)
	require.NoError(t, err)
	dir := filepath.Join(svc.backupRoot(), m.Tier)
	ops.onVacuum = func() {
		snapshots, err := listBackupFiles(dir)
		require.NoError(t, err)
		if len(snapshots) > DailyKeep {
			ops.vacuumErr = errors.New("disk full")
		}
		require.GreaterOrEqual(t, len(snapshots), DailyKeep)
	}
	now = now.Add(time.Second)
	_, n, err := svc.Create(t.Context())
	require.NoError(t, err)
	require.Equal(t, 2, n)
	require.NoFileExists(t, filepath.Join(dir, m.DBFile))
}

func TestRetentionProtectsActiveExports(t *testing.T) {
	now := fixedNow()
	svc, _, _, _ := newTestService(t, now)
	m, _, err := svc.Create(t.Context())
	require.NoError(t, err)
	first, err := svc.StreamExport(t.Context(), m.DBFile)
	require.NoError(t, err)
	defer func() { require.NoError(t, first.Close()) }()
	second, err := svc.StreamExport(t.Context(), m.DBFile)
	require.NoError(t, err)
	defer func() { require.NoError(t, second.Close()) }()
	dir := filepath.Join(svc.backupRoot(), m.Tier)
	for i := 1; i <= WeeklyKeep; i++ {
		seedSnapshot(t, dir, now.Add(time.Duration(i)*time.Second).Format(backupTimestampLayout))
	}
	seedSnapshot(t, dir, now.Add(-time.Second).Format(backupTimestampLayout))
	pruned, err := svc.applyRetention(t.Context(), nil)
	require.NoError(t, err)
	require.Equal(t, 1, pruned, "仅清理未下载的旧备份")
	_, err = io.Copy(io.Discard, first)
	require.NoError(t, err)
	pruned, err = svc.applyRetention(t.Context(), nil)
	require.NoError(t, err)
	require.Zero(t, pruned, "第二个下载仍在进行")
	require.NoError(t, second.Close())
	require.Eventually(t, func() bool {
		n, err := svc.applyRetention(t.Context(), nil)
		return err == nil && n == 1
	}, time.Second, time.Millisecond)
	require.NoFileExists(t, filepath.Join(dir, m.DBFile))
}

func TestStreamExportRejectsCorruptDatabase(t *testing.T) {
	svc, ops, _, _ := newTestService(t, fixedNow())
	m, _, err := svc.Create(t.Context())
	require.NoError(t, err)
	ops.verifyResult = "*** in database main *** page 4 is damaged"
	r, err := svc.StreamExport(t.Context(), m.DBFile)
	if r != nil {
		defer func() { require.NoError(t, r.Close()) }()
	}
	require.Nil(t, r)
	require.ErrorIs(t, err, ErrBackupNotFound)
	require.ErrorContains(t, err, "integrity")
	items, listErr := svc.List()
	_ = listErr
	require.Len(t, items, 1, "cheap size check passes; deep integrity is StreamExport's job")
}

func TestStreamExportRejectsMissingPage(t *testing.T) {
	svc, _, _, root := newTestService(t, fixedNow())
	pages := filepath.Join(root, "assets", "exam")
	require.NoError(t, os.MkdirAll(pages, 0o750))
	for _, page := range []string{"1.png", "2.png"} {
		require.NoError(t, os.WriteFile(filepath.Join(pages, page), []byte("png"), 0o600))
	}
	m, _, err := svc.Create(t.Context())
	require.NoError(t, err)
	r, err := svc.StreamExport(t.Context(), m.DBFile)
	require.NoError(t, err)
	require.Contains(t, tarNames(t, r), m.Tier+"/assets_"+m.Timestamp+"/exam/2.png")
	missing := filepath.Join(svc.backupRoot(), m.Tier, "assets_"+m.Timestamp, "exam", "2.png")
	require.NoError(t, os.Remove(missing))
	r, err = svc.StreamExport(t.Context(), m.DBFile)
	if r != nil {
		defer func() { require.NoError(t, r.Close()) }()
	}
	require.ErrorIs(t, err, ErrBackupNotFound)
	require.Nil(t, r)
}

func TestStreamExportRejectsAssetLossAfterPreflight(t *testing.T) {
	svc, _, _, root := newTestService(t, fixedNow())
	require.NoError(t, os.Mkdir(filepath.Join(root, "assets"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(root, "assets", "page"), []byte("image"), 0o600))
	m, _, err := svc.Create(t.Context())
	require.NoError(t, err)
	r, err := svc.StreamExport(t.Context(), m.DBFile)
	require.NoError(t, err)
	defer func() { require.NoError(t, r.Close()) }()
	// The exporter is blocked on the pipe until we start reading the database.
	require.NoError(t, os.Remove(filepath.Join(svc.backupRoot(), m.Tier, "assets_"+m.Timestamp, "page")))
	_, err = io.Copy(io.Discard, r)
	require.Error(t, err)
}

func TestWriteExportReportsFinalFlushError(t *testing.T) {
	svc, _, _, _ := newTestService(t, fixedNow())
	m, _, err := svc.Create(t.Context())
	require.NoError(t, err)
	r, w := io.Pipe()
	defer func() { require.NoError(t, r.Close()) }()
	done := make(chan error, 1)
	go func() {
		defer func() { _ = w.Close() }()
		done <- writeExport(t.Context(), w, filepath.Join(svc.backupRoot(), m.Tier), *m)
	}()
	// A tiny snapshot fits in gzip's buffer after its ten-byte header.
	_, err = io.CopyN(io.Discard, r, 10)
	require.NoError(t, err)
	require.NoError(t, r.Close())
	require.ErrorIs(t, <-done, io.ErrClosedPipe)
}

func TestStreamExportPacksSelectedSnapshot(t *testing.T) {
	ctx := context.Background()
	svc, _, _, _ := newTestService(t, fixedNow())

	m, _, err := svc.Create(ctx)
	require.NoError(t, err)
	name := backupFilePrefix + m.Timestamp + ".db"
	seedSnapshot(t, filepath.Join(svc.backupRoot(), "weekly"), "20260921_030000")

	rc, err := svc.StreamExport(ctx, name)
	require.NoError(t, err)
	names := tarNames(t, rc)
	require.Equal(t, []string{
		"weekly/" + name,
		"weekly/paperly_" + m.Timestamp + ".manifest.json",
	}, names)
}

// TestStreamExportRejectsUnknownName is a path-traversal guard test:
// ../../etc/passwd is not a name generated by the backup process and must be
// unreachable rather than read directly.
func TestStreamExportRejectsUnknownName(t *testing.T) {
	ctx := context.Background()
	svc, _, _, _ := newTestService(t, fixedNow())

	for _, bad := range []string{
		"../../etc/passwd", "/etc/passwd", "..", ".",
		backupFilePrefix + "notatime.db",
	} {
		_, err := svc.StreamExport(ctx, bad)
		require.ErrorIs(t, err, ErrBackupNotFound, "文件名 %q 必须被拒", bad)
	}
}

// TestStreamExportIsGzip checks the tar+gzip magic number, confirming the
// streaming pipe actually produces a compressed archive.
func TestStreamExportIsGzip(t *testing.T) {
	ctx := context.Background()
	svc, _, _, _ := newTestService(t, fixedNow())
	m, _, err := svc.Create(ctx)
	require.NoError(t, err)
	name := backupFilePrefix + m.Timestamp + ".db"

	rc, err := svc.StreamExport(ctx, name)
	require.NoError(t, err)
	defer func() { require.NoError(t, rc.Close()) }()

	magic := make([]byte, 2)
	_, err = io.ReadFull(rc, magic)
	require.NoError(t, err)
	require.Equal(t, []byte{0x1f, 0x8b}, magic)
}

// TestRestoreIsExplicitlyUnsupported: "restore is not done" is nailed down as
// an explicit error, so nobody thinks uploading a backup package silently works.
func TestRestoreIsExplicitlyUnsupported(t *testing.T) {
	svc, _, _, _ := newTestService(t, fixedNow())
	err := svc.Restore(context.Background(), "anything.tar.gz")
	require.Error(t, err)
	require.Contains(t, err.Error(), "8.2", "错误信息要指向需求条款，便于排查")
}

// TestExportSkipsIrregularFiles: when a symlink sneaks into the backup
// directory, it is exported as a 0-length regular file, never letting the
// extraction side follow a link.
func TestExportSkipsIrregularFiles(t *testing.T) {
	ctx := context.Background()
	svc, _, _, _ := newTestService(t, dailyNow())
	m, _, err := svc.Create(ctx)
	require.NoError(t, err)
	name := backupFilePrefix + m.Timestamp + ".db"

	dir := filepath.Join(svc.backupRoot(), string(tierDaily))
	require.NoError(t, os.Symlink("/etc/passwd", filepath.Join(dir, "sneaky")))

	rc, err := svc.StreamExport(ctx, name)
	require.NoError(t, err)
	defer func() { require.NoError(t, rc.Close()) }()

	gz, err := gzip.NewReader(rc)
	require.NoError(t, err)
	defer func() { require.NoError(t, gz.Close()) }()

	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		if strings.HasSuffix(hdr.Name, "sneaky") {
			require.NotEqual(t, byte(tar.TypeSymlink), hdr.Typeflag,
				"符号链接不得原样导出")
			require.Zero(t, hdr.Size, "不可信条目按 0 长度导出")
		}
	}
}

// fixedNow is the unified time in tests (2026-09-28 is Monday -> weekly tier).
func fixedNow() time.Time {
	return time.Date(2026, 9, 28, 3, 0, 0, 0, time.UTC)
}

// dailyNow lands on the daily tier (neither Monday nor the 1st).
func dailyNow() time.Time {
	return time.Date(2026, 9, 10, 3, 0, 0, 0, time.UTC)
}
