// Package health implements the data health check.
//
// Positioning: a single Box machine has no log aggregation and no monitoring
// dashboard, so the health page is the *only* observability entry for parents /
// operators. Therefore each check answers a concrete question rather than "run
// SELECT 1".
//
// Active checks:
//
//	database / schema_version / last_backup /
//	filesystem / maintenance_cursor
//
// maintenance_cursor answers the kind of silent failure where "everything else is
// green but the data is still wrong"—undetectable unless checked.
package health

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"paperly/internal/backup"
	"paperly/internal/domain"
)

type CheckStatus string

// Three states rather than two: ok / warn / error. warn is "usable but worth a
// glance"; separating it from error keeps real failures from being drowned out
// by a pile of small warnings.
const (
	StatusOK    CheckStatus = "ok"
	StatusWarn  CheckStatus = "warn"
	StatusError CheckStatus = "error"
)

// Health-check thresholds (centralized here, for tuning per Box model).
const (
	// WarnDBSizeMB: a main DB larger than this prompts considering backup/cleanup.
	WarnDBSizeMB = 2048
	// WarnBackupAgeHours: warn if the latest backup is older than this many hours
	// (default 25h, i.e. one missed backup cycle).
	WarnBackupAgeHours = 25
)

type Check struct {
	Key        string      `json:"key"`
	Title      string      `json:"title"`
	Status     CheckStatus `json:"status"`
	Value      string      `json:"value"`
	Detail     string      `json:"detail"`
	MeasuredAt time.Time   `json:"measured_at"`
}

// ok / warn / error are three constructor helpers, saving an if/else everywhere.
func ok(key, title, value, detail string) Check {
	return Check{Key: key, Title: title, Status: StatusOK, Value: value, Detail: detail}
}

func warn(key, title, value, detail string) Check {
	return Check{Key: key, Title: title, Status: StatusWarn, Value: value, Detail: detail}
}

func fail(key, title, value, detail string) Check {
	return Check{Key: key, Title: title, Status: StatusError, Value: value, Detail: detail}
}

type Report struct {
	Status    CheckStatus `json:"status"`
	Checks    []Check     `json:"checks"`
	Summary   string      `json:"summary"`
	Elapsed   string      `json:"elapsed"`
	CheckedAt time.Time   `json:"checked_at"`
}

type Service struct {
	listBackups func() ([]backup.Info, error)
	opsRepo     domain.OpsRepository
	metrics     domain.SystemMetricsRepository
	cursorRepo  domain.MaintenanceCursorRepository
	dataDir     string
	nowFn       func() time.Time
}

func NewService(
	opsRepo domain.OpsRepository,
	metrics domain.SystemMetricsRepository,
	cursorRepo domain.MaintenanceCursorRepository,
	dataDir string,
	listBackups func() ([]backup.Info, error),
) *Service {
	return &Service{opsRepo: opsRepo, metrics: metrics, cursorRepo: cursorRepo, dataDir: dataDir, nowFn: time.Now, listBackups: listBackups}
}

// Check runs all health-check items and returns the report.
//
// A single item's failure does not interrupt the whole—the value of the health
// page is that "when one thing is down, the rest is still visible". Only when the
// database is completely unreadable do all items degrade together.
func (s *Service) Check(ctx context.Context) *Report {
	started := s.nowFn()
	report := &Report{Status: StatusOK, CheckedAt: started}

	report.Checks = []Check{
		s.checkDatabase(ctx),
		s.checkSchemaVersion(ctx),
		s.checkLastBackup(ctx),
		s.checkFilesystem(filesystemUsage(s.dataDir)),
		s.checkMaintenanceCursor(ctx),
	}

	// Aggregation: any error makes it error; otherwise any warn makes it warn.
	var warns, errs int
	for _, c := range report.Checks {
		switch c.Status {
		case StatusWarn:
			warns++
		case StatusError:
			errs++
		}
	}
	switch {
	case errs > 0:
		report.Status = StatusError
	case warns > 0:
		report.Status = StatusWarn
	}
	report.Summary = fmt.Sprintf("共 %d 项，告警 %d 项，故障 %d 项", len(report.Checks), warns, errs)
	report.Elapsed = s.nowFn().Sub(started).String()
	return report
}

// checkDatabase check 1: main DB size + quick_check.
func (s *Service) checkDatabase(ctx context.Context) Check {
	const key, title = "database", "数据库"
	size, err := s.opsRepo.DBSize(ctx)
	if err != nil {
		return fail(key, title, "unknown", "failed to read database file size: "+err.Error())
	}
	integrity, err := s.opsRepo.IntegrityCheck(ctx)
	if err != nil {
		return fail(key, title, HumanBytes(size), "integrity check failed: "+err.Error())
	}
	value := HumanBytes(size)
	if integrity != "ok" {
		return fail(key, title, value, "integrity check failed: "+integrity)
	}
	if size > WarnDBSizeMB*1024*1024 {
		return warn(key, title, value, "库体积偏大，建议检查是否有可清理的历史数据")
	}
	return ok(key, title, value, "完整性校验通过")
}

// checkSchemaVersion check 2: dynamically read display_tag (with a fallback).
//
// Never hardcode the version number—"changing the version but forgetting the
// health page" is exactly the bug class this is meant to eliminate.
func (s *Service) checkSchemaVersion(ctx context.Context) Check {
	const key, title = "schema_version", "数据库结构版本"
	tag, err := s.opsRepo.SchemaDisplayTag(ctx)
	if err != nil {
		return fail(key, title, "unknown", "failed to read schema_version: "+err.Error())
	}
	if tag == "unknown" {
		// Fallback rather than crash: both an empty and an old DB must open the
		// health page.
		return warn(key, title, "unknown", "版本记录缺失，建议执行迁移/校验")
	}
	return ok(key, title, tag, "动态读取版本记录")
}

