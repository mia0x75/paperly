package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"paperly/internal/domain"
)

// Explicit column list; SELECT * is forbidden (AGENTS.md SQLite rules).
const taskColumns = `id, kind, priority, status, retry_count, last_error, detail, created_at, started_at, finished_at`

// Non-blocking enqueue wake signal; nil is a no-op (tests and non-worker call sites).
type Notifier interface {
	Notify()
}

type TaskRepoSQLite struct {
	baseRepo
	// notifier is optional; when set, a successful Insert wakes the Worker.
	notifier Notifier
}

var _ domain.TaskRepository = (*TaskRepoSQLite)(nil)

// UnfinishedReorderDirs includes failed tasks awaiting manual recovery.
func (r *TaskRepoSQLite) UnfinishedReorderDirs(ctx context.Context) ([]string, error) {
	var dirs []string
	if err := r.readExt().SelectContext(ctx, &dirs, `SELECT json_extract(detail,'$.task_dir')
		FROM tasks WHERE kind=? AND status<>?`, domain.TaskKindReorderPages, domain.TaskStatusDone); err != nil {
		return nil, fmt.Errorf("read reorder workspaces: %w", err)
	}
	return dirs, nil
}

// RecoverInterrupted runs once after the single server has bound its listener.
func (r *TaskRepoSQLite) RecoverInterrupted(ctx context.Context) error {
	_, err := r.writeExt().ExecContext(ctx, `UPDATE tasks SET status = ?, started_at = NULL WHERE status = ?`,
		domain.TaskStatusPending, domain.TaskStatusRunning)
	return err
}

func NewTaskRepoSQLite(db *DB) *TaskRepoSQLite {
	return &TaskRepoSQLite{baseRepo: baseRepo{db: db}}
}

// WithNotifier attaches the enqueue wake notifier and returns the receiver for chaining.
// Kept separate from the constructor so existing call sites (main and tests) are unaffected.
func (r *TaskRepoSQLite) WithNotifier(n Notifier) *TaskRepoSQLite {
	r.notifier = n
	return r
}

func (r *TaskRepoSQLite) WithTx(tx any) domain.TaskRepository {
	return &TaskRepoSQLite{baseRepo: r.mustBindTx(tx), notifier: r.notifier}
}

// Assembles WHERE fragment and arguments; all values are parameterized.
func taskFilterSQL(f domain.ListTasksFilter) (string, []any) {
	var clauses []string
	var args []any
	if f.HasStatus {
		clauses = append(clauses, "status = ?")
		args = append(args, f.Status)
	}
	if f.Cursor > 0 {
		clauses = append(clauses, "id < ?")
		args = append(args, f.Cursor)
	}
	if len(clauses) == 0 {
		return "", nil
	}
	return " WHERE " + strings.Join(clauses, " AND "), args
}

// Returns tasks ordered id DESC. The caller passes Limit+1 to probe has_more.
// Uses the read pool.
func (r *TaskRepoSQLite) List(ctx context.Context, f domain.ListTasksFilter) ([]*domain.Task, error) {
	where, args := taskFilterSQL(f)
	var out []*domain.Task
	//nolint:gosec // where is assembled only from fixed keywords and placeholders; all values go through parameters.
	q := `SELECT ` + taskColumns + ` FROM tasks` + where + ` ORDER BY id DESC LIMIT ?`
	if err := r.readExt().SelectContext(ctx, &out, q, append(args, f.Limit)...); err != nil {
		return nil, fmt.Errorf("list tasks: %w", err)
	}
	if out == nil {
		out = make([]*domain.Task, 0)
	}
	return out, nil
}

