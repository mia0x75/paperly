// Package backup implements online SQLite backup.
//
// Core convention: backup uses `VACUUM INTO` — an atomic operation that
// produces a consistent snapshot without downtime or blocking reads (it waits
// for in-flight write transactions to finish). It does not use the
// `db.Close()`-style "stop and copy" approach, nor filesystem cp (cp would
// copy the torn WAL half-state).
package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"paperly/internal/domain"
)

// Retention policy: daily 7 / weekly 4 / monthly 12.
const (
	DailyKeep   = 7
	WeeklyKeep  = 4
	MonthlyKeep = 12
)

// backupTimestampLayout is shared by backup file names and tier directories.
const backupTimestampLayout = "20060102_150405"

const backupFilePrefix = "paperly_"

type tier string

const (
	tierDaily   tier = "daily"
	tierWeekly  tier = "weekly"
	tierMonthly tier = "monthly"
)

var retentionCounts = map[tier]int{
	tierDaily:   DailyKeep,
	tierWeekly:  WeeklyKeep,
	tierMonthly: MonthlyKeep,
}

// tierOrder determines directory enumeration order, daily first (the tier with
// the most retained copies).
var tierOrder = []tier{tierDaily, tierWeekly, tierMonthly}

// Manifest exists so that a restore drill need not guess "which file is for
// which day"; it also makes cross-checking sha256 convenient.
type Manifest struct {
	// Only set after clock rollback. Retention must preserve creation order across restarts.
	RetentionOrder int64  `json:"retention_order,omitempty"`
	Timestamp      string `json:"timestamp"`
	Tier           string `json:"tier"`
	DBFile         string `json:"db_file"`
	DBBytes        int64  `json:"db_bytes"`
	DBIntegrity    string `json:"db_integrity"`
	AssetsBytes    int64  `json:"assets_bytes"`
	CreatedAt      string `json:"created_at"`
}

// Info is a backup list item (API view, without internal absolute paths — only
// file names).
type Info struct {
	Timestamp  string `json:"timestamp"`
	Tier       string `json:"tier"`
	FileName   string `json:"file_name"`
	Bytes      int64  `json:"bytes"`                 // Database only.
	TotalBytes int64  `json:"total_bytes,omitempty"` // Uncompressed database and assets.
	Integrity  string `json:"integrity"`
	CreatedAt  string `json:"created_at"`
}

type SnapshotStore interface {
	VacuumInto(context.Context, string) error
	FinishBackupTask(context.Context, string, int64) error
	VerifyFileIntegrity(context.Context, string) (string, error)
	// A nil callback checks only for unfinished page reorders.
	CheckBackupPages(context.Context, string, func(domain.Page) error) error
}

type Service struct {
	// AssetLock also guards worker file moves during the database and asset snapshot.
	AssetLock sync.Mutex
	createMu  sync.Mutex
	exportMu  sync.Mutex
	exports   map[string]int
	opsRepo   SnapshotStore
	metrics   domain.SystemMetricsRepository
	dataDir   string
	nowFn     func() time.Time
}

// dataDir is the data root; backups are written under <dataDir>/backup/.
func NewService(opsRepo SnapshotStore, metrics domain.SystemMetricsRepository, dataDir string) *Service {
	return &Service{
		exports: make(map[string]int),
		opsRepo: opsRepo,
		metrics: metrics,
		dataDir: dataDir,
		nowFn:   time.Now,
	}
}

func (s *Service) backupRoot() string { return filepath.Join(s.dataDir, "backup") }

// Create runs a full backup: VACUUM INTO -> consistency check -> filesystem
// backup -> manifest -> retention policy.
//
// On failure it records backup_fail and deletes any generated half-done
// artifacts — leaving a bad file in the retention directory would eventually be
// used as a valid backup.
func (s *Service) Create(ctx context.Context) (*Manifest, int, error) {
	return s.create(ctx, 0)
}

// CreateAutomatic marks only the creating task as done in the snapshot.
func (s *Service) CreateAutomatic(ctx context.Context, taskID int64) (*Manifest, int, error) {
	if taskID <= 0 {
		return nil, 0, fmt.Errorf("invalid backup task id: %d", taskID)
	}
	return s.create(ctx, taskID)
}

