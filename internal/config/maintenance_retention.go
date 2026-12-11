package config

import (
	"fmt"
	"sort"
	"strings"
)

// MaintenanceRetentionConfig is maintenance.retention: the ages of the
// Phase C retention tasks (docs/housekeeping.md "Retention (Phase C)").
// Every task starts with policy report (session_retention_human: off), so
// these ages change what the report says a run would delete; nothing is
// deleted until maintenance.scheduler.tasks.<task>.policy is "on".
type MaintenanceRetentionConfig struct {
	// BrainArchiveDays: brain_archive rows (owner and member brains).
	// Unset = 180; 0 = keep forever.
	BrainArchiveDays *int `json:"brain_archive_days,omitempty"`
	// AlertHistoryDays: alert_history rows. Unset = 365; 0 = keep forever.
	AlertHistoryDays *int `json:"alert_history_days,omitempty"`
	// DLQDays: ingest_dlq rows (dropped messages, user text). Unset = 30;
	// 0 = keep forever.
	DLQDays *int `json:"dlq_days,omitempty"`
	// Sessions maps a human session-key prefix to the days after its last
	// activity when session_retention_human may delete it. Empty = the task
	// does nothing. update_config refuses this key (the owner edits the
	// file and runs `conduit config accept`).
	Sessions map[string]int `json:"sessions,omitempty"`
}

// Retention defaults (owner decisions 2026-12-10).
const (
	DefaultBrainArchiveDays = 180
	DefaultAlertHistoryDays = 365
	DefaultDLQDays          = 30
	// maxRetentionDays bounds every age (100 years).
	maxRetentionDays = 36500
)

func daysOr(p *int, def int) int {
	if p == nil {
		return def
	}
	return *p
}

// EffectiveBrainArchiveDays is brain_archive_days or its default.
func (r MaintenanceRetentionConfig) EffectiveBrainArchiveDays() int {
	return daysOr(r.BrainArchiveDays, DefaultBrainArchiveDays)
}

// EffectiveAlertHistoryDays is alert_history_days or its default.
func (r MaintenanceRetentionConfig) EffectiveAlertHistoryDays() int {
	return daysOr(r.AlertHistoryDays, DefaultAlertHistoryDays)
}

// EffectiveDLQDays is dlq_days or its default.
func (r MaintenanceRetentionConfig) EffectiveDLQDays() int { return daysOr(r.DLQDays, DefaultDLQDays) }

// HumanSessionPrefixes returns the normalized session retention map
// (prefix with its trailing "_" → days), or an error naming the first
// invalid entry.
func (r MaintenanceRetentionConfig) HumanSessionPrefixes() (map[string]int, error) {
	return NormalizeHumanRetention(r.Sessions)
}

