package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"paperly/internal/domain"
	"paperly/internal/repository"
	"paperly/internal/storage"
)

func TestCleanStaleTemp(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	db, err := repository.Open(ctx, filepath.Join(dir, "paperly.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	tasks := repository.NewTaskRepoSQLite(db)
	makeDir := func(age time.Duration) string {
		token, err := storage.NewTempToken()
		require.NoError(t, err)
		path := storage.TempTaskDir(dir, token)
		require.NoError(t, os.MkdirAll(path, 0o750))
		old := time.Now().Add(-age)
		require.NoError(t, os.Chtimes(path, old, old))
		return path
	}
	orphan, owned, recent := makeDir(25*time.Hour), makeDir(25*time.Hour), makeDir(time.Hour)
	retired, fresh, invalid := makeDir(25*time.Hour), makeDir(time.Hour), makeDir(25*time.Hour)
	require.NoError(t, os.Rename(retired, retired+".done"))
	require.NoError(t, os.Rename(fresh, fresh+".done"))
	require.NoError(t, os.Rename(invalid, invalid+".done.done"))
	_, err = tasks.Insert(ctx, &domain.Task{Kind: domain.TaskKindReorderPages, Status: domain.TaskStatusFailed,
		Detail: `{"task_dir":"` + storage.TempTaskRel(filepath.Base(owned)) + `"}`})
	require.NoError(t, err)
	require.NoError(t, cleanStaleTemp(ctx, tasks, dir))
	require.NoDirExists(t, orphan)
	require.NoDirExists(t, retired+".done")
	require.DirExists(t, fresh+".done")
	require.DirExists(t, invalid+".done.done")
	require.DirExists(t, owned)
	require.DirExists(t, recent)
}

func TestNewLoggerWritesStructuredJSON(t *testing.T) {
	var output bytes.Buffer
	newLogger(&output).Info("database opened", "path", "paperly.db")

	var record map[string]any
	if err := json.Unmarshal(output.Bytes(), &record); err != nil {
		t.Fatalf("log output is not JSON: %v", err)
	}
	if record["msg"] != "database opened" || record["path"] != "paperly.db" {
		t.Fatalf("unexpected log record: %#v", record)
	}
}

type fakeSubjectDictionary struct {
	rows    []*domain.Subject
	listErr error
}

func (f *fakeSubjectDictionary) ImportSeed(_ context.Context, rows []*domain.Subject) (int64, error) {
	byCode := make(map[string]bool, len(f.rows))
	for _, r := range f.rows {
		byCode[r.Code] = true
	}
	var inserted int64
	for _, r := range rows {
		if byCode[r.Code] {
			continue
		}
		byCode[r.Code] = true
		f.rows = append(f.rows, r)
		inserted++
	}
	return inserted, nil
}

func (f *fakeSubjectDictionary) List(context.Context) ([]*domain.Subject, error) {
	return f.rows, f.listErr
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestEnsureSubjectDictionaryBootstraps(t *testing.T) {
	dir := t.TempDir()
	repo := &fakeSubjectDictionary{}
	require.NoError(t, ensureSubjectDictionary(t.Context(), dir, repo, discardLogger()))
	require.NotEmpty(t, repo.rows)
	require.FileExists(t, filepath.Join(dir, "seed", "subjects.json"))
}

func TestEnsureSubjectDictionaryFailsWithActionableError(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content string
		wantErr string
	}{
		{"corrupt", "{bad json", "parse subjects seed"},
		{"empty", "[]", "is empty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			seedDir := filepath.Join(dir, "seed")
			require.NoError(t, os.MkdirAll(seedDir, 0o750))
			require.NoError(t, os.WriteFile(filepath.Join(seedDir, "subjects.json"), []byte(tc.content), 0o640))

			err := ensureSubjectDictionary(t.Context(), dir, &fakeSubjectDictionary{}, discardLogger())
			require.ErrorContains(t, err, "no usable subject dictionary")
			require.ErrorContains(t, err, tc.wantErr)
			require.ErrorContains(t, err, filepath.Join("seed", "subjects.json"))
			require.ErrorContains(t, err, "delete") // actionable recovery instruction
		})
	}
}

func TestEnsureSubjectDictionaryKeepsExistingRows(t *testing.T) {
	dir := t.TempDir()
	seedDir := filepath.Join(dir, "seed")
	require.NoError(t, os.MkdirAll(seedDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(seedDir, "subjects.json"), []byte("{bad json"), 0o640))

	repo := &fakeSubjectDictionary{rows: []*domain.Subject{{ID: 1, Code: "chinese", Name: "语文"}}}
	require.NoError(t, ensureSubjectDictionary(t.Context(), dir, repo, discardLogger()))
	require.Len(t, repo.rows, 1)
}
