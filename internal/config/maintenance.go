package config

import (
	"fmt"
	"strings"
	"time"

	"conduit/internal/housekeeping"
)

// MaintenanceConfig configures housekeeping: the `conduit maintenance` CLI
// (conduit-2cxu) and, when Scheduler.Enabled, the gateway's in-process
// scheduler of non-destructive tasks (docs/housekeeping.md). Every field is
// optional; zero values mean the built-in defaults. The whole section is
// KeyRisk "data retention".
type MaintenanceConfig struct {
	// RetentionDays is how long automated sessions are kept after their last
	// activity. 0 means the default (30).
	RetentionDays int `json:"retention_days,omitempty"`

	// PrunablePrefixes lists the session-key prefixes that session cleanup
	// may delete. Default-deny: sessions whose key does not start with one of
	// these are never deleted. A trailing "_" is implied ("cron" matches
	// "cron_..." but not "cronjob_..."). Empty means
	// DefaultPrunableSessionPrefixes. Prefixes that could match Telegram or
	// TUI sessions are rejected.
	PrunablePrefixes []string `json:"prunable_prefixes,omitempty"`

	// BatchSize is the number of sessions deleted per transaction, keeping
	// each write-lock hold short while the gateway is running. 0 means the
	// default (500).
	BatchSize int `json:"batch_size,omitempty"`

	// BackupDir is where the pre-cleanup VACUUM INTO backup is written.
	// Empty means next to the database file.
	BackupDir string `json:"backup_dir,omitempty" cfg:"path"`

	// KeepBackups is how many "<db>.backup.<timestamp>" files maintenance
	// keeps in the backup directory: after each successful backup, older
	// ones beyond the newest KeepBackups are deleted (conduit-16f0). Only
	// files with exactly that name are ever deleted. Unset means the default
	// (3); 0 keeps all backups (no rotation).
	KeepBackups *int `json:"keep_backups,omitempty"`

	// Scheduler is the gateway's in-process housekeeping scheduler. Off by
	// default: then the gateway runs no housekeeping of its own beyond what
	// it did before (media and surface pruning, thread retention report).
	Scheduler MaintenanceSchedulerConfig `json:"scheduler,omitzero"`

	// Warnings are the thresholds of `conduit maintenance report` and
	// GET /api/housekeeping.
	Warnings MaintenanceWarnings `json:"warnings,omitzero"`

	// Housekeeping holds switches for the CLI's use of housekeeping.
	Housekeeping MaintenanceHousekeepingConfig `json:"housekeeping,omitzero"`

	// Backups configures scheduled backup archives (backup_create,
	// backup_rotate); off while backups.dir is empty.
	Backups MaintenanceBackupsConfig `json:"backups,omitzero"`

	// Retention holds the ages of the Phase C retention tasks
	// (maintenance_retention.go). They delete only with policy "on".
	Retention MaintenanceRetentionConfig `json:"retention,omitzero"`
}

// MaintenanceHousekeepingConfig: `cli_tasks` false makes `conduit
// maintenance run` run only the existing four tasks again (no inventory,
// db_optimize, fts_optimize or db_integrity, no other database opened).
// Runs are still recorded and the lease still taken.
type MaintenanceHousekeepingConfig struct {
	CLITasks *bool `json:"cli_tasks,omitempty"`
}

// CLITasksOn reports whether `maintenance run` also runs the due
// housekeeping tasks (default true).
func (h MaintenanceHousekeepingConfig) CLITasksOn() bool { return h.CLITasks == nil || *h.CLITasks }

// MaintenanceSchedulerConfig configures the in-process scheduler. It runs
// only non-destructive tasks (inventory, db_optimize, fts_optimize,
// db_integrity) when they are due, inside Window, never while turns are
// processing or the gateway drains, under the same lease as
// `conduit maintenance run`.
type MaintenanceSchedulerConfig struct {
	Enabled bool `json:"enabled,omitempty"`
	// Window is "HH:MM-HH:MM" in the config's timezone. Empty means the
	// agent heartbeat's quiet hours when they are enabled, else
	// housekeeping.DefaultWindow (02:00-05:00).
	Window string `json:"window,omitempty"`
	// TaskTimeout bounds one task (default 10m); RunBudget one run
	// (default 30m).
	TaskTimeout Duration `json:"task_timeout,omitempty"`
	RunBudget   Duration `json:"run_budget,omitempty"`
	// Tasks overrides a task's interval or turns it off, by task name.
	// These settings apply to `conduit maintenance run` too.
	Tasks map[string]MaintenanceTaskConfig `json:"tasks,omitempty"`
}

