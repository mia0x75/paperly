package worker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"paperly/internal/backup"
	"paperly/internal/domain"
	"paperly/internal/repository"
	"paperly/internal/storage"
)

// In-memory PageStore: deduplicates by (exam_id, page_index) mimicking
// ON CONFLICT DO NOTHING, and counts calls.
type fakePageStore struct {
	existing []*domain.Page
	inserted []*domain.Page
	calls    int
	err      error
}

func (f *fakePageStore) ListByExam(context.Context, int64) ([]*domain.Page, error) {
	return append(f.existing, f.inserted...), nil
}

func TestBackupAfterReplacementRecovery(t *testing.T) {
	ctx, root := t.Context(), t.TempDir()
	db, err := repository.Open(ctx, filepath.Join(root, "paperly.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	_, err = db.Write().Exec(`INSERT INTO exams(id,uploaded_by) VALUES (1,1)`)
	require.NoError(t, err)
	pages, tasks := repository.NewPageRepoSQLite(db), repository.NewTaskRepoSQLite(db)
	svc := backup.NewService(repository.NewOpsRepoSQLite(db), repository.NewSystemMetricRepoSQLite(db), root)
	d := storage.ReorderPagesDetail{ExamID: 1, TaskDir: storage.TempTaskRel("replacement"),
		FinalOrder: []string{"1", "new_0"}, DeletePageIDs: []int64{2}, PageFiles: map[int64]string{}}
	require.NoError(t, os.MkdirAll(storage.PageDir(root, 1), 0o750))
	for i, body := range []string{"first", "old"} {
		rel := storage.PageRel(1, i+1, "webp")
		require.NoError(t, os.WriteFile(filepath.Join(root, rel), []byte(body), 0o600))
		id, err := pages.Insert(ctx, &domain.Page{ExamID: 1, PageIndex: i + 1, FilePath: rel, SHA256: reorderSHA(body)})
		require.NoError(t, err)
		d.PageFiles[id] = rel
	}
	file := d.TaskDir + "/new_0.webp"
	d.TempFiles = []storage.ReorderTempFile{{Path: file, SHA256: reorderSHA("new")}}
	require.NoError(t, os.MkdirAll(filepath.Join(root, d.TaskDir), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(root, file), []byte("new"), 0o600))
	marker := filepath.Join(root, d.TaskDir, phase2Marker)
	require.NoError(t, os.Mkdir(marker, 0o750)) // Reproducible I/O fault before the first move.
	raw, err := json.Marshal(d)
	require.NoError(t, err)
	original, err := pages.ListByExam(ctx, 1)
	require.NoError(t, err)
	id, err := pages.RebuildPages(ctx, 1, original, d.DeletePageIDs, []domain.PageReorder{{ID: 1, NewIndex: 1, NewFilePath: d.PageFiles[1]}},
		&domain.Task{Kind: domain.TaskKindReorderPages, Detail: string(raw)})
	require.NoError(t, err)
	deps := testDeps()
	deps.DataDir, deps.Tasks, deps.Pages = root, tasks, pages
	run := func() {
		job, err := tasks.Claim(ctx)
		require.NoError(t, err)
		runUnit(ctx, deps, job, handleReorderPages)
	}
	for range domain.TaskMaxRetryCount {
		run()
	}
	_, _, err = svc.Create(ctx)
	require.ErrorContains(t, err, "missing pages")
	require.NoError(t, os.Remove(marker))
	_, err = tasks.RecoverReorder(ctx, id)
	require.NoError(t, err)
	run()
	m, _, err := svc.Create(ctx)
	require.NoError(t, err)
	dir := filepath.Join(root, "backup", m.Tier)
	restored := t.TempDir()
	require.NoError(t, os.CopyFS(filepath.Join(restored, "assets"), os.DirFS(filepath.Join(dir, "assets_"+m.Timestamp))))
	data, err := os.ReadFile(filepath.Join(dir, m.DBFile))
	require.NoError(t, err)
	path := filepath.Join(restored, "paperly.db")
	require.NoError(t, os.WriteFile(path, data, 0o600))
	copyDB, err := repository.Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, copyDB.Close()) })
	rows, err := repository.NewPageRepoSQLite(copyDB).ListByExam(ctx, 1)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	for i, want := range []string{"first", "new"} {
		got, err := os.ReadFile(filepath.Join(restored, rows[i].FilePath))
		require.NoError(t, err)
		require.Equal(t, want, string(got))
	}
}

