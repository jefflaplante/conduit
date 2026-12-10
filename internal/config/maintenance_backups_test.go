package config

import (
	"strings"
	"testing"
	"time"
)

func TestMaintenanceBackups_DefaultsAndValidation(t *testing.T) {
	var b MaintenanceBackupsConfig
	if b.Enabled() {
		t.Fatal("backups on without a dir")
	}
	if b.EffectiveEvery() != 24*time.Hour {
		t.Fatalf("every = %v", b.EffectiveEvery())
	}
	p := b.RotationPolicy()
	if p.KeepDaily != 7 || p.KeepWeekly != 4 || p.KeepMonthly != 6 || p.MaxTotalBytes != 0 {
		t.Fatalf("policy = %+v", p)
	}
	two := 2
	b = MaintenanceBackupsConfig{Dir: "/srv/backups", KeepWeekly: &two, MaxTotalGB: 1.5}
	p = b.RotationPolicy()
	if p.KeepWeekly != 2 || p.MaxTotalBytes != 3<<29 {
		t.Fatalf("policy = %+v", p)
	}
	var me multiError
	validateMaintenance(&me, MaintenanceConfig{Backups: b})
	if err := me.toError(); err != nil {
		t.Fatalf("valid: %v", err)
	}

	neg, zero := -1, 0
	me = multiError{}
	validateMaintenance(&me, MaintenanceConfig{Backups: MaintenanceBackupsConfig{
		Dir: "relative/dir", Every: Duration(time.Minute), KeepDaily: &neg, MaxTotalGB: -1,
	}})
	err := me.toError()
	if err == nil {
		t.Fatal("invalid backups accepted")
	}
	for _, want := range []string{"absolute", "every", "keep_daily", "max_total_gb"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}
	me = multiError{}
	validateMaintenance(&me, MaintenanceConfig{Backups: MaintenanceBackupsConfig{KeepDaily: &zero, KeepWeekly: &zero, KeepMonthly: &zero}})
	if me.toError() == nil {
		t.Fatal("all-zero tiers accepted")
	}
	me = multiError{}
	validateMaintenance(&me, MaintenanceConfig{Scheduler: MaintenanceSchedulerConfig{Tasks: map[string]MaintenanceTaskConfig{"backup_rotate": {Policy: "on"}}}})
	if err := me.toError(); err != nil {
		t.Fatalf("backup_rotate override refused: %v", err)
	}
}

func TestBackupTargetKeysAndValidation(t *testing.T) {
	for _, p := range [][]string{{"maintenance", "backups", "dir"}, {"Maintenance", "Backups", "NO_SECRETS"}, {"maintenance", "backups"}} {
		if !IsBackupTargetKey(p) {
			t.Errorf("%v not a backup target key", p)
		}
	}
	if IsBackupTargetKey([]string{"maintenance", "backups", "keep_daily"}) || IsBackupTargetKey([]string{"maintenance"}) {
		t.Error("keep_daily or the section root flagged")
	}
	a, b := Default(), Default()
	b.Maintenance.Backups.NoSecrets = true
	if !BackupTargetChanged(a, b) || BackupTargetChanged(a, Default()) {
		t.Error("BackupTargetChanged")
	}
	if r := KeyRisk([]string{"maintenance", "backups", "keep_daily"}); !strings.Contains(r, "archives containing secrets") {
		t.Errorf("KeyRisk = %q", r)
	}
	var me multiError
	c := Default()
	c.Workspace.ContextDir = "/srv/conduit/workspace"
	c.Maintenance.Backups.Dir = "/srv/conduit/workspace/backups"
	validateBackupsDir(&me, c)
	if me.toError() == nil {
		t.Fatal("backups dir inside the workspace accepted")
	}
	me = multiError{}
	c.Maintenance.Backups.Dir = "/srv/conduit/backups"
	validateBackupsDir(&me, c)
	if err := me.toError(); err != nil {
		t.Fatalf("outside: %v", err)
	}
	me = multiError{}
	validateMaintenance(&me, MaintenanceConfig{Backups: MaintenanceBackupsConfig{Dir: "/srv/b", MaxTotalGB: 1e12}})
	if me.toError() == nil {
		t.Fatal("overflowing max_total_gb accepted")
	}
}