// MaintenanceTaskConfig is one task's override.
type MaintenanceTaskConfig struct {
	// Every replaces the task's interval (at least one hour).
	Every Duration `json:"every,omitempty"`
	// Enabled false turns the task off (it still runs with `run-task`).
	Enabled *bool `json:"enabled,omitempty"`
	// Policy is "on", "report" or "off". It is the only switch that lets a
	// destructive task delete ("on"); for the non-destructive Phase A tasks
	// "report" means a dry run.
	Policy string `json:"policy,omitempty"`
}

// MaintenanceWarnings are report thresholds; zero means the default.
type MaintenanceWarnings struct {
	WALMB           int     `json:"wal_mb,omitempty"`             // warn at this WAL size (default 64)
	WALCritMB       int     `json:"wal_crit_mb,omitempty"`        // crit (default 512)
	FreePct         float64 `json:"free_pct,omitempty"`           // free pages share of a DB over 16 MiB (default 25)
	BackupAgeDays   int     `json:"backup_age_days,omitempty"`    // newest maintenance backup (default 7)
	DiskFreePct     float64 `json:"disk_free_pct,omitempty"`      // warn under (default 15)
	DiskFreeCritPct float64 `json:"disk_free_crit_pct,omitempty"` // crit under (default 5)
	StaleRunDays    int     `json:"stale_run_days,omitempty"`     // scheduler on, no success (default 3)
	// CLIStaleDays warns when `conduit maintenance run` (session cleanup
	// and the other existing tasks) has not succeeded for this many days
	// (default 3; -1 turns the warning off).
	CLIStaleDays int `json:"cli_stale_days,omitempty"`
	// MediaGB warns when the image store is larger (default 5; -1 off).
	MediaGB float64 `json:"media_gb,omitempty"`
}

// Thresholds returns the warning thresholds with defaults filled in.
func (w MaintenanceWarnings) Thresholds() housekeeping.Thresholds {
	th := housekeeping.DefaultThresholds()
	if w.WALMB > 0 {
		th.WALWarnBytes = int64(w.WALMB) << 20
	}
	if w.WALCritMB > 0 {
		th.WALCritBytes = int64(w.WALCritMB) << 20
	}
	if w.FreePct > 0 {
		th.FreePct = w.FreePct
	}
	if w.BackupAgeDays > 0 {
		th.BackupAgeDays = w.BackupAgeDays
	}
	if w.DiskFreePct > 0 {
		th.DiskFreeWarnPct = w.DiskFreePct
	}
	if w.DiskFreeCritPct > 0 {
		th.DiskFreeCritPct = w.DiskFreeCritPct
	}
	if w.StaleRunDays > 0 {
		th.StaleRunDays = w.StaleRunDays
	}
	switch {
	case w.MediaGB > 0:
		th.MediaWarnBytes = int64(w.MediaGB * (1 << 30))
	case w.MediaGB < 0:
		th.MediaWarnBytes = 0
	}
	switch {
	case w.CLIStaleDays > 0:
		th.CLIStaleDays = w.CLIStaleDays
	case w.CLIStaleDays < 0:
		th.CLIStaleDays = 0
	}
	return th
}

// Overrides returns the per-task overrides for the housekeeping runner.
func (s MaintenanceSchedulerConfig) Overrides() map[string]housekeeping.Override {
	out := make(map[string]housekeeping.Override, len(s.Tasks))
	for name, t := range s.Tasks {
		out[name] = housekeeping.Override{Every: t.Every.Duration(), Enabled: t.Enabled, Policy: housekeeping.Policy(t.Policy)}
	}
	return out
}

// minTaskEvery is the shortest interval a task override may set.
const minTaskEvery = time.Hour

// DefaultKeepBackups is the number of maintenance backups kept when
// maintenance.keep_backups is unset.
const DefaultKeepBackups = 3

// EffectiveKeepBackups returns keep_backups, or DefaultKeepBackups when it
// is unset. 0 means keep all.
func (m MaintenanceConfig) EffectiveKeepBackups() int {
	if m.KeepBackups == nil {
		return DefaultKeepBackups
	}
	return *m.KeepBackups
}

// DefaultPrunableSessionPrefixes are the session-key prefixes of automated
// sessions, as the gateway builds them:
//
//	cron_<job>_<nanos>_cron_<uuid8>          (gateway/scheduler_ops.go)
//	heartbeat_<nanos>_heartbeat_<uuid8>      (heartbeat/executor.go)
//	subagent_<nanos>_subagent_<uuid8>        (gateway/subagents.go)
//	test_<user>_<uuid8>                      (gateway/http_helpers.go, /api/test/message)
var DefaultPrunableSessionPrefixes = []string{"cron_", "heartbeat_", "subagent_", "test_"}

// ProtectedSessionPrefixes are session-key prefixes of human conversations.
// No prunable prefix may overlap them.
var ProtectedSessionPrefixes = []string{"telegram_", "tui_"}