func reorderSHA(body string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
}

func (f *fakePageStore) InsertIfAbsent(_ context.Context, pages []*domain.Page) (int, error) {
	f.calls++
	if f.err != nil {
		return 0, f.err
	}
	n := 0
	for _, p := range pages {
		dup := false
		for _, cur := range f.inserted {
			if cur.ExamID == p.ExamID && cur.PageIndex == p.PageIndex {
				dup = true
				break
			}
		}
		if dup {
			continue
		}
		clone := *p
		f.inserted = append(f.inserted, &clone)
		n++
	}
	return n, nil
}

// Creates assets/exams/{examID}/page_00N.webp under dataDir (content as marker).
func seedReorderFS(t *testing.T, dataDir string, examID int64, contents ...string) []string {
	t.Helper()
	paths := make([]string, 0, len(contents))
	for i, body := range contents {
		p := storage.PagePath(dataDir, examID, i+1, "webp")
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o750))
		require.NoError(t, os.WriteFile(p, []byte(body), 0o640))
		paths = append(paths, p)
	}
	return paths
}

// Mimics the staging directory created by service before enqueue (the worker
// judges whether the last round finished by its presence/absence; it must be
// present on the first run).
func makeTaskDir(t *testing.T, dataDir, rel string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Join(dataDir, filepath.FromSlash(rel)), 0o750))
}

// Builds a kind=5 task (detail serialized directly from the struct, ensuring
// isomorphism with service).
func writeReorderTask(t *testing.T, d *storage.ReorderPagesDetail) *domain.Task {
	t.Helper()
	raw, err := json.Marshal(d)
	require.NoError(t, err)
	return &domain.Task{ID: 7, Kind: domain.TaskKindReorderPages, Priority: 60, Status: domain.TaskStatusPending, Detail: string(raw)}
}

// Deps with a real temp DataDir and a fakePageStore.
func reorderDeps(t *testing.T) (Deps, string, *fakePageStore) {
	t.Helper()
	deps := testDeps()
	dir := t.TempDir()
	deps.DataDir = dir
	store := &fakePageStore{}
	deps.Pages = store
	return deps, dir, store
}

func TestReorderVerifiesNewPageBeforeInsert(t *testing.T) {
	for _, scene := range []string{"missing", "wrong", "wrong with marker", "landed"} {
		t.Run(scene, func(t *testing.T) {
			deps, dir, store := reorderDeps(t)
			task := writeReorderTask(t, &storage.ReorderPagesDetail{
				ExamID: 14, TaskDir: "assets/tmp/lost", FinalOrder: []string{"new_0"},
				TempFiles: []storage.ReorderTempFile{{Path: "assets/tmp/lost/new_0.webp", SHA256: reorderSHA("NEW")}},
			})
			if scene == "landed" {
				seedReorderFS(t, dir, 14, "NEW")
				require.NoError(t, handleReorderPages(t.Context(), deps, task))
				require.Len(t, store.inserted, 1)
				return
			}
			if scene != "missing" {
				seedReorderFS(t, dir, 14, "OLD")
			}
			if scene == "wrong with marker" {
				makeTaskDir(t, dir, "assets/tmp/lost")
				require.NoError(t, os.WriteFile(filepath.Join(dir, "assets/tmp/lost", phase2Marker), []byte("1"), 0o640))
			}
			err := handleReorderPages(t.Context(), deps, task)
			require.Zero(t, store.calls)
			require.Error(t, err)
		})
	}
}