func (s *Service) create(ctx context.Context, taskID int64) (*Manifest, int, error) {
	// Manual and scheduled runs share creation markers and retention state.
	s.createMu.Lock()
	defer s.createMu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	now := s.nowFn()
	ts := now.Format(backupTimestampLayout)
	t := tierFor(now)

	dir := filepath.Join(s.backupRoot(), string(t))
	stem := filepath.Join(dir, backupFilePrefix+ts)
	dbPath := stem + ".db"
	dbName := filepath.Base(dbPath)
	assetRoot := filepath.Join(dir, copiedDirName("assets", ts))
	// Rollback must never remove files left by a previous run at this timestamp.
	for _, path := range []string{dbPath, assetRoot, stem + ".manifest.json", stem + ".pruning", stem + ".creating", stem + ".manifest.tmp"} {
		if _, err := os.Lstat(path); err == nil {
			return nil, 0, s.fail(ctx, fmt.Errorf("backup %s: %w", dbName, os.ErrExist))
		} else if !os.IsNotExist(err) {
			return nil, 0, s.fail(ctx, fmt.Errorf("check backup target: %w", err))
		}
	}
	// Reclaim interrupted runs outside the asset lock: they are owned by
	// .creating markers, not by a live writer.
	for _, tier := range tierOrder {
		reclaimInterrupted(ctx, filepath.Join(s.backupRoot(), string(tier)))
	}
	// Retention runs without the asset lock: pruning published snapshots is
	// safe under exports (.pruning markers + exportMu), and holding the lock
	// through two retention passes would block uploads for the whole archive
	// walk. The .pruning marker keeps a concurrent second run out.
	m := &Manifest{Timestamp: ts, Tier: string(t), DBFile: dbName, CreatedAt: now.UTC().Format(time.RFC3339)}
	reclaimed, err := s.applyRetention(ctx, m)
	if ctx.Err() != nil {
		return nil, reclaimed, ctx.Err()
	}
	if err != nil {
		slog.ErrorContext(ctx, "backup retention failed before vacuum", "error", err)
	}
	if reclaimed > 0 {
		_ = s.metrics.Inc(ctx, "backup_pruned")
	}
	s.AssetLock.Lock()
	if err := ctx.Err(); err != nil {
		s.AssetLock.Unlock()
		return nil, 0, err
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		s.AssetLock.Unlock()
		return nil, 0, s.fail(ctx, fmt.Errorf("create backup dir: %w", err))
	}
	marker := stem + ".creating"
	if err := os.WriteFile(marker, []byte(string(t)+"/"+dbName), 0o600); err != nil {
		_ = os.Remove(marker)
		s.AssetLock.Unlock()
		return nil, 0, s.fail(ctx, fmt.Errorf("mark backup in progress: %w", err))
	}
	abort := func(cause error) (*Manifest, int, error) {
		defer s.AssetLock.Unlock()
		return nil, 0, s.fail(ctx, errors.Join(cause, discardBackup(dir, ts)))
	}
	if err := s.opsRepo.VacuumInto(ctx, dbPath); err != nil {
		return abort(err)
	}
	if taskID != 0 {
		if err := s.opsRepo.FinishBackupTask(ctx, dbPath, taskID); err != nil {
			return abort(fmt.Errorf("finish backup task in snapshot: %w", err))
		}
	}

	// Step 2: consistency check — open the backup file independently and run a
	// full integrity_check; a bad backup is discarded on the spot.
	integrity, err := s.opsRepo.VerifyFileIntegrity(ctx, dbPath)
	if err != nil {
		return abort(fmt.Errorf("verify backup integrity: %w", err))
	}
	if integrity != "ok" {
		return abort(fmt.Errorf("backup integrity check failed: %s", integrity))
	}

	info, err := os.Stat(dbPath)
	if err != nil {
		return abort(fmt.Errorf("stat backup file: %w", err))
	}

	if err := s.opsRepo.CheckBackupPages(ctx, dbPath, nil); err != nil {
		return abort(fmt.Errorf("check backup readiness: %w", err))
	}

	// Step 3: backup the filesystem (assets). The single-machine volume is
	// small, so the whole directory is copied directly.
	assetsBytes, err := copyDirInto(ctx, filepath.Join(s.dataDir, "assets"), dir, ts)
	if err != nil {
		return abort(fmt.Errorf("backup assets: %w", err))
	}

	if err := s.verifyCopiedPages(ctx, dbPath, assetRoot); err != nil {
		return abort(fmt.Errorf("verify backup pages: %w", err))
	}

	m.DBBytes = info.Size()
	m.DBIntegrity = integrity
	m.AssetsBytes = assetsBytes
	if err := ctx.Err(); err != nil {
		return abort(err)
	}
	if err := s.writeManifest(dir, ts, m); err != nil {
		return abort(err)
	}
	if err := os.Remove(marker); err != nil {
		slog.WarnContext(ctx, "remove backup creation marker", "error", err)
	}

	// Release the asset lock before the post-publish retention walk.
	// Pruning published snapshots is safe without the lock: exports hold
	// .pruning markers tracked by exportMu, so a concurrent download protects
	// itself. Holding the lock through the walk would block uploads for the
	// entire retention scan.
	s.AssetLock.Unlock()

	pruned, err := s.applyRetention(ctx, m)
	// Publication is final. Record success even if the caller stopped retention.
	ctx = context.WithoutCancel(ctx)
	if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		// A retention failure does not affect the integrity of this backup: the
		// files are already complete, only the old ones were not pruned. Log the
		// fail so the health page can surface it, but do not mark an already
		// usable backup as failed.
		slog.ErrorContext(ctx, "backup retention failed", "error", err)
		_ = s.metrics.Inc(ctx, domain.MetricBackupFail)
	}
	if pruned > 0 && reclaimed == 0 {
		_ = s.metrics.Inc(ctx, "backup_pruned")
	}

	// Success: backup_success +1, and write a backup_last_at row for the health
	// page to read MAX(updated_at).
	//
	// A failed metric write must not overturn the result: the backup file is on
	// disk and passed the integrity check; a 500 would make the parent think it
	// must rerun, and rerunning just produces another identical backup.
	// system_metrics is observability data whose loss does not affect data
	// safety — like the other metric writes in this package it is handled
	// best-effort.
	_ = s.metrics.Inc(ctx, domain.MetricBackupSuccess)
	_ = s.metrics.SetMax(ctx, domain.MetricBackupLastAt, 1)
	return m, reclaimed + pruned, nil
}

