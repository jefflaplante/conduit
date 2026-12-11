package maintenance

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"conduit/internal/config"
	"conduit/internal/database"
	"conduit/internal/housekeeping"
	"conduit/internal/searchdb"
)

// The Phase C retention tasks as the CLI and the gateway register them
// (docs/housekeeping.md "Retention (Phase C)"). Every one deletes only
// with maintenance.scheduler.tasks.<name>.policy "on"; until then a due
// run records a dry run and the report shows what it would delete.
//
//   - brain_archive_retention: brain_archive rows older than
//     maintenance.retention.brain_archive_days (180), owner and members.
//   - alert_history_retention: alert_history rows older than
//     alert_history_days (365).
//   - dlq_retention: ingest_dlq rows older than dlq_days (30); they hold
//     dropped user text, the audit records row ids only.
//   - session_retention_human: off, see retention_human.go.
//
// The gateway.db tasks run in the CLI only (like tokens_prune): the
// nightly `conduit maintenance run` is where gateway.db deletions happen.
// brain_archive_retention may run in either, like brain_expired_purge.

// Task names.
const (
	TaskBrainArchiveRetention = "brain_archive_retention"
	TaskAlertHistoryRetention = "alert_history_retention"
	TaskDLQRetention          = "dlq_retention"
)

// retentionCfg is the config's retention section (zero without a config).
func (e HousekeepingEnv) retentionCfg() config.MaintenanceRetentionConfig {
	if e.Cfg == nil {
		return config.MaintenanceRetentionConfig{}
	}
	return e.Cfg.Maintenance.Retention
}

// RetentionTasks returns the retention tasks for e: the brain archive task
// always, the gateway.db ones when e has the gateway database.
func (e HousekeepingEnv) RetentionTasks(care *housekeeping.DBCare) []housekeeping.Task {
	r := e.retentionCfg()
	tasks := []housekeeping.Task{&housekeeping.BrainArchiveRetentionTask{Care: care, Days: r.EffectiveBrainArchiveDays()}}
	if e.DB == nil {
		return tasks
	}
	week := 7 * 24 * time.Hour
	alertDays, dlqDays := r.EffectiveAlertHistoryDays(), r.EffectiveDLQDays()
	tasks = append(tasks,
		&housekeeping.TableRetention{
			S: housekeeping.Spec{Name: TaskAlertHistoryRetention,
				Description: fmt.Sprintf("Delete alert_history rows fired more than %d days ago", alertDays),
				Touches:     []string{"gateway.db alert_history"}, Destructive: true, DryRun: true, Every: week,
				Policy: housekeeping.PolicyReport, Host: housekeeping.HostCLI},
			DB: e.DB, Table: "alert_history", IDColumn: "id", TimeColumn: "fired_at", Kind: "alert_history",
			Days: alertDays, Parse: database.ParseStoredTime,
		},
		&housekeeping.TableRetention{
			S: housekeeping.Spec{Name: TaskDLQRetention,
				Description: fmt.Sprintf("Delete dead-lettered ingress messages (ingest_dlq, user text) dropped more than %d days ago", dlqDays),
				Touches:     []string{"gateway.db ingest_dlq"}, Destructive: true, DryRun: true, Every: week,
				Policy: housekeeping.PolicyReport, Host: housekeeping.HostCLI},
			DB: e.DB, Table: "ingest_dlq", IDColumn: "id", TimeColumn: "dropped_at", Kind: "ingest_dlq",
			Days: dlqDays, Parse: database.ParseStoredTime,
		},
	)
	prefixes, perr := r.HumanSessionPrefixes()
	searchPath := ""
	if e.Cfg != nil {
		searchPath = e.Cfg.Search.Path
	}
	cfg := e.Cfg
	tasks = append(tasks, &HumanRetention{
		DB: e.DB, Prefixes: prefixes, ConfigErr: perr,
		SearchPath: searchdb.ResolvePath(searchPath, e.DBPath), OpenSearch: OpenCareDB,
		Busy: e.SessionBusy, GatewayRunning: e.GatewayRunning, Backup: e.retentionBackup,
		AuditKey: func() []byte { return AuditKeyFor(cfg) },
	})
	return tasks
}