// NormalizeHumanRetention validates maintenance.retention.sessions. Each
// prefix is literal (letters, digits, "_-.:"), gets a trailing "_" (so it
// matches whole key segments), and must not reach automated sessions
// (session_cleanup's prefixes: use retention_days) or topic sessions
// (never deleted by retention). Telegram and TUI sessions are covered only
// by a prefix that names them: with the trailing "_" no shorter prefix can
// match them. Days must be 1 to 36500.
func NormalizeHumanRetention(in map[string]int) (map[string]int, error) {
	out := make(map[string]int, len(in))
	keys := make([]string, 0, len(in))
	for k := range in {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, raw := range keys {
		days := in[raw]
		p := strings.TrimSpace(raw)
		if p == "" || p == "_" {
			return nil, fmt.Errorf("maintenance.retention.sessions: empty prefix is not allowed")
		}
		for _, r := range p {
			ok := r == '_' || r == '-' || r == '.' || r == ':' ||
				(r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
			if !ok {
				return nil, fmt.Errorf("maintenance.retention.sessions: %q contains %q; prefixes are literal (no wildcards)", raw, r)
			}
		}
		if !strings.HasSuffix(p, "_") {
			p += "_"
		}
		lp := strings.ToLower(p)
		for _, auto := range DefaultPrunableSessionPrefixes {
			if strings.HasPrefix(lp, auto) {
				return nil, fmt.Errorf("maintenance.retention.sessions: %q is an automated session prefix; maintenance.retention_days governs those", raw)
			}
		}
		if strings.HasPrefix(lp, "topic_") {
			return nil, fmt.Errorf("maintenance.retention.sessions: %q would match topic sessions, which retention never deletes", raw)
		}
		if days < 1 || days > maxRetentionDays {
			return nil, fmt.Errorf("maintenance.retention.sessions.%s must be 1 to %d days (got %d)", raw, maxRetentionDays, days)
		}
		if _, dup := out[p]; dup {
			return nil, fmt.Errorf("maintenance.retention.sessions: %q is listed twice", p)
		}
		out[p] = days
	}
	return out, nil
}

func validateMaintenanceRetention(me *multiError, r MaintenanceRetentionConfig) {
	for _, f := range []struct {
		name string
		v    *int
	}{{"brain_archive_days", r.BrainArchiveDays}, {"alert_history_days", r.AlertHistoryDays}, {"dlq_days", r.DLQDays}} {
		if f.v != nil && (*f.v < 0 || *f.v > maxRetentionDays) {
			me.add("maintenance.retention.%s must be 0 (keep forever) to %d (got %d)", f.name, maxRetentionDays, *f.v)
		}
	}
	if _, err := NormalizeHumanRetention(r.Sessions); err != nil {
		me.add("%v", err)
	}
}

// HumanRetentionTask is session_retention_human's name.
const HumanRetentionTask = "session_retention_human"

// RetentionPolicyTasks are the destructive retention tasks whose policy
// update_config refuses to change (with every maintenance.retention key):
// deleting data by age is the owner's decision, made in the file and
// approved with `conduit config accept`, like threads.deletion.
var RetentionPolicyTasks = []string{"brain_archive_retention", "alert_history_retention", "dlq_retention", HumanRetentionTask}

func isRetentionPolicyTask(name string) bool {
	for _, t := range RetentionPolicyTasks {
		if strings.EqualFold(t, name) {
			return true
		}
	}
	return false
}

// IsRetentionKey reports whether a config key path is under
// maintenance.retention (the section included), or is a retention task's
// whole override or its policy (maintenance.scheduler.tasks.<task> or
// .<task>.policy): update_config refuses them.
func IsRetentionKey(path []string) bool {
	if len(path) < 2 || !strings.EqualFold(path[0], "maintenance") {
		return false
	}
	if strings.EqualFold(path[1], "retention") {
		return true
	}
	if len(path) < 4 || !strings.EqualFold(path[1], "scheduler") || !strings.EqualFold(path[2], "tasks") || !isRetentionPolicyTask(path[3]) {
		return false
	}
	return len(path) == 4 || strings.EqualFold(path[4], "policy")
}

// RetentionChanged reports whether next changes any retention setting
// compared with old: an age, the human session prefix map, or a retention
// task's effective policy. Belt and braces for the key check, on the
// parsed configs, so a patch of a parent section is caught too.
func RetentionChanged(old, next *Config) bool {
	if old == nil || next == nil {
		return old != next
	}
	o, n := old.Maintenance, next.Maintenance
	if o.Retention.EffectiveBrainArchiveDays() != n.Retention.EffectiveBrainArchiveDays() ||
		o.Retention.EffectiveAlertHistoryDays() != n.Retention.EffectiveAlertHistoryDays() ||
		o.Retention.EffectiveDLQDays() != n.Retention.EffectiveDLQDays() ||
		len(o.Retention.Sessions) != len(n.Retention.Sessions) {
		return true
	}
	for k, v := range o.Retention.Sessions {
		if nv, ok := n.Retention.Sessions[k]; !ok || nv != v {
			return true
		}
	}
	for _, task := range RetentionPolicyTasks {
		if o.Scheduler.Tasks[task].Policy != n.Scheduler.Tasks[task].Policy {
			return true
		}
	}
	return false
}
