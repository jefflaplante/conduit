package config

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestMaintenanceRetention_Defaults(t *testing.T) {
	var r MaintenanceRetentionConfig
	if r.EffectiveBrainArchiveDays() != 180 || r.EffectiveAlertHistoryDays() != 365 || r.EffectiveDLQDays() != 30 {
		t.Fatalf("defaults = %d %d %d", r.EffectiveBrainArchiveDays(), r.EffectiveAlertHistoryDays(), r.EffectiveDLQDays())
	}
	if p, err := r.HumanSessionPrefixes(); err != nil || len(p) != 0 {
		t.Fatalf("no sessions configured = %v, %v", p, err)
	}
	zero := 0
	r.BrainArchiveDays = &zero
	if r.EffectiveBrainArchiveDays() != 0 {
		t.Fatal("0 (keep forever) not kept")
	}
	// The JSON keys the docs name.
	var m MaintenanceConfig
	if err := json.Unmarshal([]byte(`{"retention":{"brain_archive_days":90,"alert_history_days":400,"dlq_days":7,"sessions":{"telegram_":365}}}`), &m); err != nil {
		t.Fatal(err)
	}
	if m.Retention.EffectiveBrainArchiveDays() != 90 || m.Retention.EffectiveAlertHistoryDays() != 400 ||
		m.Retention.EffectiveDLQDays() != 7 || m.Retention.Sessions["telegram_"] != 365 {
		t.Fatalf("parsed = %+v", m.Retention)
	}
}

func TestMaintenanceRetention_Validation(t *testing.T) {
	neg, huge := -1, 40000
	var me multiError
	validateMaintenance(&me, MaintenanceConfig{Retention: MaintenanceRetentionConfig{BrainArchiveDays: &neg, DLQDays: &huge}})
	err := me.toError()
	if err == nil || !strings.Contains(err.Error(), "brain_archive_days") || !strings.Contains(err.Error(), "dlq_days") {
		t.Fatalf("bad ages: %v", err)
	}
	for _, bad := range []map[string]int{
		{"": 30},
		{"tele*": 30},
		{"cron": 30},       // automated: retention_days governs it
		{"heartbeat_x": 9}, // under an automated prefix
		{"topic": 30},      // topic sessions are never deleted
		{"telegram_": 0},   // days 1..36500
		{"web": 40000},
		{"web": 30, "web_": 60}, // the same prefix twice
	} {
		if _, err := NormalizeHumanRetention(bad); err == nil {
			t.Errorf("%v accepted", bad)
		}
		me = multiError{}
		validateMaintenance(&me, MaintenanceConfig{Retention: MaintenanceRetentionConfig{Sessions: bad}})
		if me.toError() == nil {
			t.Errorf("validate accepted %v", bad)
		}
	}
	got, err := NormalizeHumanRetention(map[string]int{"telegram": 365, "tui_123_": 30, " web ": 90})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got["telegram_"] != 365 || got["tui_123_"] != 30 || got["web_"] != 90 {
		t.Fatalf("normalized = %v", got)
	}
	me = multiError{}
	validateMaintenance(&me, MaintenanceConfig{Scheduler: MaintenanceSchedulerConfig{Tasks: map[string]MaintenanceTaskConfig{
		"brain_archive_retention": {Policy: "on"}, "alert_history_retention": {Policy: "report"},
		"dlq_retention": {Policy: "on"}, "session_retention_human": {Policy: "on"},
	}}})
	if err := me.toError(); err != nil {
		t.Fatalf("retention task overrides refused: %v", err)
	}
	me = multiError{}
	validateMaintenance(&me, MaintenanceConfig{Scheduler: MaintenanceSchedulerConfig{Tasks: map[string]MaintenanceTaskConfig{
		"thread_memo_retention": {Policy: "on"},
	}}})
	if me.toError() == nil {
		t.Fatal("thread_memo_retention accepted: memos are kept forever and have no task")
	}
}

func TestRetentionKeysAndChange(t *testing.T) {
	for _, p := range [][]string{
		{"maintenance", "retention"},
		{"maintenance", "retention", "dlq_days"},
		{"Maintenance", "Retention", "Sessions"},
		{"maintenance", "retention", "sessions", "telegram_"},
		{"maintenance", "scheduler", "tasks", "session_retention_human"},
		{"maintenance", "scheduler", "tasks", "Session_Retention_Human", "policy"},
		{"maintenance", "scheduler", "tasks", "dlq_retention", "policy"},
		{"maintenance", "scheduler", "tasks", "brain_archive_retention", "policy"},
		{"maintenance", "scheduler", "tasks", "alert_history_retention"},
	} {
		if !IsRetentionKey(p) {
			t.Errorf("%v not refused", p)
		}
		if KeyRisk(p) == "" {
			t.Errorf("%v has no risk", p)
		}
	}
	for _, p := range [][]string{
		{"maintenance"},
		{"maintenance", "scheduler", "tasks", "dlq_retention", "every"},
		{"maintenance", "scheduler", "tasks", "tokens_prune", "policy"},
		{"maintenance", "retention_days"},
	} {
		if IsRetentionKey(p) {
			t.Errorf("%v refused", p)
		}
	}
	a, b := Default(), Default()
	if RetentionChanged(a, b) {
		t.Fatal("no change reported as change")
	}
	b.Maintenance.Retention.Sessions = map[string]int{"web_": 30}
	if !RetentionChanged(a, b) {
		t.Fatal("sessions change missed")
	}
	for _, task := range RetentionPolicyTasks {
		b = Default()
		b.Maintenance.Scheduler.Tasks = map[string]MaintenanceTaskConfig{task: {Policy: "on"}}
		if !RetentionChanged(a, b) {
			t.Fatalf("%s policy change missed", task)
		}
	}
	b = Default()
	d := 7
	b.Maintenance.Retention.DLQDays = &d
	if !RetentionChanged(a, b) {
		t.Fatal("dlq_days change missed")
	}
	// Setting the default explicitly is no change.
	b = Default()
	d = DefaultDLQDays
	b.Maintenance.Retention.DLQDays = &d
	if RetentionChanged(a, b) {
		t.Fatal("explicit default reported as change")
	}
	b = Default()
	b.Maintenance.Scheduler.Tasks = map[string]MaintenanceTaskConfig{"dlq_retention": {Every: Duration(48 * time.Hour)}, "tokens_prune": {Policy: "on"}}
	if RetentionChanged(a, b) {
		t.Fatal("every / another task's policy is not a retention change")
	}
}