// Single GROUP BY fetches the full distribution rather than issuing one COUNT per status.
// Uses the read pool.
func (r *TaskRepoSQLite) CountByStatus(ctx context.Context) (map[int]int, error) {
	var rows []struct {
		Status int `db:"status"`
		Count  int `db:"count"`
	}
	if err := r.readExt().SelectContext(ctx, &rows,
		`SELECT status, COUNT(*) AS count FROM tasks GROUP BY status`); err != nil {
		return nil, fmt.Errorf("count tasks by status: %w", err)
	}
	out := make(map[int]int, len(rows))
	for _, r := range rows {
		out[r.Status] = r.Count
	}
	return out, nil
}

func (r *TaskRepoSQLite) GetByID(ctx context.Context, id int64) (*domain.Task, error) {
	var t domain.Task
	err := r.readExt().GetContext(ctx, &t,
		`SELECT `+taskColumns+` FROM tasks WHERE id = ?`, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, domain.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get task by id: %w", err)
	}
	return &t, nil
}

// WHERE carries status=failed; this is the atomic "only failed tasks are retryable" expression.
// Without it, check-then-write could knock a task claimed between calls back to pending,
// causing double execution. RETURNING captures the updated row before notifying the worker,
// so a quick worker completion cannot turn the API response into a missing task. Uses the write pool.
func (r *TaskRepoSQLite) Retry(ctx context.Context, id int64) (*domain.Task, error) {
	return r.requeue(ctx, id, false)
}

func (r *TaskRepoSQLite) RecoverReorder(ctx context.Context, id int64) (*domain.Task, error) {
	return r.requeue(ctx, id, true)
}

func (r *TaskRepoSQLite) requeue(ctx context.Context, id int64, recovery bool) (*domain.Task, error) {
	var t domain.Task
	err := r.writeExt().GetContext(ctx, &t, `
UPDATE tasks
SET status      = ?,
    retry_count = retry_count + 1,
    last_error  = NULL,
    started_at  = NULL,
    finished_at = NULL
WHERE id = ? AND status = ? AND (
    (NOT ? AND retry_count < ?) OR
    (? AND kind = ? AND retry_count = ?)
)
RETURNING `+taskColumns, domain.TaskStatusPending, id, domain.TaskStatusFailed,
		recovery, domain.TaskMaxRetryCount, recovery, domain.TaskKindReorderPages, domain.TaskMaxRetryCount)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, domain.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("retry task %d: %w", id, err)
	}
	// Outside an explicit transaction the update has committed. Tx owners must notify after commit.
	if r.tx == nil && r.notifier != nil {
		r.notifier.Notify()
	}
	return &t, nil
}

// IN allowlist (done, skipped) rather than NOT IN (pending, running) so future states are
// not cleaned by mistake. Uses the write pool.
func (r *TaskRepoSQLite) ClearFinished(ctx context.Context) (int64, error) {
	res, err := r.writeExt().ExecContext(ctx,
		`DELETE FROM tasks WHERE status IN (?, ?)`, domain.TaskStatusDone, domain.TaskStatusSkipped)
	if err != nil {
		return 0, fmt.Errorf("clear finished tasks: %w", err)
	}
	return res.RowsAffected()
}

// InsertBackupOnce retains the local calendar day (YYYYMMDD) after task cleanup.
// Only the same day is a duplicate: a clock correction can move the date backwards.
func (r *TaskRepoSQLite) InsertBackupOnce(ctx context.Context, day int, task *domain.Task) (bool, error) {
	return r.insertWithCursor(ctx, task, `INSERT INTO cursors(task_name,last_id,last_run_at)
		VALUES('daily_backup',?,CURRENT_TIMESTAMP) ON CONFLICT(task_name) DO UPDATE SET
		last_id=excluded.last_id,last_run_at=CURRENT_TIMESTAMP,updated_at=CURRENT_TIMESTAMP
		WHERE cursors.last_id <> excluded.last_id`, day)
}