func (s *Service) verifyCopiedPages(ctx context.Context, dbPath, assetRoot string) error {
	return s.opsRepo.CheckBackupPages(ctx, dbPath, func(p domain.Page) error {
		return verifyCopiedPage(ctx, assetRoot, p)
	})
}

// createMu excludes live creators. A missing manifest alone never proves ownership.
func reclaimInterrupted(ctx context.Context, dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		slog.WarnContext(ctx, "scan interrupted backups", "error", err)
	}
	for _, e := range entries {
		name, ok := strings.CutSuffix(e.Name(), ".creating")
		if !ok || !strings.HasPrefix(name, backupFilePrefix) {
			continue
		}
		ts := strings.TrimPrefix(name, backupFilePrefix)
		if _, err := time.Parse(backupTimestampLayout, ts); err != nil {
			continue
		}
		stem := filepath.Join(dir, name)
		if _, err := os.Lstat(stem + ".manifest.json"); !os.IsNotExist(err) {
			continue
		}
		if _, err := os.Lstat(stem + ".pruning"); !os.IsNotExist(err) {
			continue
		}
		want := filepath.Base(dir) + "/" + name + ".db"
		st, err := e.Info()
		if err != nil || !st.Mode().IsRegular() || st.Size() != int64(len(want)) {
			continue
		}
		if data, err := os.ReadFile(stem + ".creating"); err != nil || string(data) != want {
			continue
		}
		if err := discardBackup(dir, ts); err != nil {
			slog.WarnContext(ctx, "remove interrupted backup", "error", err)
		}
	}
}

// Keep the marker until cleanup succeeds so a later Create can retry.
func discardBackup(dir, ts string) error {
	stem := filepath.Join(dir, backupFilePrefix+ts)
	for _, suffix := range []string{".db", ".manifest.tmp"} {
		if err := os.Remove(stem + suffix); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	if err := os.RemoveAll(filepath.Join(dir, copiedDirName("assets", ts))); err != nil {
		return err
	}
	return os.Remove(stem + ".creating")
}

func (s *Service) fail(ctx context.Context, err error) error {
	// A failed metric write must not override the main error: the backup has
	// already failed; failing to record the metric is a secondary problem.
	_ = s.metrics.Inc(ctx, domain.MetricBackupFail)
	return err
}

func (s *Service) writeManifest(dir, ts string, m *Manifest) error {
	blob, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal manifest: %w", err)
	}
	stem := filepath.Join(dir, backupFilePrefix+ts)
	if err := os.WriteFile(stem+".manifest.tmp", blob, 0o640); err != nil {
		return fmt.Errorf("write manifest: %w", err)
	}
	return os.Rename(stem+".manifest.tmp", stem+".manifest.json")
}

