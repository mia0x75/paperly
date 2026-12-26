package dto

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"paperly/internal/domain"
)

func TestTaskActions(t *testing.T) {
	const max = domain.TaskMaxRetryCount
	for _, tc := range []struct {
		kind, status, count int
		retry, recover      bool
	}{
		{domain.TaskKindBackup, domain.TaskStatusFailed, max - 1, true, false},
		{domain.TaskKindBackup, domain.TaskStatusFailed, max, false, false},
		{domain.TaskKindReorderPages, domain.TaskStatusFailed, max, false, true},
		{domain.TaskKindReorderPages, domain.TaskStatusFailed, max + 1, false, false},
		{domain.TaskKindReorderPages, domain.TaskStatusRunning, max, false, false},
	} {
		task := &domain.Task{Kind: tc.kind, Status: tc.status, RetryCount: tc.count}
		for _, view := range []any{NewTaskSummary(task), NewTaskDetail(task)} {
			data, err := json.Marshal(view)
			require.NoError(t, err)
			var fields map[string]any
			require.NoError(t, json.Unmarshal(data, &fields))
			require.Equal(t, tc.retry, fields["can_retry"])
			require.Equal(t, tc.recover, fields["can_recover"])
		}
	}
}
