package worker

import (
	"context"

	"paperly/internal/domain"
)

func handleBackup(ctx context.Context, deps Deps, task *domain.Task) error {
	return deps.Backup.CreateBackup(ctx, task.ID)
}

func notifyBackup(ctx context.Context, deps Deps, task *domain.Task, result error) {
	kind, title, body := domain.MessageKindBackupDone, "自动备份完成", "数据库与试卷文件已自动备份。"
	if result != nil {
		kind, title, body = domain.MessageKindBackupFailed, "自动备份失败", result.Error()
	}
	if _, err := deps.Notify.CreateParentNotice(ctx, kind, title, body, ""); err != nil {
		deps.Log.Warn("backup notice write failed", "task_id", task.ID, "err", err)
	}
}
