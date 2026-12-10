package maintenance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"conduit/internal/config"
	"conduit/internal/members"
	"conduit/internal/scheduler"

	"github.com/robfig/cron/v3"
)

// `conduit maintenance config-report` (design §12): things that rot in the
// config and its companions. It lists and suggests a command; it never
// changes anything.

// ConfigFinding is one item of the config report.
type ConfigFinding struct {
	Area   string `json:"area"`
	Item   string `json:"item"`
	Detail string `json:"detail"`
	Fix    string `json:"fix,omitempty"`
}

// ConfigReport is the whole report; NotChecked names rules it could not
// apply here and why.
type ConfigReport struct {
	GeneratedAt time.Time       `json:"generated_at"`
	Findings    []ConfigFinding `json:"findings"`
	NotChecked  []string        `json:"not_checked,omitempty"`
}

const configStaleAge = 30 * 24 * time.Hour

// BuildConfigReport gathers the findings for e. It reads the config file,
// cron_jobs.json, the members registry and (dry runs) the token and
// pairing prune tasks; it writes nothing.
func BuildConfigReport(ctx context.Context, e HousekeepingEnv, now time.Time) *ConfigReport {
	rep := &ConfigReport{GeneratedAt: now.UTC(), Findings: []ConfigFinding{}}
	add := func(f ConfigFinding) { rep.Findings = append(rep.Findings, f) }

	if e.ConfigPath != "" {
		configKeys(e.ConfigPath, add, rep)
		configCopies(e.ConfigPath, now, add)
	} else {
		rep.NotChecked = append(rep.NotChecked, "config keys and copies: no config file")
	}
	if ws := e.workspace(); ws != "" {
		cronFindings(filepath.Join(ws, "cron_jobs.json"), now, add, rep)
	} else {
		rep.NotChecked = append(rep.NotChecked, "cron jobs: no workspace")
	}
	rep.NotChecked = append(rep.NotChecked,
		"tile refresh jobs without a tile and client declarations not seen for 30 days: not checked yet")
	if e.DB != nil {
		a := &AuthPrune{DB: e.DB, Now: func() time.Time { return now }}
		for _, t := range a.Tasks() {
			res := t.Run(ctx, true)
			name := t.Spec().Name
			fix := "conduit token prune --dry-run"
			if name == "pairings_prune" {
				fix = "conduit pairing prune --dry-run"
			}
			switch {
			case !res.OK:
				rep.NotChecked = append(rep.NotChecked, name+": "+res.Summary)
			case !strings.Contains(res.Summary, "would delete 0 "):
				add(ConfigFinding{Area: "auth", Item: name, Detail: res.Summary, Fix: fix})
			}
		}
	}
	if root := e.dataRoot(); root != "" {
		memberFindings(root, add)
	}
	return rep
}

func configKeys(path string, add func(ConfigFinding), rep *ConfigReport) {
	raw, err := os.ReadFile(path)
	if err != nil {
		rep.NotChecked = append(rep.NotChecked, "config keys: "+err.Error())
		return
	}
	keys, err := config.UnknownKeys(raw)
	if err != nil {
		rep.NotChecked = append(rep.NotChecked, "config keys: "+err.Error())
		return
	}
	for _, k := range keys {
		add(ConfigFinding{Area: "config", Item: k, Detail: "unknown key: ignored when the config loads (typo, or removed in this version)",
			Fix: "edit the config file, then `conduit config accept`"})
	}
}

// configCopies lists hand copies and backups next to the config file
// ("config.json.<anything>") older than 30 days. The approval snapshot
// (".config.json.approved") is not one of them.
func configCopies(path string, now time.Time, add func(ConfigFinding)) {
	dir, base := filepath.Dir(path), filepath.Base(path)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, ent := range entries {
		name := ent.Name()
		if !strings.HasPrefix(name, base+".") || !ent.Type().IsRegular() {
			continue
		}
		info, err := ent.Info()
		if err != nil || now.Sub(info.ModTime()) < configStaleAge {
			continue
		}
		detail := fmt.Sprintf("copy of the config, last changed %s; it may hold old secrets", info.ModTime().UTC().Format("2006-01-02"))
		if name == base+".bak" {
			detail += " (the gateway's own backup, rewritten by update_config)"
		}
		add(ConfigFinding{Area: "config", Item: filepath.Join(dir, name), Detail: detail, Fix: "listed only: delete it by hand if you no longer need it"})
	}
}

