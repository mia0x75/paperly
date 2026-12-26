package worker

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"paperly/internal/domain"
)

var errBackupFailed = errors.New("insufficient disk space")

func TestBackupSuccessNotifies(t *testing.T) {
	backup := &fakeBackup{err: errBackupFailed}
	notifier := &fakeNotifier{}
	deps := testDeps()
	deps.Backup = backup
	deps.Notify = notifier

	store := &fakeTaskStore{}
	deps.Tasks = store
	task := &domain.Task{ID: 1, Kind: domain.TaskKindBackup}
	runUnit(t.Context(), deps, task, handleBackup)
	require.Empty(t, notifier.calls)
	task.RetryCount++
	backup.err = nil
	runUnit(t.Context(), deps, task, handleBackup)
	require.Equal(t, []int64{1}, store.finished)
	require.Equal(t, 2, backup.calls)
	require.Len(t, notifier.calls, 1, "备份成功通知家长")
	require.Equal(t, domain.MessageKindBackupDone, notifier.calls[0].kind)
	require.Equal(t, "自动备份完成", notifier.calls[0].title)
}

func TestBackupFailureNotifiesAndFails(t *testing.T) {
	backup := &fakeBackup{err: errBackupFailed}
	notifier := &fakeNotifier{}
	deps := testDeps()
	deps.Backup = backup
	deps.Notify = notifier

	store := &fakeTaskStore{}
	deps.Tasks = store
	task := &domain.Task{ID: 2, Kind: domain.TaskKindBackup}
	for attempt := range domain.TaskMaxRetryCount {
		require.Empty(t, notifier.calls)
		task.RetryCount = attempt
		store.writeErrors = store.writes + 1
		runUnit(t.Context(), deps, task, handleBackup)
	}
	require.Equal(t, domain.TaskMaxRetryCount, backup.calls)
	require.Equal(t, failCall{errBackupFailed.Error(), true}, store.failed[2])
	require.Len(t, notifier.calls, 1)
	require.Equal(t, domain.MessageKindBackupFailed, notifier.calls[0].kind)
	require.Equal(t, errBackupFailed.Error(), notifier.calls[0].body)
}

// A notice-write failure is only logged; the backup result is unchanged.
func TestBackupNotifyFailureDoesNotChangeResult(t *testing.T) {
	backup := &fakeBackup{}
	notifier := &fakeNotifier{err: errNotifyFailed}
	deps := testDeps()
	deps.Backup = backup
	deps.Notify = notifier

	store := &fakeTaskStore{}
	deps.Tasks = store
	runUnit(t.Context(), deps, &domain.Task{ID: 3, Kind: domain.TaskKindBackup}, handleBackup)
	require.Equal(t, []int64{3}, store.finished, "成功 + 通知失败 → 任务仍成功")
	require.Len(t, notifier.calls, 1)
}

func TestBackupUnpersistedResultDoesNotNotify(t *testing.T) {
	for _, result := range []error{nil, errBackupFailed} {
		notifier := &fakeNotifier{}
		deps := testDeps()
		store := &fakeTaskStore{writeErrors: 1}
		deps.Tasks = store
		deps.Backup = &fakeBackup{err: result}
		deps.Notify = notifier
		task := &domain.Task{ID: 4, Kind: domain.TaskKindBackup, RetryCount: domain.TaskMaxRetryCount - 1}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		runUnit(ctx, deps, task, handleBackup)
		require.Equal(t, 1, store.writes)
		require.Empty(t, notifier.calls)
	}
}