// retentionBackup is what session_retention_human needs before it deletes
// anything: a verified scheduled backup archive younger than twice the
// backup schedule, or, failing that (backups not configured, or none
// recent), the VACUUM INTO backup of gateway.db that session cleanup
// writes (rotated to maintenance.keep_backups). It says which.
func (e HousekeepingEnv) retentionBackup(ctx context.Context) (string, error) {
	now := time.Now()
	if e.Cfg != nil && e.Cfg.Maintenance.Backups.Enabled() {
		b := e.Cfg.Maintenance.Backups
		every := b.EffectiveEvery()
		if o, ok := e.Cfg.Maintenance.Scheduler.Tasks["backup_create"]; ok && o.Every > 0 {
			every = o.Every.Duration()
		}
		info := housekeeping.InspectArchives(b.Dir, every, now)
		if info.NewestVerified != nil && now.Sub(*info.NewestVerified) < 2*every {
			return "verified archive from " + info.NewestVerified.UTC().Format(time.RFC3339), nil
		}
	}
	if e.DB == nil || e.DBPath == "" {
		return "", errors.New("no verified backup archive younger than twice the backup schedule, and no gateway database to snapshot")
	}
	keep := config.DefaultKeepBackups
	if e.Cfg != nil {
		keep = e.Cfg.Maintenance.EffectiveKeepBackups()
	}
	path, _, err := BackupAndRotate(ctx, e.DB, e.DBPath, e.BackupDir, keep, now)
	if err != nil {
		return "", fmt.Errorf("no verified backup archive younger than twice the backup schedule, and the VACUUM INTO backup failed: %w", err)
	}
	return "VACUUM INTO " + filepath.Base(path), nil
}

// MemoPlan counts thread memos and their stored text. Memos are kept
// forever (owner decision): no task deletes them, the report only shows
// how much they hold.
func MemoPlan(ctx context.Context, db *sql.DB) *housekeeping.RetentionPlan {
	if db == nil {
		return nil
	}
	p := &housekeeping.RetentionPlan{Task: "thread_memos", Configured: true,
		Detail: "kept forever; no task deletes thread memos"}
	var n int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'thread_memos'`).Scan(&n); err != nil {
		p.Error = err.Error()
		return p
	}
	if n == 0 {
		p.Detail = "no thread_memos table"
		return p
	}
	var bytes sql.NullInt64
	err := db.QueryRowContext(ctx, `SELECT COUNT(*), SUM(length(CAST(title AS BLOB)) + length(CAST(summary AS BLOB)) +
		length(CAST(notes AS BLOB)) + length(CAST(progress AS BLOB)) + length(CAST(media_ids AS BLOB))) FROM thread_memos`).Scan(&p.Rows, &bytes)
	if err != nil {
		p.Error = err.Error()
		return p
	}
	p.Bytes = bytes.Int64
	return p
}

// RetentionPlans asks every retention task of r's registry what it would
// delete now (reads only), with the task's effective policy, and adds the
// thread memo counts.
func RetentionPlans(ctx context.Context, r *housekeeping.Runner, db *sql.DB) []housekeeping.RetentionPlan {
	var out []housekeeping.RetentionPlan
	if r != nil {
		for _, t := range r.Registry.Tasks() {
			pl, ok := t.(housekeeping.RetentionPlanner)
			if !ok {
				continue
			}
			pctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
			p := pl.Plan(pctx)
			cancel()
			p.Policy = r.Spec(t).Policy
			out = append(out, p)
		}
	}
	if m := MemoPlan(ctx, db); m != nil {
		out = append(out, *m)
	}
	return out
}
