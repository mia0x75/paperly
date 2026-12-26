package service

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"paperly/internal/domain"
)

func (*fakeTaskRepo) RecoverReorder(context.Context, int64) (int64, error) { return 0, nil }

type lostRetry struct{ *fakeTaskRepo }

func (lostRetry) Retry(context.Context, int64) (int64, error) { return 0, nil }

func TestRetryRejectsLostUpdate(t *testing.T) {
	repo := lostRetry{&fakeTaskRepo{tasks: []*domain.Task{newTask(1, domain.TaskStatusFailed)}}}
	_, err := NewTaskService(repo).Retry(t.Context(), 1)
	require.ErrorIs(t, err, domain.ErrInvalidInput)
}
