package config

import (
	"path/filepath"
	"time"

	"conduit/internal/housekeeping"
)

// MaintenanceBackupsConfig configures scheduled backups: the housekeeping
// tasks backup_create (archive with `conduit backup create`'s code, verify
// it by planning a restore into a temporary directory, then write its
// SHA-256 next to it) and backup_rotate (keep 7 daily, 4 weekly and 6
// monthly verified archives; policy report until set to on). Nothing runs
// while Dir is empty (docs/housekeeping.md "Scheduled backups").
//
// Archives include secrets (credentials the config names, auth/, tls/...)
// unless NoSecrets: they are written 0600 in a 0700 directory and the
// report warns about wider modes.
type MaintenanceBackupsConfig struct {
	// Dir is where archives go; absolute. Empty = scheduled backups off.
	Dir string `json:"dir,omitempty" cfg:"path"`
	// Every is how often backup_create is due (default 24h, at least 1h).
	// maintenance.scheduler.tasks.backup_create.every overrides it.
	Every Duration `json:"every,omitempty"`
	// KeepDaily, KeepWeekly, KeepMonthly: verified archives kept per UTC
	// day, ISO week and month (defaults 7, 4, 6; 0 = none of that tier).
	KeepDaily   *int `json:"keep_daily,omitempty"`
	KeepWeekly  *int `json:"keep_weekly,omitempty"`
	KeepMonthly *int `json:"keep_monthly,omitempty"`
	// MaxTotalGB bounds all archives together; the oldest kept ones go
	// first, never the newest verified one (0 = no bound).
	MaxTotalGB float64 `json:"max_total_gb,omitempty"`
	// NoSecrets leaves secrets out of the archives (`backup create
	// --no-secrets`). Off by default: the owner chose full archives.
	NoSecrets bool `json:"no_secrets,omitempty"`
}

// Enabled reports whether scheduled backups are configured.
func (b MaintenanceBackupsConfig) Enabled() bool { return b.Dir != "" }

// DefaultBackupEvery is backup_create's interval when every is unset.
const DefaultBackupEvery = 24 * time.Hour

// EffectiveEvery returns every or the default.
func (b MaintenanceBackupsConfig) EffectiveEvery() time.Duration {
	if b.Every > 0 {
		return b.Every.Duration()
	}
	return DefaultBackupEvery
}

// RotationPolicy returns the rotation policy with defaults filled in.
func (b MaintenanceBackupsConfig) RotationPolicy() housekeeping.RotationPolicy {
	p := housekeeping.DefaultRotationPolicy()
	if b.KeepDaily != nil {
		p.KeepDaily = *b.KeepDaily
	}
	if b.KeepWeekly != nil {
		p.KeepWeekly = *b.KeepWeekly
	}
	if b.KeepMonthly != nil {
		p.KeepMonthly = *b.KeepMonthly
	}
	if b.MaxTotalGB > 0 {
		p.MaxTotalBytes = int64(b.MaxTotalGB * (1 << 30))
	}
	return p
}

func validateMaintenanceBackups(me *multiError, b MaintenanceBackupsConfig) {
	if b.Dir != "" && !filepath.IsAbs(b.Dir) {
		me.add("maintenance.backups.dir must be an absolute path (got %q)", b.Dir)
	}
	if b.Every < 0 || (b.Every > 0 && b.Every.Duration() < minTaskEvery) {
		me.add("maintenance.backups.every must be at least %v (got %v)", minTaskEvery, b.Every)
	}
	for name, v := range map[string]*int{"keep_daily": b.KeepDaily, "keep_weekly": b.KeepWeekly, "keep_monthly": b.KeepMonthly} {
		if v != nil && *v < 0 {
			me.add("maintenance.backups.%s must be >= 0 (got %d)", name, *v)
		}
	}
	p := b.RotationPolicy()
	if p.KeepDaily+p.KeepWeekly+p.KeepMonthly == 0 {
		me.add("maintenance.backups: keep_daily, keep_weekly and keep_monthly are all 0; rotation would keep only the newest archive")
	}
	if b.MaxTotalGB < 0 {
		me.add("maintenance.backups.max_total_gb must be >= 0 (got %v)", b.MaxTotalGB)
	}
}