func (m Manifest) retentionOrder() int64 {
	// Timestamps are validated on read. Legacy manifests use the filename order.
	if m.RetentionOrder > 0 && m.RetentionOrder < math.MaxInt64 {
		return m.RetentionOrder
	}
	t, _ := time.Parse(backupTimestampLayout, m.Timestamp)
	return t.Unix()
}

// applyRetention enforces tiered retention: daily 7 / weekly 4 / monthly 12,
// returning the number of backups pruned.
//
// During preflight, order the next snapshot after the last published one.
func (s *Service) applyRetention(ctx context.Context, next *Manifest) (int, error) {
	pruned := 0
	var failures error
	var newestOrder int64
	for _, t := range tierOrder {
		if err := ctx.Err(); err != nil {
			return pruned, err
		}
		dir := filepath.Join(s.backupRoot(), string(t))
		entries, err := os.ReadDir(dir)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			failures = errors.Join(failures, err)
			continue
		}
		for _, entry := range entries {
			n := entry.Name()
			if !strings.HasPrefix(n, backupFilePrefix) || !strings.HasSuffix(n, ".pruning") {
				continue
			}
			ts := strings.TrimSuffix(strings.TrimPrefix(n, backupFilePrefix), ".pruning")
			m, err := readSnapshotManifest(dir, ts, n)
			if err != nil {
				failures = errors.Join(failures, err)
				continue
			}
			if err := ctx.Err(); err != nil {
				return pruned, err
			}
			count, err := s.prune(dir, m, true)
			pruned += count
			failures = errors.Join(failures, err)
		}
		snapshots, err := listBackupFiles(dir)
		if err != nil {
			failures = errors.Join(failures, err)
		}
		sort.SliceStable(snapshots, func(i, j int) bool {
			return snapshots[i].retentionOrder() > snapshots[j].retentionOrder()
		})
		if len(snapshots) > 0 && snapshots[0].retentionOrder() > newestOrder {
			newestOrder = snapshots[0].retentionOrder()
		}
		keep := retentionCounts[t]
		if len(snapshots) <= keep {
			continue
		}
		// Only a tier about to prune needs a full read. Never let a damaged
		// snapshot displace a healthy one, even after preflight succeeded.
		usable := snapshots[:0]
		for _, m := range snapshots {
			if err := ctx.Err(); err != nil {
				return pruned, err
			}
			if err := s.verifyExportAssets(ctx, dir, m); err != nil {
				failures = errors.Join(failures, fmt.Errorf("backup %s is damaged: %w", m.DBFile, err))
				continue
			}
			usable = append(usable, m)
		}
		snapshots = usable
		if len(snapshots) <= keep {
			continue
		}
		for _, m := range snapshots[keep:] {
			if err := ctx.Err(); err != nil {
				return pruned, err
			}
			// Protect the published snapshot even if preflight failed to read this tier.
			if next != nil && m.Tier == next.Tier && m.DBFile == next.DBFile {
				m = snapshots[keep-1]
			}
			count, err := s.prune(dir, m, false)
			pruned += count
			failures = errors.Join(failures, err)
		}
	}
	// Preflight: place the next snapshot after every published snapshot, across
	// all tiers, so a clock rollback cannot make it look older than an existing copy.
	if next != nil && next.DBIntegrity == "" && newestOrder >= next.retentionOrder() && newestOrder < math.MaxInt64-1 {
		next.RetentionOrder = newestOrder + 1
	}
	return pruned, failures
}