// NormalizePrunablePrefixes validates and canonicalises a prunable-prefix
// list: each entry is trimmed and gets a trailing "_" (so matching is on
// the exact key segment), duplicates are dropped, and any entry that could
// match a protected (Telegram/TUI) session key is an error. An empty list
// returns DefaultPrunableSessionPrefixes.
func NormalizePrunablePrefixes(in []string) ([]string, error) {
	if len(in) == 0 {
		return append([]string(nil), DefaultPrunableSessionPrefixes...), nil
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, raw := range in {
		p := strings.TrimSpace(raw)
		if p == "" || p == "_" {
			return nil, fmt.Errorf("maintenance.prunable_prefixes: empty prefix is not allowed")
		}
		for _, r := range p {
			ok := r == '_' || r == '-' || r == '.' || r == ':' ||
				(r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
			if !ok {
				return nil, fmt.Errorf("maintenance.prunable_prefixes: %q contains %q; prefixes are literal (no wildcards)", raw, r)
			}
		}
		if !strings.HasSuffix(p, "_") {
			p += "_"
		}
		lp := strings.ToLower(p)
		for _, prot := range ProtectedSessionPrefixes {
			if strings.HasPrefix(lp, prot) || strings.HasPrefix(prot, lp) {
				return nil, fmt.Errorf("maintenance.prunable_prefixes: %q would match protected %q sessions; Telegram and TUI sessions are never pruned", raw, strings.TrimSuffix(prot, "_"))
			}
		}
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out, nil
}

// validateMaintenance checks the optional maintenance section (conduit-2cxu).
func validateMaintenance(me *multiError, m MaintenanceConfig) {
	if m.RetentionDays < 0 {
		me.add("maintenance.retention_days must be >= 0 (got %d)", m.RetentionDays)
	}
	if m.BatchSize < 0 {
		me.add("maintenance.batch_size must be >= 0 (got %d)", m.BatchSize)
	}
	if m.KeepBackups != nil && *m.KeepBackups < 0 {
		me.add("maintenance.keep_backups must be >= 0 (got %d; 0 keeps all backups)", *m.KeepBackups)
	}
	if _, err := NormalizePrunablePrefixes(m.PrunablePrefixes); err != nil {
		me.add("%v", err)
	}
	validateMaintenanceScheduler(me, m.Scheduler)
	validateMaintenanceBackups(me, m.Backups)
	validateMaintenanceRetention(me, m.Retention)
	w := m.Warnings
	if w.WALMB < 0 || w.WALCritMB < 0 || w.BackupAgeDays < 0 || w.StaleRunDays < 0 {
		me.add("maintenance.warnings: sizes and days must be >= 0")
	}
	if w.CLIStaleDays < -1 {
		me.add("maintenance.warnings.cli_stale_days must be >= 0, or -1 for off (got %d)", w.CLIStaleDays)
	}
	if (w.MediaGB < 0 && w.MediaGB != -1) || w.MediaGB > 1<<20 {
		me.add("maintenance.warnings.media_gb must be between 0 and %d, or -1 for off (got %v)", 1<<20, w.MediaGB)
	}
	for _, p := range []float64{w.FreePct, w.DiskFreePct, w.DiskFreeCritPct} {
		if p < 0 || p > 100 {
			me.add("maintenance.warnings: percentages must be between 0 and 100 (got %v)", p)
		}
	}
}

func validateMaintenanceScheduler(me *multiError, s MaintenanceSchedulerConfig) {
	if s.Window != "" {
		if _, err := housekeeping.ParseWindow(s.Window, time.UTC); err != nil {
			me.add("maintenance.scheduler.window: %v", err)
		}
	}
	if s.TaskTimeout < 0 || s.RunBudget < 0 {
		me.add("maintenance.scheduler: task_timeout and run_budget must be >= 0")
	}
	if s.TaskTimeout > 0 && s.RunBudget > 0 && s.TaskTimeout > s.RunBudget {
		me.add("maintenance.scheduler: task_timeout (%v) is longer than run_budget (%v)", s.TaskTimeout, s.RunBudget)
	}
	known := map[string]bool{}
	names := housekeeping.ConfigurableTaskNames()
	for _, n := range names {
		known[n] = true
	}
	for name, t := range s.Tasks {
		if !known[name] {
			me.add("maintenance.scheduler.tasks: unknown task %q (tasks: %s)", name, strings.Join(names, ", "))
			continue
		}
		switch t.Policy {
		case "", "on", "report", "off":
		default:
			me.add("maintenance.scheduler.tasks.%s.policy must be on, report or off (got %q)", name, t.Policy)
		}
		if t.Every != 0 && t.Every.Duration() < minTaskEvery {
			me.add("maintenance.scheduler.tasks.%s.every must be at least %v (got %v)", name, minTaskEvery, t.Every)
		}
	}
}