func TestReorderRejectsConflictingNewPageRow(t *testing.T) {
	deps, dir, store := reorderDeps(t)
	store.existing = []*domain.Page{{ID: 101, PageIndex: 1, SHA256: reorderSHA("OLD")}}
	seedReorderFS(t, dir, 14, "NEW")
	task := writeReorderTask(t, &storage.ReorderPagesDetail{
		ExamID: 14, TaskDir: "assets/tmp/lost", FinalOrder: []string{"new_0"},
		TempFiles: []storage.ReorderTempFile{{Path: "assets/tmp/lost/new_0.webp", SHA256: reorderSHA("NEW")}},
	})
	require.Error(t, handleReorderPages(t.Context(), deps, task))
	require.Zero(t, store.calls)
}

func TestReorderMissingWorkspaceRejectsUndeletedPage(t *testing.T) {
	deps, dir, store := reorderDeps(t)
	store.existing = []*domain.Page{{ID: 101, PageIndex: 1, SHA256: reorderSHA("A")}}
	seedReorderFS(t, dir, 14, "A", "B")
	task := writeReorderTask(t, &storage.ReorderPagesDetail{
		ExamID: 14, TaskDir: "assets/tmp/lost", FinalOrder: []string{"101"}, DeletePageIDs: []int64{102},
		PageFiles: map[int64]string{101: "assets/exams/14/page_001.webp", 102: "assets/exams/14/page_002.webp"},
	})
	require.Error(t, handleReorderPages(t.Context(), deps, task))
}

func TestReorderMissingWorkspaceVerifiesLegacySwap(t *testing.T) {
	deps, dir, store := reorderDeps(t)
	store.existing = []*domain.Page{{ID: 102, PageIndex: 1, SHA256: reorderSHA("B")}, {ID: 101, PageIndex: 2, SHA256: reorderSHA("A")}}
	task := writeReorderTask(t, &storage.ReorderPagesDetail{
		ExamID: 14, TaskDir: "assets/tmp/lost", FinalOrder: []string{"102", "101"},
		PageFiles: map[int64]string{101: "assets/exams/14/page_001.webp", 102: "assets/exams/14/page_002.webp"},
	})
	seedReorderFS(t, dir, 14, "A", "B")
	require.Error(t, handleReorderPages(t.Context(), deps, task))
	makeTaskDir(t, dir, "assets/tmp/lost")
	require.NoError(t, handleReorderPages(t.Context(), deps, task))
	require.NoError(t, handleReorderPages(t.Context(), deps, task))
	// Legacy cleanup could remove the marker but leave the empty directory.
	makeTaskDir(t, dir, "assets/tmp/lost")
	require.NoError(t, handleReorderPages(t.Context(), deps, task))
	require.Zero(t, store.calls)
}

func TestHandleReorderPagesDeleteAndSwap(t *testing.T) {
	deps, dir, store := reorderDeps(t)
	store.existing = []*domain.Page{{ID: 103, PageIndex: 1, SHA256: reorderSHA("C")}, {ID: 101, PageIndex: 2, SHA256: reorderSHA("A")}}
	paths := seedReorderFS(t, dir, 14, "A", "B", "C") // page_001=A page_002=B page_003=C
	makeTaskDir(t, dir, "assets/tmp/tok1")

	// Delete page_002; final order [page3, page1]—page1 must move into the final
	// name just vacated by the deleted page_002.
	task := writeReorderTask(t, &storage.ReorderPagesDetail{
		ExamID:        14,
		TaskDir:       "assets/tmp/tok1",
		FinalOrder:    []string{"103", "101"},
		PageFiles:     map[int64]string{101: "assets/exams/14/page_001.webp", 102: "assets/exams/14/page_002.webp", 103: "assets/exams/14/page_003.webp"},
		DeletePageIDs: []int64{102},
	})
	require.NoError(t, handleReorderPages(context.Background(), deps, task))

	read := func(p string) string {
		b, err := os.ReadFile(p)
		require.NoError(t, err)
		return string(b)
	}
	require.Equal(t, "C", read(paths[0]), "page3 换到 1 号位")
	require.Equal(t, "A", read(paths[1]), "page1 换到 2 号位（原 page2 被删后腾出的终名）")
	require.NoFileExists(t, paths[2], "page3 原文件已搬走")
	require.NoDirExists(t, filepath.Join(dir, "assets", "tmp", "tok1"), "阶段 6 清理暂存目录")
	require.Zero(t, store.calls, "无新页不调 InsertIfAbsent")
}

