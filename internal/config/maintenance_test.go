package config

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"conduit/internal/housekeeping"
)

// conduit-2cxu: prunable session prefixes are exact key segments and may
// never reach Telegram or TUI sessions.
func TestNormalizePrunablePrefixes(t *testing.T) {
	got, err := NormalizePrunablePrefixes(nil)
	if err != nil || !reflect.DeepEqual(got, DefaultPrunableSessionPrefixes) {
		t.Fatalf("default = %v, %v", got, err)
	}
	got, err = NormalizePrunablePrefixes([]string{" cron", "heartbeat_", "cron_", "sub-agent"})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"cron_", "heartbeat_", "sub-agent_"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for _, bad := range []string{"telegram", "Telegram_", "tui", "TUI_", "telegram_123", "tui_jeff", "", " ", "_", "cron*", "cr%n", "a b"} {
		if _, err := NormalizePrunablePrefixes([]string{"cron", bad}); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestValidateMaintenance(t *testing.T) {
	var me multiError
	validateMaintenance(&me, MaintenanceConfig{})
	if err := me.toError(); err != nil {
		t.Fatalf("empty section: %v", err)
	}
	me = multiError{}
	neg := -1
	validateMaintenance(&me, MaintenanceConfig{RetentionDays: -1, BatchSize: -5, PrunablePrefixes: []string{"telegram"}, KeepBackups: &neg})
	err := me.toError()
	if err == nil {
		t.Fatal("invalid section accepted")
	}
	for _, want := range []string{"retention_days", "batch_size", "protected", "keep_backups"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}
}

// conduit-16f0: keep_backups unset means the default; 0 is "keep all".
func TestMaintenanceKeepBackups(t *testing.T) {
	if got := (MaintenanceConfig{}).EffectiveKeepBackups(); got != DefaultKeepBackups {
		t.Fatalf("unset = %d, want %d", got, DefaultKeepBackups)
	}
	zero, five := 0, 5
	if got := (MaintenanceConfig{KeepBackups: &zero}).EffectiveKeepBackups(); got != 0 {
		t.Fatalf("0 = %d", got)
	}
	if got := (MaintenanceConfig{KeepBackups: &five}).EffectiveKeepBackups(); got != 5 {
		t.Fatalf("5 = %d", got)
	}
	var me multiError
	validateMaintenance(&me, MaintenanceConfig{KeepBackups: &zero})
	if err := me.toError(); err != nil {
		t.Fatalf("keep_backups 0 rejected: %v", err)
	}
}

// Housekeeping Phase A: the scheduler and warnings settings are validated
// at load, and unset values mean the defaults.
func TestValidateMaintenanceScheduler(t *testing.T) {
	yes := true
	var me multiError
	validateMaintenance(&me, MaintenanceConfig{
		Scheduler: MaintenanceSchedulerConfig{
			Enabled: true, Window: "01:30-04:00",
			TaskTimeout: Duration(5 * time.Minute), RunBudget: Duration(20 * time.Minute),
			Tasks: map[string]MaintenanceTaskConfig{"fts_optimize": {Every: Duration(48 * time.Hour), Enabled: &yes}},
		},
		Warnings: MaintenanceWarnings{WALMB: 32, DiskFreePct: 10},
	})
	if err := me.toError(); err != nil {
		t.Fatalf("valid scheduler section refused: %v", err)
	}

	me = multiError{}
	validateMaintenance(&me, MaintenanceConfig{
		Scheduler: MaintenanceSchedulerConfig{
			Window:      "03:00-03:00",
			TaskTimeout: Duration(time.Hour), RunBudget: Duration(time.Minute),
			Tasks: map[string]MaintenanceTaskConfig{
				"session_cleanup": {},                             // legacy, never scheduled
				"db_optimize":     {Every: Duration(time.Minute)}, // too often
				"db_integrity":    {Policy: "maybe"},
			},
		},
		Warnings: MaintenanceWarnings{WALMB: -1, FreePct: 150, CLIStaleDays: -2},
	})
	err := me.toError()
	if err == nil {
		t.Fatal("invalid scheduler section accepted")
	}
	for _, want := range []string{"window", "longer than run_budget", `unknown task "session_cleanup"`, "db_optimize.every", "sizes and days", "percentages", "db_integrity.policy", "cli_stale_days"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error lacks %q: %v", want, err)
		}
	}
}

func TestMaintenanceWarningsAndOverrides(t *testing.T) {
	th := (MaintenanceWarnings{}).Thresholds()
	if th != housekeeping.DefaultThresholds() {
		t.Fatalf("zero warnings = %+v", th)
	}
	th = (MaintenanceWarnings{WALMB: 8, StaleRunDays: 9}).Thresholds()
	if th.WALWarnBytes != 8<<20 || th.StaleRunDays != 9 || th.WALCritBytes != housekeeping.DefaultThresholds().WALCritBytes {
		t.Fatalf("thresholds = %+v", th)
	}
	if th := (MaintenanceWarnings{CLIStaleDays: -1}).Thresholds(); th.CLIStaleDays != 0 {
		t.Fatalf("cli_stale_days -1 = %d, want off", th.CLIStaleDays)
	}
	no := false
	ov := MaintenanceSchedulerConfig{Tasks: map[string]MaintenanceTaskConfig{
		"db_integrity": {Enabled: &no}, "inventory": {Every: Duration(12 * time.Hour)}, "fts_optimize": {Policy: "report"},
	}}.Overrides()
	if ov["db_integrity"].Enabled == nil || *ov["db_integrity"].Enabled || ov["inventory"].Every != 12*time.Hour || ov["fts_optimize"].Policy != housekeeping.PolicyReport {
		t.Fatalf("overrides = %+v", ov)
	}
	if !(MaintenanceHousekeepingConfig{}).CLITasksOn() || (MaintenanceHousekeepingConfig{CLITasks: &no}).CLITasksOn() {
		t.Fatal("cli_tasks default must be on, false off")
	}
}