// Rename the manifest under the download lock. New exports cannot see it,
// and the marker survives until every other part has been removed.
func (s *Service) prune(dir string, m Manifest, resume bool) (int, error) {
	stem := filepath.Join(dir, backupFilePrefix+m.Timestamp)
	manifest, marker := stem+".manifest.json", stem+".pruning"
	other := marker
	if resume {
		other = manifest
		if st, err := os.Lstat(stem + ".db"); err == nil {
			if !st.Mode().IsRegular() || st.Size() != m.DBBytes {
				return 0, fmt.Errorf("prune marker does not match %s", m.DBFile)
			}
		} else if !os.IsNotExist(err) {
			return 0, err
		}
	}
	if _, err := os.Lstat(other); err == nil {
		return 0, fmt.Errorf("prune conflict %s: %w", other, os.ErrExist)
	} else if !os.IsNotExist(err) {
		return 0, err
	}
	s.exportMu.Lock()
	if s.exports[m.DBFile] > 0 {
		s.exportMu.Unlock()
		return 0, nil
	}
	var err error
	if !resume {
		err = os.Rename(manifest, marker)
	}
	s.exportMu.Unlock()
	if err != nil {
		return 0, fmt.Errorf("prune %s: %w", m.DBFile, err)
	}
	if err := os.Remove(stem + ".db"); err != nil && !os.IsNotExist(err) {
		return 0, err
	}
	if err := os.RemoveAll(filepath.Join(dir, copiedDirName("assets", m.Timestamp))); err != nil {
		return 0, err
	}
	if err := os.Remove(marker); err != nil {
		return 0, err
	}
	return 1, nil
}

func readSnapshotManifest(dir, ts, name string) (Manifest, error) {
	var m Manifest
	if _, err := time.Parse(backupTimestampLayout, ts); err != nil {
		return m, err
	}
	path := filepath.Join(dir, name)
	st, err := os.Lstat(path)
	if err != nil {
		return m, err
	}
	if !st.Mode().IsRegular() {
		return m, fmt.Errorf("invalid backup manifest %s", name)
	}
	blob, err := os.ReadFile(path)
	if err != nil {
		return m, err
	}
	if json.Unmarshal(blob, &m) != nil || m.Timestamp != ts || m.DBFile != backupFilePrefix+ts+".db" ||
		m.Tier != filepath.Base(dir) || m.DBIntegrity != "ok" || m.AssetsBytes < 0 || m.DBBytes <= 0 {
		return m, fmt.Errorf("invalid backup manifest %s", name)
	}
	if _, err := time.Parse(time.RFC3339, m.CreatedAt); err != nil {
		return m, fmt.Errorf("invalid backup manifest %s: created_at", name)
	}
	return m, nil
}

var ErrDamagedSnapshot = errors.New("damaged backup snapshot")

// listBackupFiles returns validated manifests, newest first, even on partial read failures.
func listBackupFiles(dir string) ([]Manifest, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil // tier dir not created yet = no backups, not an error
		}
		return nil, fmt.Errorf("read backup dir %s: %w", dir, err)
	}
	var snapshots []Manifest
	var failures error
	// A concurrent prune may remove a manifest between ReadDir and Lstat.
	recordReadError := func(err error) {
		if _, ok := errors.AsType[*os.PathError](err); ok && !errors.Is(err, os.ErrNotExist) {
			failures = errors.Join(failures, err)
		}
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		n := e.Name()
		if strings.HasPrefix(n, backupFilePrefix) && strings.HasSuffix(n, ".manifest.json") {
			ts := strings.TrimSuffix(strings.TrimPrefix(n, backupFilePrefix), ".manifest.json")
			m, err := readSnapshotManifest(dir, ts, n)
			if err != nil {
				if !errors.Is(err, os.ErrNotExist) {
					failures = errors.Join(failures, fmt.Errorf("%w: %s: %w", ErrDamagedSnapshot, n, err))
				}
				continue
			}
			st, err := os.Lstat(filepath.Join(dir, m.DBFile))
			if err != nil || !st.Mode().IsRegular() || st.Size() != m.DBBytes {
				failures = errors.Join(failures, fmt.Errorf("%w: %s database missing or wrong size", ErrDamagedSnapshot, m.DBFile))
				recordReadError(err)
				continue
			}
			if m.AssetsBytes > 0 {
				assets, err := os.Lstat(filepath.Join(dir, copiedDirName("assets", ts)))
				if err != nil || !assets.IsDir() {
					failures = errors.Join(failures, fmt.Errorf("%w: %s assets missing", ErrDamagedSnapshot, m.DBFile))
					recordReadError(err)
					continue
				}
			}
			snapshots = append(snapshots, m)
		}
	}
	slices.Reverse(snapshots) // os.ReadDir sorts timestamped names oldest first.
	return snapshots, failures
}