// InsertGradeOnce keeps the enqueue cursor even after finished tasks are cleared.
// For the same year or after clock rollback, recover an overdue enrollment if all matching attempts
// were skipped, exhausted their retries or have already aged out of the queue.
func (r *TaskRepoSQLite) InsertGradeOnce(ctx context.Context, kidID int64, year int, task *domain.Task) (bool, error) {
	return r.insertWithCursor(ctx, task, `INSERT INTO cursors(task_name,last_id,last_run_at)
			VALUES(?,?,CURRENT_TIMESTAMP) ON CONFLICT(task_name) DO UPDATE SET
			last_id=excluded.last_id,last_run_at=CURRENT_TIMESTAMP,updated_at=CURRENT_TIMESTAMP
			WHERE cursors.last_id < excluded.last_id OR (
				EXISTS (SELECT 1 FROM kids WHERE id=? AND status=? AND grade_year>0 AND grade_year<?)
				AND NOT EXISTS (
					SELECT 1 FROM tasks WHERE kind=? AND status<>? AND (status<>? OR retry_count<?)
					AND CASE WHEN json_valid(detail) THEN
						json_extract(detail,'$.kid_id')=? AND json_extract(detail,'$.enrolled_year')=? END
				)
			)`, fmt.Sprintf("advance_grade:%d", kidID), year, kidID, domain.KidStatusActive, year,
		domain.TaskKindAdvanceGrade, domain.TaskStatusSkipped, domain.TaskStatusFailed, domain.TaskMaxRetryCount, kidID, year)
}

func (r *TaskRepoSQLite) insertWithCursor(ctx context.Context, task *domain.Task, query string, args ...any) (bool, error) {
	inserted := false
	err := r.db.WithinTx(ctx, func(tx domain.Tx) error {
		bound := r.mustBindTx(tx)
		res, err := bound.writeExt().ExecContext(ctx, query, args...)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil || n == 0 {
			return err
		}
		_, err = bound.writeExt().NamedExecContext(ctx, taskInsertSQL, task)
		inserted = err == nil
		return err
	})
	if err != nil {
		return false, err
	}
	if inserted && r.notifier != nil {
		r.notifier.Notify()
	}
	return inserted, nil
}

// Shared by TaskRepoSQLite.Insert and PageRepoSQLite.RebuildPages (same-transaction enqueue).
const taskInsertSQL = `
INSERT INTO tasks (kind, priority, status, retry_count, detail)
VALUES (:kind, :priority, :status, :retry_count, :detail)`

// Enqueues a pending task; status/retry_count come from the caller (default pending/0).
// No timestamps are written (SQLite defaults + Claim/Finish). Uses the write pool.
func (r *TaskRepoSQLite) Insert(ctx context.Context, t *domain.Task) (int64, error) {
	res, err := r.writeExt().NamedExecContext(ctx, taskInsertSQL, t)
	if err != nil {
		return 0, fmt.Errorf("insert task: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("task last insert id: %w", err)
	}
	if r.notifier != nil {
		r.notifier.Notify()
	}
	return id, nil
}

// Single-statement UPDATE ... WHERE id=(SELECT id ... LIMIT 1) fetch-and-occupies atomically.
// Queue head: priority DESC, created_at ASC, id ASC (uses index idx_tasks_status_priority).
// Returns domain.ErrNotFound when queue is empty. Uses the write pool.
// A backup would fail verification while a page reorder is pending, even at higher priority.
func (r *TaskRepoSQLite) Claim(ctx context.Context) (*domain.Task, error) {
	var t domain.Task
	err := r.writeExt().GetContext(ctx, &t, `
UPDATE tasks
SET status = ?, started_at = datetime('now')
WHERE id = (
	SELECT id FROM tasks
	WHERE status = ?
	  AND (kind <> ? OR NOT EXISTS (SELECT 1 FROM tasks WHERE kind = ? AND status = ?))
	ORDER BY priority DESC, created_at ASC, id ASC
	LIMIT 1
)
RETURNING `+taskColumns,
		domain.TaskStatusRunning, domain.TaskStatusPending,
		domain.TaskKindBackup, domain.TaskKindReorderPages, domain.TaskStatusPending)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, domain.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("claim next task: %w", err)
	}
	return &t, nil
}