func replacementTask(t *testing.T) *domain.Task {
	t.Helper()
	return writeReorderTask(t, &storage.ReorderPagesDetail{
		ExamID: 14, TaskDir: "assets/tmp/retry", DeletePageIDs: []int64{101},
		TempFiles:  []storage.ReorderTempFile{{Path: "assets/tmp/retry/new_0.webp", SHA256: reorderSHA("NEW")}},
		FinalOrder: []string{"new_0"}, PageFiles: map[int64]string{101: "assets/exams/14/page_001.webp"},
	})
}

func TestReplacementVerifiesStagedBeforeDeletingOriginal(t *testing.T) {
	for _, scene := range []string{"missing", "damaged", "same content"} {
		t.Run(scene, func(t *testing.T) {
			deps, dir, _ := reorderDeps(t)
			body := "A"
			if scene == "same content" {
				body = "NEW"
			}
			paths := seedReorderFS(t, dir, 14, body)
			makeTaskDir(t, dir, "assets/tmp/retry")
			if scene == "damaged" {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "assets/tmp/retry/new_0.webp"), []byte("BROKEN"), 0o640))
			}
			if scene == "same content" {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "assets/tmp/retry/unrelated"), []byte("x"), 0o640))
			}
			require.Error(t, handleReorderPages(t.Context(), deps, replacementTask(t)))
			data, err := os.ReadFile(paths[0])
			require.NoError(t, err)
			require.Equal(t, body, string(data))
		})
	}
}

func TestReplacementRepairsDamagedDestinationFromVerifiedStage(t *testing.T) {
	deps, dir, _ := reorderDeps(t)
	final := seedReorderFS(t, dir, 14, "BROKEN")[0]
	makeTaskDir(t, dir, "assets/tmp/retry")
	stage := filepath.Join(dir, "assets/tmp/retry")
	require.NoError(t, os.WriteFile(filepath.Join(stage, "new_0.webp"), []byte("NEW"), 0o640))
	require.NoError(t, os.WriteFile(filepath.Join(stage, phase2Marker), []byte("1"), 0o640))

	require.NoError(t, handleReorderPages(t.Context(), deps, replacementTask(t)))
	data, err := os.ReadFile(final)
	require.NoError(t, err)
	require.Equal(t, "NEW", string(data))
}

func TestReorderRetiredCleanupFailureOnlyWarns(t *testing.T) {
	deps, dir, store := reorderDeps(t)
	var logs bytes.Buffer
	deps.Log = slog.New(slog.NewTextHandler(&logs, nil))
	seedReorderFS(t, dir, 14, "A")
	stage := filepath.Join(dir, "assets/tmp/retry")
	locked := filepath.Join(stage, "locked")
	require.NoError(t, os.MkdirAll(locked, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(stage, "new_0.webp"), []byte("NEW"), 0o600))
	probe := filepath.Join(locked, "file")
	require.NoError(t, os.WriteFile(probe, nil, 0o600))
	require.NoError(t, os.Chmod(locked, 0o500))
	t.Cleanup(func() {
		if _, err := os.Stat(locked); os.IsNotExist(err) {
			locked = filepath.Join(stage+".done", "locked")
		}
		require.NoError(t, os.Chmod(locked, 0o700))
	})
	if os.Remove(probe) == nil {
		t.Skip("filesystem permits deletion in read-only directories")
	}
	require.NoError(t, handleReorderPages(t.Context(), deps, replacementTask(t)))
	require.Len(t, store.inserted, 1)
	require.DirExists(t, stage+".done")
	require.Contains(t, logs.String(), "level=WARN")
}

