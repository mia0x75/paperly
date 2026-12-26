package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"paperly/internal/domain"
)

const sqliteTimestampLayout = "2006-01-02 15:04:05"

// MaintenanceCursorRepoSQLite implements domain.MaintenanceCursorRepository on SQLite.
type MaintenanceCursorRepoSQLite struct {
	baseRepo
}

func NewMaintenanceCursorRepoSQLite(db *DB) *MaintenanceCursorRepoSQLite {
	return &MaintenanceCursorRepoSQLite{baseRepo: baseRepo{db: db}}
}

// WithTx returns a shallow copy bound to tx; its statements then run inside that
// transaction.
func (r *MaintenanceCursorRepoSQLite) WithTx(tx any) domain.MaintenanceCursorRepository {
	return &MaintenanceCursorRepoSQLite{baseRepo: r.mustBindTx(tx)}
}

type cursorRow struct {
	ID         int64          `db:"id"`
	TaskName   string         `db:"task_name"`
	LastID     int64          `db:"last_id"`
	LastRunAt  sql.NullString `db:"last_run_at"`
	LastStatus int            `db:"last_status"`
	UpdatedAt  time.Time      `db:"updated_at"`
}

func (r cursorRow) domain() (*domain.MaintenanceCursor, error) {
	c := &domain.MaintenanceCursor{
		ID:         r.ID,
		TaskName:   r.TaskName,
		LastID:     r.LastID,
		LastStatus: r.LastStatus,
		UpdatedAt:  r.UpdatedAt,
	}
	if r.LastRunAt.Valid {
		parsed, err := parseCursorTime(r.LastRunAt.String)
		if err != nil {
			return nil, fmt.Errorf("parse cursor timestamp %q: %w", r.LastRunAt.String, err)
		}
		c.LastRunAt = &parsed
	}
	return c, nil
}

// parseCursorTime also accepts legacy Go time.String values written by
// modernc/sqlite (for example "2026-12-25 10:00:00 +0545 +0545").
func parseCursorTime(raw string) (time.Time, error) {
	s := strings.TrimSpace(raw)
	if i := strings.Index(s, " m="); i >= 0 {
		s = s[:i]
	}
	// Fixed numeric zones such as "+0545" are valid Go time.String zone names,
	// but Go's MST layout does not accept digits; the numeric offset is enough.
	if fields := strings.Fields(s); len(fields) == 4 {
		if t, err := time.Parse("2006-01-02 15:04:05.999999999 -0700", strings.Join(fields[:3], " ")); err == nil {
			return t, nil
		}
	}
	for _, layout := range []string{
		"2006-01-02 15:04:05.999999999 -0700 MST",
		"2006-01-02 15:04:05 -0700 MST",
		time.RFC3339Nano,
		"2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02 15:04:05Z07:00",
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, nil
		}
	}
	for _, layout := range []string{"2006-01-02 15:04:05.999999999", sqliteTimestampLayout, "2006-01-02"} {
		if t, err := time.ParseInLocation(layout, s, time.UTC); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("unsupported timestamp format")
}

// Get returns domain.ErrNotFound if the cursor is absent; the service supplies a default
// on first run.
func (r *MaintenanceCursorRepoSQLite) Get(ctx context.Context, taskName string) (*domain.MaintenanceCursor, error) {
	var row cursorRow
	err := r.readExt().GetContext(ctx, &row, `
SELECT id, task_name, last_id, CAST(last_run_at AS TEXT) AS last_run_at, last_status, updated_at
FROM cursors WHERE task_name = ?`, taskName)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, domain.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get maintenance cursor %s: %w", taskName, err)
	}
	c, err := row.domain()
	if err != nil {
		return nil, fmt.Errorf("get maintenance cursor %s: %w", taskName, err)
	}
	return c, nil
}

// Upsert inserts or updates the row by task_name.
//
// last_run_at is passed through as-is so NULL stays NULL: DailyMaintenance writes a
// timestamp every batch, and the struct zero value would otherwise store
// "0001-01-01 00:00:00" and pollute the health page.
func (r *MaintenanceCursorRepoSQLite) Upsert(ctx context.Context, c *domain.MaintenanceCursor) error {
	var lastRun any
	if c.LastRunAt != nil {
		lastRun = c.LastRunAt.UTC().Format(sqliteTimestampLayout)
	}
	_, err := r.writeExt().ExecContext(ctx, `
INSERT INTO cursors (task_name, last_id, last_run_at, last_status, updated_at)
VALUES (?, ?, ?, ?, datetime('now'))
ON CONFLICT(task_name) DO UPDATE SET
    last_id     = excluded.last_id,
    last_run_at = excluded.last_run_at,
    last_status = excluded.last_status,
    updated_at  = excluded.updated_at`,
		c.TaskName, c.LastID, lastRun, c.LastStatus)
	if err != nil {
		return fmt.Errorf("upsert maintenance cursor %s: %w", c.TaskName, err)
	}
	return nil
}

// List returns all cursors ordered by task_name, for the health page.
func (r *MaintenanceCursorRepoSQLite) List(ctx context.Context) ([]*domain.MaintenanceCursor, error) {
	var rows []cursorRow
	err := r.readExt().SelectContext(ctx, &rows, `
SELECT id, task_name, last_id, CAST(last_run_at AS TEXT) AS last_run_at, last_status, updated_at
FROM cursors ORDER BY task_name`)
	if err != nil {
		return nil, fmt.Errorf("list maintenance cursors: %w", err)
	}
	out := make([]*domain.MaintenanceCursor, 0, len(rows))
	for _, row := range rows {
		c, err := row.domain()
		if err != nil {
			return nil, fmt.Errorf("list maintenance cursors: %w", err)
		}
		out = append(out, c)
	}
	return out, nil
}
