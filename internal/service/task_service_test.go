package service

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"paperly/internal/domain"
)

func (*fakeTaskRepo) RecoverReorder(context.Context, int64) (*domain.Task, error) {
	return nil, domain.ErrNotFound
}

type lostRetry struct{ *fakeTaskRepo }

func (lostRetry) Retry(context.Context, int64) (*domain.Task, error) { return nil, domain.ErrNotFound }

func TestRetryRejectsLostUpdate(t *testing.T) {
	repo := lostRetry{&fakeTaskRepo{tasks: []*domain.Task{newTask(1, domain.TaskStatusFailed)}}}
	_, err := NewTaskService(repo).Retry(t.Context(), 1)
	require.ErrorIs(t, err, domain.ErrInvalidInput)
}

// The requeue response is captured atomically; a worker that finishes and clears
// the task right after waking must not turn the successful retry into a 404.
type vanishingAfterRetry struct {
	*fakeTaskRepo
	updated *domain.Task
	gets    int
}

func (r *vanishingAfterRetry) GetByID(ctx context.Context, id int64) (*domain.Task, error) {
	r.gets++
	if r.gets > 1 {
		return nil, domain.ErrNotFound
	}
	return r.fakeTaskRepo.GetByID(ctx, id)
}

func (r *vanishingAfterRetry) Retry(context.Context, int64) (*domain.Task, error) {
	r.retryCalls++
	return r.updated, nil
}

func TestRetryReturnsAtomicUpdatedTask(t *testing.T) {
	updated := newTask(1, domain.TaskStatusPending)
	repo := &vanishingAfterRetry{
		fakeTaskRepo: &fakeTaskRepo{tasks: []*domain.Task{newTask(1, domain.TaskStatusFailed)}},
		updated:      updated,
	}
	got, err := NewTaskService(repo).Retry(t.Context(), 1)
	require.NoError(t, err)
	require.Same(t, updated, got)
	require.Equal(t, 1, repo.gets, "only the pre-requeue status check may read the task")
}