func TestReplacementSurvivesInsertRetry(t *testing.T) {
	deps, dir, store := reorderDeps(t)
	paths := seedReorderFS(t, dir, 14, "A")
	makeTaskDir(t, dir, "assets/tmp/retry")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "assets/tmp/retry/new_0.webp"), []byte("NEW"), 0o640))
	task := replacementTask(t)
	store.err = os.ErrPermission
	require.ErrorIs(t, handleReorderPages(t.Context(), deps, task), store.err)
	store.err = nil
	require.NoError(t, handleReorderPages(t.Context(), deps, task))
	makeTaskDir(t, dir, "assets/tmp/retry")
	replayErr := handleReorderPages(t.Context(), deps, task)
	data, err := os.ReadFile(paths[0])
	require.NoError(t, err)
	require.Equal(t, "NEW", string(data))
	require.NoError(t, replayErr)
	require.Len(t, store.inserted, 1)
	require.NoDirExists(t, filepath.Join(dir, "assets/tmp/retry"))
}

func TestReorderMarkerErrorPreservesReplacement(t *testing.T) {
	for _, scene := range []string{"permission denied", "marker is a directory"} {
		t.Run(scene, func(t *testing.T) {
			// The replacement already occupies the deleted page's path after phase 3.
			deps, dir, _ := reorderDeps(t)
			final := seedReorderFS(t, dir, 14, "NEW")[0]
			makeTaskDir(t, dir, "assets/tmp/retry")
			stage := filepath.Join(dir, "assets/tmp/retry")
			marker := filepath.Join(stage, phase2Marker)
			task := replacementTask(t)
			if scene == "permission denied" {
				require.NoError(t, os.WriteFile(marker, []byte("1"), 0o640))
				require.NoError(t, os.Chmod(stage, 0o400))
				if _, err := os.Stat(marker); err == nil {
					require.NoError(t, os.Chmod(stage, 0o750))
					t.Skip("directory search permissions are not enforced")
				}
				err := handleReorderPages(t.Context(), deps, task)
				require.NoError(t, os.Chmod(stage, 0o750))
				require.ErrorIs(t, err, os.ErrPermission)
			} else {
				require.NoError(t, os.Mkdir(marker, 0o750))
				require.Error(t, handleReorderPages(t.Context(), deps, task))
				require.NoError(t, os.Remove(marker))
				require.NoError(t, os.WriteFile(marker, []byte("1"), 0o640))
			}
			data, err := os.ReadFile(final)
			require.NoError(t, err)
			require.Equal(t, "NEW", string(data))
			require.NoError(t, handleReorderPages(t.Context(), deps, task))
		})
	}
}

func TestHandleReorderPagesWithNewFile(t *testing.T) {
	deps, dir, store := reorderDeps(t)
	store.existing = []*domain.Page{{ID: 101, PageIndex: 1, SHA256: reorderSHA("A")}}
	paths := seedReorderFS(t, dir, 14, "A")
	tempDir := filepath.Join(dir, "assets", "tmp", "tok2")
	require.NoError(t, os.MkdirAll(tempDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(tempDir, "new_0.webp"), []byte("NEW"), 0o640))

	task := writeReorderTask(t, &storage.ReorderPagesDetail{
		ExamID:     14,
		TaskDir:    "assets/tmp/tok2",
		TempFiles:  []storage.ReorderTempFile{{Path: "assets/tmp/tok2/new_0.webp", SHA256: reorderSHA("NEW")}},
		FinalOrder: []string{"101", "new_0"},
		PageFiles:  map[int64]string{101: "assets/exams/14/page_001.webp"},
	})
	require.NoError(t, handleReorderPages(context.Background(), deps, task))

	b, err := os.ReadFile(paths[0])
	require.NoError(t, err)
	require.Equal(t, "A", string(b), "原地页不动")
	newPath := storage.PagePath(dir, 14, 2, "webp")
	b, err = os.ReadFile(newPath)
	require.NoError(t, err)
	require.Equal(t, "NEW", string(b), "新页落到 2 号终名")

	require.Len(t, store.inserted, 1)
	p := store.inserted[0]
	require.EqualValues(t, 14, p.ExamID)
	require.Equal(t, 2, p.PageIndex)
	require.Equal(t, "assets/exams/14/page_002.webp", p.FilePath)
	require.Equal(t, reorderSHA("NEW"), p.SHA256)
	require.NoDirExists(t, tempDir)
}