// checkLastBackup check 3: latest backup (the backup_last_at metric).
func (s *Service) checkLastBackup(ctx context.Context) Check {
	const key, title = "last_backup", "最近备份"
	ts, found, err := s.metrics.LatestAt(ctx, domain.MetricBackupLastAt)
	if err != nil {
		return fail(key, title, "unknown", "failed to read backup metrics: "+err.Error())
	}
	if !found {
		return warn(key, title, "从未备份", "尚无成功备份记录，建议立即执行一次")
	}
	value := ts.Local().Format("2006-01-02 15:04")
	age := s.nowFn().Sub(ts)
	if age < 0 {
		return warn(key, title, value, fmt.Sprintf("备份时间晚于当前时间 %s，请检查系统时钟或备份记录", (-age).Round(time.Hour)))
	}
	if age > WarnBackupAgeHours*time.Hour {
		return warn(key, title, value, fmt.Sprintf("距上次备份已 %s，超过 %d 小时周期", age.Round(time.Hour), WarnBackupAgeHours))
	}
	items, err := s.listBackups()
	if err != nil {
		return warn(key, title, value, "部分备份无法读取，请检查备份目录")
	}
	if len(items) == 0 {
		return warn(key, title, value, "未找到可读取的备份快照，请立即备份")
	}
	// List is ordered by publication even after a clock rollback.
	created, err := time.Parse(time.RFC3339, items[0].CreatedAt)
	if err != nil {
		return warn(key, title, value, "最新可读快照时间无效")
	}
	value = created.Local().Format("2006-01-02 15:04")
	age = s.nowFn().Sub(created)
	if age < 0 || age > WarnBackupAgeHours*time.Hour {
		return warn(key, title, value, "最新可读快照已过期或时间异常，请检查系统时钟并重新备份")
	}
	return ok(key, title, value, fmt.Sprintf("距今 %s", age.Round(time.Hour)))
}

// Check disk capacity without walking all historical backup copies on each summary.
func (s *Service) checkFilesystem(usage DiskUsage, supported bool) Check {
	const key, title = "filesystem", "文件系统"
	if !supported {
		if _, err := os.Stat(s.dataDir); err != nil {
			return warn(key, title, "unknown", "读取数据目录失败："+err.Error())
		}
		return ok(key, title, "—", "未获取磁盘容量")
	}
	if usage.Total == 0 || usage.Free > usage.Total {
		return warn(key, title, "—", "无法读取磁盘容量")
	}
	pct := float64(usage.Total-usage.Free) / float64(usage.Total) * 100
	value := fmt.Sprintf("磁盘占用 %.1f%%，剩余 %s / %s", pct, HumanBytes(int64(usage.Free)), HumanBytes(int64(usage.Total)))
	if pct > 90 {
		return warn(key, title, value, "磁盘占用超过 90%，请清理或扩容")
	}
	return ok(key, title, value, "磁盘空间正常")
}

// checkMaintenanceCursor check 10: daily maintenance cursor.
func (s *Service) checkMaintenanceCursor(ctx context.Context) Check {
	const key, title = "maintenance_cursor", "每日维护游标"
	c, err := s.cursorRepo.Get(ctx, domain.CursorTaskDailyMaintenance)
	if errors.Is(err, domain.ErrNotFound) {
		return warn(key, title, "未运行", "尚无维护记录，维护将在首日调度时创建游标")
	}
	if err != nil {
		return fail(key, title, "读取失败", "无法读取维护游标："+err.Error())
	}
	switch c.LastStatus {
	case domain.CursorStatusPending:
		return warn(key, title, "未运行", "等待调度")
	case domain.CursorStatusRunning:
		return warn(key, title, fmt.Sprintf("未完成（id=%d）", c.LastID), "维护仍在运行或已中断，请检查维护日志")
	case domain.CursorStatusFailed:
		return fail(key, title, "失败", "上次维护失败，下次调度时将重试")
	case domain.CursorStatusCompleted:
		// Allow the daily scheduler one hourly tick to pick up an overdue run.
		const maxAge = 24*time.Hour + time.Hour
		now := s.nowFn()
		if c.LastRunAt == nil || c.LastRunAt.After(now) {
			return warn(key, title, "时间异常", "上次维护时间缺失或晚于当前时间，请检查系统时钟")
		}
		if now.Sub(*c.LastRunAt) > maxAge {
			return warn(key, title, "已超期", "上次维护已超过 25 小时，请检查维护日志")
		}
		return ok(key, title, "已完成", "上次维护成功")
	default:
		return fail(key, title, "未知状态", fmt.Sprintf("维护游标状态异常：%d", c.LastStatus))
	}
}

// HumanBytes converts a byte count to a human-readable string.
//
// Exported for reuse by the DTO layer: DB size and assets size are the same
// quantity, and two separate formatters would eventually produce different
// strings at the GB→TB boundary.
func HumanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit && exp < 3; v /= unit {
		div *= unit
		exp++
	}
	suffix := [...]string{"KB", "MB", "GB", "TB"}[exp]
	return fmt.Sprintf("%.1f %s", float64(n)/float64(div), suffix)
}