// List returns the readable snapshots across all tiers and any errors from incomplete tiers.
// It uses a cheap size/existence check, not a full SHA verification: the latter
// walks every page image and is reserved for downloads and retention pruning.
func (s *Service) List() ([]Info, error) {
	var snapshots []Manifest
	var failures error
	for _, t := range tierOrder {
		dir := filepath.Join(s.backupRoot(), string(t))
		files, err := listBackupFiles(dir)
		if err != nil {
			failures = errors.Join(failures, err)
		}
		for _, m := range files {
			root := filepath.Join(dir, copiedDirName("assets", m.Timestamp))
			if err := checkAssetSize(context.Background(), root, m); err != nil {
				failures = errors.Join(failures, fmt.Errorf("%w: %s: %w", ErrDamagedSnapshot, m.DBFile, err))
				continue
			}
			snapshots = append(snapshots, m)
		}
	}
	// Descending unified across tiers by creation order, not just wall-clock
	// timestamps, so a clock rollback does not push the newest backup down.
	sort.SliceStable(snapshots, func(i, j int) bool {
		oi, oj := snapshots[i].retentionOrder(), snapshots[j].retentionOrder()
		if oi != oj {
			return oi > oj
		}
		return snapshots[i].Timestamp > snapshots[j].Timestamp
	})
	out := make([]Info, 0, len(snapshots))
	for _, m := range snapshots {
		info := Info{Timestamp: m.Timestamp, Tier: m.Tier, FileName: m.DBFile,
			Bytes: m.DBBytes, Integrity: m.DBIntegrity, CreatedAt: m.CreatedAt}
		if m.AssetsBytes <= math.MaxInt64-m.DBBytes {
			info.TotalBytes = m.DBBytes + m.AssetsBytes
		}
		out = append(out, info)
	}
	return out, failures
}

// LastBackupAt returns the most recent successful backup time (health page item
// 3; zero value when there is none).
func (s *Service) LastBackupAt(ctx context.Context) (time.Time, bool, error) {
	return s.metrics.LatestAt(ctx, domain.MetricBackupLastAt)
}

// tierFor assigns a backup to a tier: 1st of the month -> monthly, every Monday
// -> weekly, everything else -> daily.
//
// A backup can match several at once (e.g. Monday on the 1st); it then goes to
// monthly, which keeps the most copies, so weekly/monthly are never left empty
// just because they were "never assigned".
func tierFor(now time.Time) tier {
	switch {
	case now.Day() == 1:
		return tierMonthly
	case now.Weekday() == time.Monday:
		return tierWeekly
	default:
		return tierDaily
	}
}

// copiedDirName builds the file/folder name copied into the backup directory:
// <name>_<ts>.
//
// Its own function so that the backup artifact naming is exactly consistent
// with discardBackup's cleanup logic; otherwise a failed cleanup would miss a
// directory and leave a half-done behind.
func copiedDirName(name, ts string) string {
	return name + "_" + ts
}

// copyDirInto copies the src directory into dst/<name>_<ts> and returns the
// number of bytes copied.
//
// A missing source directory is normal (no exams uploaded yet) -> returns 0
// rather than an error.
func copyDirInto(ctx context.Context, src, dst, ts string) (int64, error) {
	if _, err := os.Stat(src); err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, fmt.Errorf("stat %s: %w", src, err)
	}
	target := filepath.Join(dst, copiedDirName(filepath.Base(src), ts))
	if err := os.MkdirAll(target, 0o750); err != nil {
		return 0, fmt.Errorf("create %s: %w", target, err)
	}
	var total int64
	err := filepath.WalkDir(src, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		targetPath := filepath.Join(target, rel)
		if d.IsDir() {
			// Uploads can move staged files at any time; snapshots never need the workspace.
			if rel == "tmp" {
				return filepath.SkipDir
			}
			return os.MkdirAll(targetPath, 0o750)
		}
		n, err := copyFileBytes(ctx, p, targetPath)
		if err != nil {
			return err
		}
		total += n
		return nil
	})
	if err != nil {
		return total, fmt.Errorf("copy dir %s: %w", src, err)
	}
	return total, nil
}