// On a failed rerun every phase skips if it exists, so repeated execution does not
// break the final state or duplicate row inserts.
func TestHandleReorderPagesRerunIdempotent(t *testing.T) {
	deps, dir, store := reorderDeps(t)
	store.existing = []*domain.Page{{ID: 101, PageIndex: 2, SHA256: reorderSHA("A")}}
	paths := seedReorderFS(t, dir, 14, "A")
	tempDir := filepath.Join(dir, "assets", "tmp", "tok3")
	require.NoError(t, os.MkdirAll(tempDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(tempDir, "new_0.webp"), []byte("NEW"), 0o640))

	task := writeReorderTask(t, &storage.ReorderPagesDetail{
		ExamID:     14,
		TaskDir:    "assets/tmp/tok3",
		TempFiles:  []storage.ReorderTempFile{{Path: "assets/tmp/tok3/new_0.webp", SHA256: reorderSHA("NEW")}},
		FinalOrder: []string{"new_0", "101"},
		PageFiles:  map[int64]string{101: "assets/exams/14/page_001.webp"},
	})
	require.NoError(t, handleReorderPages(context.Background(), deps, task))
	require.NoError(t, handleReorderPages(context.Background(), deps, task), "重跑应幂等成功")

	// Final order [new_0, 101]: position 1 is the new page, position 2 is the
	// original page101.
	read := func(p string) string {
		b, err := os.ReadFile(p)
		require.NoError(t, err)
		return string(b)
	}
	require.Equal(t, "NEW", read(paths[0]), "新页在 1 号位")
	require.Equal(t, "A", read(storage.PagePath(dir, 14, 2, "webp")), "存量页换到 2 号位")
	require.Len(t, store.inserted, 1, "ON CONFLICT 语义：第二次不重复插行")
	require.Equal(t, 2, store.calls)
	require.Equal(t, 1, store.inserted[0].PageIndex)
	require.Equal(t, "assets/exams/14/page_001.webp", store.inserted[0].FilePath)
}

