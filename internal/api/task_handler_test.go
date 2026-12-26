package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/require"

	"paperly/internal/domain"
	"paperly/internal/repository"
	"paperly/internal/service"
)

func (*memTaskRepo) RecoverReorder(_ context.Context, id int64) (*domain.Task, error) {
	return &domain.Task{ID: id, Status: domain.TaskStatusPending}, nil
}

func TestRecoverReorderOnce(t *testing.T) {
	ctx := t.Context()
	db, err := repository.Open(ctx, filepath.Join(t.TempDir(), "paperly.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	repo := repository.NewTaskRepoSQLite(db)
	e := echo.New()
	NewTaskHandler(service.NewTaskService(repo)).RegisterRoutes(e.Group("/api"))
	post := func(id int64, action string) int {
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/tasks/%d/%s", id, action), nil))
		return rec.Code
	}
	const detail = `{"exam_id":12,"task_dir":"staging/old"}`
	insert := func(kind, count int) int64 {
		id, err := repo.Insert(ctx, &domain.Task{Kind: kind, Status: domain.TaskStatusFailed, RetryCount: count, Detail: detail})
		require.NoError(t, err)
		return id
	}
	for _, retryable := range []bool{true, false} {
		id := insert(domain.TaskKindReorderPages, domain.TaskMaxRetryCount)
		require.Equal(t, http.StatusBadRequest, post(id, "retry"))
		codes := make(chan int, 2)
		for range cap(codes) {
			go func() { codes <- post(id, "recover") }()
		}
		require.ElementsMatch(t, []int{http.StatusOK, http.StatusBadRequest}, []int{<-codes, <-codes})
		task, err := repo.Claim(ctx)
		require.NoError(t, err)
		require.Equal(t, id, task.ID)
		require.Equal(t, detail, task.Detail)
		require.NoError(t, repo.Fail(ctx, id, "failed again", retryable))
		require.Equal(t, http.StatusBadRequest, post(id, "recover"))
		task, err = repo.GetByID(ctx, id)
		require.NoError(t, err)
		require.Equal(t, domain.TaskStatusFailed, task.Status)
		require.Equal(t, domain.TaskMaxRetryCount+1, task.RetryCount)
		require.Equal(t, "failed again", *task.LastError)
	}
	require.Equal(t, http.StatusBadRequest, post(insert(domain.TaskKindBackup, domain.TaskMaxRetryCount), "recover"))
	require.Equal(t, http.StatusBadRequest, post(insert(domain.TaskKindReorderPages, domain.TaskMaxRetryCount-1), "recover"))
}