// cronFindings applies the cron job rules to cron_jobs.json.
func cronFindings(path string, now time.Time, add func(ConfigFinding), rep *ConfigReport) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	if err != nil {
		rep.NotChecked = append(rep.NotChecked, "cron jobs: "+err.Error())
		return
	}
	var jobs []*scheduler.Job
	if err := json.Unmarshal(raw, &jobs); err != nil {
		rep.NotChecked = append(rep.NotChecked, "cron jobs: "+err.Error())
		return
	}
	sort.Slice(jobs, func(i, j int) bool { return jobs[i].ID < jobs[j].ID })
	const fix = "remove or fix it with the Cron tool (or edit cron_jobs.json while the gateway is stopped)"
	for _, j := range jobs {
		if j == nil {
			continue
		}
		item := j.ID
		if j.Name != "" {
			item += " (" + j.Name + ")"
		}
		last := j.CreatedAt
		if j.LastRun != nil {
			last = *j.LastRun
		}
		switch {
		case !j.Enabled && !last.IsZero() && now.Sub(last) > configStaleAge:
			add(ConfigFinding{Area: "cron", Item: item, Detail: fmt.Sprintf("disabled; last activity %s", last.UTC().Format("2006-01-02")), Fix: fix})
		case j.OneShot && j.LastRun != nil:
			add(ConfigFinding{Area: "cron", Item: item, Detail: "one-shot job that already ran", Fix: fix})
		case j.FailureStreak != nil && (j.FailureStreak.Count >= 10 || now.Sub(j.FailureStreak.Since) > 7*24*time.Hour):
			add(ConfigFinding{Area: "cron", Item: item, Detail: fmt.Sprintf("failing: %d runs in a row since %s", j.FailureStreak.Count, j.FailureStreak.Since.UTC().Format("2006-01-02")), Fix: fix})
		case j.Enabled && !last.IsZero() && now.Sub(last) > configStaleAge && missedRun(j.Schedule, last, now):
			add(ConfigFinding{Area: "cron", Item: item, Detail: fmt.Sprintf("enabled but has not run since %s although its schedule fired since", last.UTC().Format("2006-01-02")), Fix: fix})
		}
	}
}

// memberFindings counts removed members whose directory is still there
// (an interrupted purge). Only a count: member ids stay out of reports.
func memberFindings(root string, add func(ConfigFinding)) {
	f, err := members.Load(members.Path(root))
	if err != nil || f == nil {
		return
	}
	left := 0
	for _, r := range f.Removed {
		if _, err := os.Lstat(filepath.Join(members.Dir(root), r.ID)); err == nil {
			left++
		}
	}
	if left > 0 {
		add(ConfigFinding{Area: "members", Item: fmt.Sprintf("%d removed member(s)", left),
			Detail: "the member directory is still there (removed without --purge, or an interrupted purge)",
			Fix:    "`conduit member list` names them; `conduit member remove <name> --purge` finishes the purge"})
	}
}

// cronParser reads job schedules as the scheduler does (5 or 6 fields,
// descriptors such as @daily).
var cronParser = cron.NewParser(cron.SecondOptional | cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)

// missedRun reports whether the schedule should have fired, a day ago or
// earlier, since last: a yearly job idle for months is not "not running".
// An unparsable schedule counts as missed.
func missedRun(schedule string, last, now time.Time) bool {
	s, err := cronParser.Parse(schedule)
	if err != nil {
		return true
	}
	next := s.Next(last)
	return !next.IsZero() && next.Before(now.Add(-24*time.Hour))
}