// An untrusted payload is always nonRetryable, and out-of-bounds paths must not
// touch the filesystem.
func TestHandleReorderPagesInvalidPayloadNonRetryable(t *testing.T) {
	base := func() *storage.ReorderPagesDetail {
		return &storage.ReorderPagesDetail{
			ExamID:     14,
			TaskDir:    "assets/tmp/tok",
			FinalOrder: []string{"101"},
			PageFiles:  map[int64]string{101: "assets/exams/14/page_001.webp"},
		}
	}
	cases := []struct {
		name   string
		mutate func(d *storage.ReorderPagesDetail)
	}{
		{"page_files 路径穿越", func(d *storage.ReorderPagesDetail) {
			d.PageFiles = map[int64]string{101: "assets/exams/14/../../secret.webp"}
		}},
		{"page_files 路径为绝对路径", func(d *storage.ReorderPagesDetail) {
			d.PageFiles = map[int64]string{101: "/etc/passwd"}
		}},
		{"page_files 路径属于别的试卷", func(d *storage.ReorderPagesDetail) {
			d.PageFiles = map[int64]string{101: "assets/exams/15/page_001.webp"}
		}},
		{"task_dir 越界", func(d *storage.ReorderPagesDetail) {
			d.TaskDir = "assets/exams/14"
		}},
		{"task_dir 为空", func(d *storage.ReorderPagesDetail) {
			d.TaskDir = ""
		}},
		{"final_order 引用 page_files 外的页", func(d *storage.ReorderPagesDetail) {
			d.FinalOrder = []string{"999"}
		}},
		{"存活页漏排", func(d *storage.ReorderPagesDetail) {
			d.FinalOrder = nil
		}},
		{"new 占位越界", func(d *storage.ReorderPagesDetail) {
			d.FinalOrder = []string{"101", "new_0"} // TempFiles is empty
		}},
		{"exam_id 非法", func(d *storage.ReorderPagesDetail) {
			d.ExamID = 0
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			deps, dir, _ := reorderDeps(t)
			seedReorderFS(t, dir, 14, "A") // scene: however bad the payload, files must be untouched
			d := base()
			tc.mutate(d)
			requireNonRetryable(t, handleReorderPages(context.Background(), deps, writeReorderTask(t, d)))

			b, err := os.ReadFile(storage.PagePath(dir, 14, 1, "webp"))
			require.NoError(t, err)
			require.Equal(t, "A", string(b), "非法载荷不得改动任何文件")
		})
	}

	t.Run("detail 不是合法 JSON", func(t *testing.T) {
		deps, _, _ := reorderDeps(t)
		requireNonRetryable(t, handleReorderPages(context.Background(), deps,
			&domain.Task{ID: 1, Kind: domain.TaskKindReorderPages, Detail: "{oops"}))
	})
}

// A genuinely lost file is a runtime problem → retryable (not nonRetryable); whereas
// "the to-be-deleted file never existed" is not an error (it may have been deleted
// last round).
func TestHandleReorderPagesMissingFileRetryable(t *testing.T) {
	t.Run("存活页文件三处全无", func(t *testing.T) {
		deps, dir, store := reorderDeps(t)
		store.existing = []*domain.Page{{ID: 101, PageIndex: 1, SHA256: reorderSHA("A")}, {ID: 102, PageIndex: 2, SHA256: reorderSHA("B")}}
		seedReorderFS(t, dir, 14, "A") // only page_001 is created, page_files claims there is also 002
		makeTaskDir(t, dir, "assets/tmp/tok4")
		task := writeReorderTask(t, &storage.ReorderPagesDetail{
			ExamID:     14,
			TaskDir:    "assets/tmp/tok4",
			FinalOrder: []string{"101", "102"},
			PageFiles: map[int64]string{
				101: "assets/exams/14/page_001.webp",
				102: "assets/exams/14/page_002.webp",
			},
		})
		err := handleReorderPages(context.Background(), deps, task)
		require.Error(t, err)
		var nre *errNonRetryable
		require.False(t, errors.As(err, &nre), "文件丢失应可重试，而非直接判死")
	})

	t.Run("待删文件本就不存在视为成功", func(t *testing.T) {
		deps, dir, store := reorderDeps(t)
		store.existing = []*domain.Page{{ID: 101, PageIndex: 1, SHA256: reorderSHA("A")}}
		paths := seedReorderFS(t, dir, 14, "A")
		makeTaskDir(t, dir, "assets/tmp/tok5")
		task := writeReorderTask(t, &storage.ReorderPagesDetail{
			ExamID:        14,
			TaskDir:       "assets/tmp/tok5",
			FinalOrder:    []string{"101"},
			PageFiles:     map[int64]string{101: "assets/exams/14/page_001.webp", 102: "assets/exams/14/page_002.webp"},
			DeletePageIDs: []int64{102},
		})
		require.NoError(t, handleReorderPages(context.Background(), deps, task))
		b, err := os.ReadFile(paths[0])
		require.NoError(t, err)
		require.Equal(t, "A", string(b))
	})
}