// WHERE carries status=running; only a task the Worker claimed and still running may be
// finished. ErrNotFound is returned if the condition does not match. Uses the write pool.
func (r *TaskRepoSQLite) Finish(ctx context.Context, id int64) error {
	res, err := r.writeExt().ExecContext(ctx, `
UPDATE tasks
SET status = ?, finished_at = datetime('now')
WHERE id = ? AND status = ?`,
		domain.TaskStatusDone, id, domain.TaskStatusRunning)
	if err != nil {
		return fmt.Errorf("finish task %d: %w", id, err)
	}
	return affectedOrNotFound(res, "task")
}

// Sets status=skipped, last_error=reason, finished_at. Only the running state may be
// skipped. Uses the write pool.
func (r *TaskRepoSQLite) Skip(ctx context.Context, id int64, reason string) error {
	res, err := r.writeExt().ExecContext(ctx, `
UPDATE tasks
SET status = ?, last_error = ?, finished_at = datetime('now')
WHERE id = ? AND status = ?`,
		domain.TaskStatusSkipped, reason, id, domain.TaskStatusRunning)
	if err != nil {
		return fmt.Errorf("skip task %d: %w", id, err)
	}
	return affectedOrNotFound(res, "task")
}

// Retry semantics (retryable=true): increment up to the limit; if still below TaskMaxRetryCount, return
// to pending and clear started_at/finished_at so next Claim restarts timing. If at limit,
// set to failed. retryable=false: set failed directly. Only the running state may be marked
// failed. Uses the write pool.
func (r *TaskRepoSQLite) Fail(ctx context.Context, id int64, lastError string, retryable bool) error {
	if retryable {
		res, err := r.writeExt().ExecContext(ctx, `
UPDATE tasks
SET status      = CASE WHEN retry_count + 1 < ? THEN ? ELSE ? END,
    retry_count = CASE WHEN retry_count < ? THEN retry_count + 1 ELSE retry_count END,
    last_error  = ?,
    started_at  = CASE WHEN retry_count + 1 < ? THEN NULL ELSE started_at END,
    finished_at = CASE WHEN retry_count + 1 < ? THEN NULL ELSE datetime('now') END
WHERE id = ? AND status = ?`,
			domain.TaskMaxRetryCount, domain.TaskStatusPending, domain.TaskStatusFailed,
			domain.TaskMaxRetryCount, lastError,
			domain.TaskMaxRetryCount, domain.TaskMaxRetryCount, id, domain.TaskStatusRunning)
		if err != nil {
			return fmt.Errorf("fail task %d: %w", id, err)
		}
		return affectedOrNotFound(res, "task")
	}

	res, err := r.writeExt().ExecContext(ctx, `
UPDATE tasks
SET status = ?, last_error = ?, finished_at = datetime('now')
WHERE id = ? AND status = ?`,
		domain.TaskStatusFailed, lastError, id, domain.TaskStatusRunning)
	if err != nil {
		return fmt.Errorf("fail task %d: %w", id, err)
	}
	return affectedOrNotFound(res, "task")
}

// A failed reorder still owns staged files and blocks edits until recovery.
func (r *TaskRepoSQLite) ClearOlderThan(ctx context.Context, days int) (int64, error) {
	res, err := r.writeExt().ExecContext(ctx, `
DELETE FROM tasks
WHERE status IN (?, ?, ?)
  AND NOT (kind = ? AND status = ?)
  AND finished_at < datetime('now', ?)`,
		domain.TaskStatusDone, domain.TaskStatusFailed, domain.TaskStatusSkipped,
		domain.TaskKindReorderPages, domain.TaskStatusFailed,
		fmt.Sprintf("-%d days", days))
	if err != nil {
		return 0, fmt.Errorf("clear tasks older than %d days: %w", days, err)
	}
	return res.RowsAffected()
}
