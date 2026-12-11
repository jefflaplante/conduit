package housekeeping

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Severities of a warning (the same words as /api/status checks).
const (
	SevOK   = "ok"
	SevWarn = "warn"
	SevCrit = "crit"
)

// Warning is one thing the owner should look at.
type Warning struct {
	Code     string `json:"code"`
	Severity string `json:"severity"`
	Subject  string `json:"subject"`
	Detail   string `json:"detail"`
}

// Thresholds turn measurements into warnings (config maintenance.warnings).
type Thresholds struct {
	WALWarnBytes    int64   `json:"wal_warn_bytes"`
	WALCritBytes    int64   `json:"wal_crit_bytes"`
	FreePct         float64 `json:"free_pct"`        // free pages share of a DB
	FreeMinBytes    int64   `json:"free_min_bytes"`  // ...of a DB at least this large
	BackupAgeDays   int     `json:"backup_age_days"` // newest maintenance backup
	DiskFreeWarnPct float64 `json:"disk_free_warn_pct"`
	DiskFreeCritPct float64 `json:"disk_free_crit_pct"`
	StaleRunDays    int     `json:"stale_run_days"` // scheduler on, no successful run
	// CLIStaleDays: no successful run of the existing `conduit maintenance`
	// tasks (session cleanup and the others: only the CLI runs them) in
	// this many days; 0 = off.
	CLIStaleDays int `json:"cli_stale_days"`
	// MediaWarnBytes warns when the image store (<data_dir>/media) is
	// larger: chat images now live as long as their messages. 0 = off.
	MediaWarnBytes int64 `json:"media_warn_bytes"`
}

// DefaultThresholds are the design's defaults.
func DefaultThresholds() Thresholds {
	return Thresholds{
		WALWarnBytes: 64 << 20, WALCritBytes: 512 << 20,
		FreePct: 25, FreeMinBytes: 16 << 20,
		BackupAgeDays:   7,
		DiskFreeWarnPct: 15, DiskFreeCritPct: 5,
		StaleRunDays:   3,
		CLIStaleDays:   3,
		MediaWarnBytes: 5 << 30,
	}
}

// Disk is the data directory's filesystem.
type Disk struct {
	Path       string  `json:"path,omitempty"`
	TotalBytes uint64  `json:"total_bytes,omitempty"`
	FreeBytes  uint64  `json:"free_bytes,omitempty"`
	FreePct    float64 `json:"free_pct,omitempty"`
}

// Backups describes the maintenance VACUUM INTO backups.
type Backups struct {
	Dir    string     `json:"dir"`
	Count  int        `json:"count"`
	Bytes  int64      `json:"bytes"`
	Newest *time.Time `json:"newest,omitempty"`
}

// TaskStatus is one registry task in the report.
type TaskStatus struct {
	Spec        Spec       `json:"spec"`
	LastRun     *Run       `json:"last_run,omitempty"`
	LastSuccess *Run       `json:"last_success,omitempty"`
	FailStreak  int        `json:"fail_streak,omitempty"`
	NextDue     *time.Time `json:"next_due,omitempty"`
	Due         bool       `json:"due"`
}

// SchedulerInfo says whether the in-process scheduler runs and when.
type SchedulerInfo struct {
	Enabled bool       `json:"enabled"`
	Window  string     `json:"window,omitempty"`
	Lease   *LeaseInfo `json:"lease,omitempty"`
}

// Growth is the change of one database or family since the previous
// inventory.
type Growth struct {
	Name  string `json:"name"`
	Bytes int64  `json:"bytes"`
}

// Summary is the tile-friendly block: everything a home tile needs.
type Summary struct {
	State            string     `json:"state"`
	Headline         string     `json:"headline"`
	TotalBytes       int64      `json:"total_bytes"`
	ReclaimableBytes int64      `json:"reclaimable_bytes"`
	LastRun          *time.Time `json:"last_run,omitempty"`
	Warnings         int        `json:"warnings"`
}

// Report is what `conduit maintenance report` and GET /api/housekeeping
// return.
type Report struct {
	GeneratedAt time.Time  `json:"generated_at"`
	Inventory   *Inventory `json:"inventory"`
	// PreviousAt is when the inventory Growth compares with was taken.
	PreviousAt *time.Time      `json:"previous_at,omitempty"`
	Growth     []Growth        `json:"growth,omitempty"`
	Tasks      []TaskStatus    `json:"tasks"`
	Plans      map[string]any  `json:"plans,omitempty"`
	Disk       Disk            `json:"disk"`
	Backups    *Backups        `json:"backups,omitempty"`
	Archives   *ArchiveInfo    `json:"archives,omitempty"`
	Audit      []AuditFileInfo `json:"audit_files,omitempty"`
	// Retention is what each retention task would delete now (counts and
	// the oldest age) and the thread memo counts.
	Retention []RetentionPlan `json:"retention,omitempty"`
	Scheduler SchedulerInfo   `json:"scheduler"`
	Warnings  []Warning       `json:"warnings"`
	Summary   Summary         `json:"summary"`
	Extra     json.RawMessage `json:"extra,omitempty"`
}

// BuildInput is everything Build needs; the caller gathers it.
type BuildInput struct {
	Now        time.Time
	Inventory  *Inventory
	Previous   *Inventory // the last recorded inventory, or nil
	Runner     *Runner
	States     map[string]TaskState
	Thresholds Thresholds
	Disk       Disk
	Backups    *Backups
	// Archives is the scheduled backups directory, nil when
	// maintenance.backups has no dir.
	Archives  *ArchiveInfo
	Audit     []AuditFileInfo
	Scheduler SchedulerInfo
	Retention []RetentionPlan
}

// Build assembles a Report and judges its warnings.
func Build(in BuildInput) *Report {
	rep := &Report{
		GeneratedAt: in.Now.UTC(), Inventory: in.Inventory, Disk: in.Disk,
		Backups: in.Backups, Archives: in.Archives, Audit: in.Audit, Scheduler: in.Scheduler, Warnings: []Warning{},
		Retention: in.Retention,
	}
	if rep.Inventory == nil {
		rep.Inventory = &Inventory{Taken: in.Now.UTC()}
	}
	// Members' databases appear as one folded entry: the report (and
	// /api/housekeeping) never names a member.
	rep.Inventory = rep.Inventory.ForHistory()
	if in.Previous != nil {
		t := in.Previous.Taken
		rep.PreviousAt = &t
		rep.Growth = growth(in.Previous, rep.Inventory)
	}
	var lastRun *time.Time
	if in.Runner != nil {
		for _, task := range in.Runner.Registry.Tasks() {
			s := in.Runner.Spec(task)
			st := in.States[s.Name]
			ts := TaskStatus{Spec: s, LastRun: st.LastRun, LastSuccess: st.LastSuccess, FailStreak: st.FailStreak,
				Due: Due(s, st, in.Now)}
			if next := NextDue(s, st); !next.IsZero() {
				ts.NextDue = &next
			}
			if st.LastRun != nil && (lastRun == nil || st.LastRun.Finished.After(*lastRun)) {
				f := st.LastRun.Finished
				lastRun = &f
			}
			rep.Tasks = append(rep.Tasks, ts)
		}
	}
	rep.Warnings = append(rep.Warnings, Judge(rep, in.Thresholds, in.Now)...)
	rep.Summary = summarize(rep, lastRun)
	return rep
}

func growth(prev, cur *Inventory) []Growth {
	before := map[string]int64{}
	for _, d := range prev.Databases {
		before["db:"+d.Name] = d.Bytes + d.WALBytes
	}
	for _, f := range prev.Files {
		before["files:"+f.Name] = f.Bytes
	}
	var out []Growth
	add := func(key string, now int64) {
		if b, ok := before[key]; ok && now != b {
			out = append(out, Growth{Name: key, Bytes: now - b})
		}
	}
	for _, d := range cur.Databases {
		add("db:"+d.Name, d.Bytes+d.WALBytes)
	}
	for _, f := range cur.Files {
		add("files:"+f.Name, f.Bytes)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Bytes > out[j].Bytes })
	return out
}

// Judge returns the warnings for a report.
func Judge(rep *Report, th Thresholds, now time.Time) []Warning {
	var w []Warning
	add := func(code, sev, subject, format string, args ...any) {
		w = append(w, Warning{Code: code, Severity: sev, Subject: subject, Detail: fmt.Sprintf(format, args...)})
	}
	for _, d := range rep.Inventory.Databases {
		if d.Error != "" {
			add("db_unreadable", SevWarn, d.Name, "could not measure: %s", d.Error)
		}
		switch {
		case th.WALCritBytes > 0 && d.WALBytes >= th.WALCritBytes:
			add("wal_large", SevCrit, d.Name, "WAL is %s", HumanBytes(d.WALBytes))
		case th.WALWarnBytes > 0 && d.WALBytes >= th.WALWarnBytes:
			add("wal_large", SevWarn, d.Name, "WAL is %s", HumanBytes(d.WALBytes))
		}
		if th.FreePct > 0 && d.Bytes >= th.FreeMinBytes && d.PageCount > 0 &&
			float64(d.FreePages)*100/float64(d.PageCount) >= th.FreePct {
			add("free_pages", SevWarn, d.Name, "%s free (%.0f%% of %s); a VACUUM would reclaim it",
				HumanBytes(d.Reclaimable), float64(d.FreePages)*100/float64(d.PageCount), HumanBytes(d.Bytes))
		}
	}
	if b := rep.Backups; b != nil && b.Count > 0 && b.Newest != nil && th.BackupAgeDays > 0 {
		if age := now.Sub(*b.Newest); age > time.Duration(th.BackupAgeDays)*24*time.Hour {
			add("backup_old", SevWarn, "maintenance backups", "newest backup is %d days old", int(age.Hours()/24))
		}
	}
	if th.MediaWarnBytes > 0 {
		for _, f := range rep.Inventory.Files {
			if f.Name == "media" && f.Bytes > th.MediaWarnBytes {
				add("media_large", SevWarn, "media", "the image store holds %s in %d files (over %s); chat images are kept as long as their messages",
					HumanBytes(f.Bytes), f.Files, HumanBytes(th.MediaWarnBytes))
			}
		}
	}
	w = append(w, judgeArchives(rep.Archives, now)...)
	w = append(w, judgeBackupRuns(rep.Tasks, now)...)
	w = append(w, judgeAuditFiles(rep.Audit, now)...)
	if d := rep.Disk; d.TotalBytes > 0 {
		switch {
		case th.DiskFreeCritPct > 0 && d.FreePct < th.DiskFreeCritPct:
			add("disk_free", SevCrit, d.Path, "%.1f%% free (%s)", d.FreePct, HumanBytes(int64(d.FreeBytes)))
		case th.DiskFreeWarnPct > 0 && d.FreePct < th.DiskFreeWarnPct:
			add("disk_free", SevWarn, d.Path, "%.1f%% free (%s)", d.FreePct, HumanBytes(int64(d.FreeBytes)))
		}
	}
	var newestOK, newestCLI time.Time
	legacy := 0
	for _, t := range rep.Tasks {
		if t.Spec.Legacy {
			legacy++
			if t.LastSuccess != nil && t.LastSuccess.Finished.After(newestCLI) {
				newestCLI = t.LastSuccess.Finished
			}
		} else if t.LastSuccess != nil && t.LastSuccess.Finished.After(newestOK) {
			newestOK = t.LastSuccess.Finished
		}
		if t.LastRun == nil {
			continue
		}
		if t.LastRun.Outcome == OutcomeFailed {
			sev := SevWarn
			if strings.Contains(t.LastRun.Summary, IntegrityFailedMark) {
				sev = SevCrit
			}
			add("task_failed", sev, t.Spec.Name, "last run %s failed: %s", t.LastRun.Started.UTC().Format(time.RFC3339), t.LastRun.Summary)
		}
		for _, tw := range t.LastRun.Warnings {
			add("task_warning", SevWarn, t.Spec.Name, "%s", tw)
		}
	}
	if rep.Scheduler.Enabled && th.StaleRunDays > 0 && len(rep.Tasks) > legacy {
		if newestOK.IsZero() || now.Sub(newestOK) > time.Duration(th.StaleRunDays)*24*time.Hour {
			add("scheduler_stale", SevWarn, "scheduler", "no successful housekeeping run in %d days", th.StaleRunDays)
		}
	}
	// The existing tasks run only from `conduit maintenance run` (the
	// nightly timer): the scheduler never runs them, so this is checked
	// whether it is on or not.
	if legacy > 0 && th.CLIStaleDays > 0 {
		switch {
		case newestCLI.IsZero():
			add("maintenance_not_running", SevWarn, "nightly maintenance", "no successful `conduit maintenance run` recorded (is the timer installed?)")
		case now.Sub(newestCLI) > time.Duration(th.CLIStaleDays)*24*time.Hour:
			add("maintenance_not_running", SevWarn, "nightly maintenance", "no successful `conduit maintenance run` since %s (%d days)",
				newestCLI.UTC().Format(time.RFC3339), int(now.Sub(newestCLI).Hours()/24))
		}
	}
	return w
}

func summarize(rep *Report, lastRun *time.Time) Summary {
	s := Summary{
		State:            SevOK,
		TotalBytes:       rep.Inventory.TotalBytes(),
		ReclaimableBytes: rep.Inventory.Reclaimable(),
		LastRun:          lastRun,
		Warnings:         len(rep.Warnings),
	}
	var worst *Warning
	for i := range rep.Warnings {
		wn := &rep.Warnings[i]
		if wn.Severity == SevCrit && s.State != SevCrit {
			s.State, worst = SevCrit, wn
		} else if wn.Severity == SevWarn && s.State == SevOK {
			s.State, worst = SevWarn, wn
		}
	}
	if worst != nil {
		s.Headline = worst.Subject + ": " + worst.Detail
		if n := len(rep.Warnings); n > 1 {
			s.Headline += fmt.Sprintf(" (+%d more)", n-1)
		}
	} else {
		s.Headline = fmt.Sprintf("%s stored, %s reclaimable", HumanBytes(s.TotalBytes), HumanBytes(s.ReclaimableBytes))
	}
	return s
}

// DecodeInventory reads the inventory a recorded `inventory` run carries.
func DecodeInventory(r *Run) (*Inventory, error) {
	if r == nil || len(r.Details) == 0 {
		return nil, nil
	}
	var wrap struct {
		Details *Inventory `json:"details"`
	}
	if err := json.Unmarshal(r.Details, &wrap); err != nil {
		return nil, err
	}
	return wrap.Details, nil
}

// judgeArchives warns about scheduled backup archives: none verified, the
// newest verified one older than 2x the schedule (crit at 4x), archives
// that failed verification, and modes wider than 0700/0600.
func judgeArchives(a *ArchiveInfo, now time.Time) []Warning {
	if a == nil {
		return nil
	}
	var w []Warning
	add := func(code, sev, format string, args ...any) {
		w = append(w, Warning{Code: code, Severity: sev, Subject: "backup archives", Detail: fmt.Sprintf(format, args...)})
	}
	if a.Error != "" {
		add("backup_archives_unreadable", SevWarn, "could not list %s: %s", a.Dir, a.Error)
	}
	every := a.Every
	if every <= 0 {
		every = 24 * time.Hour
	}
	switch {
	case a.NewestVerified == nil:
		add("backup_missing", SevWarn, "no verified backup archive in %s yet", a.Dir)
	case now.Sub(*a.NewestVerified) > 4*every:
		add("backup_old", SevCrit, "newest verified archive is from %s (over 4x the %s schedule)",
			a.NewestVerified.UTC().Format(time.RFC3339), every)
	case now.Sub(*a.NewestVerified) > 2*every:
		add("backup_old", SevWarn, "newest verified archive is from %s (over 2x the %s schedule)",
			a.NewestVerified.UTC().Format(time.RFC3339), every)
	}
	if a.Future > 0 {
		add("backup_clock", SevWarn, "%d archive(s) dated after now: the clock went back; backup_create refuses and rotation deletes nothing until the clock is right", a.Future)
	}
	if a.Failed > 0 {
		add("backup_failed", SevWarn, "%d archive(s) failed verification and were quarantined as *%s", a.Failed, FailedSuffix)
	}
	if a.MaxTotalBytes > 0 && a.NewestVerifiedBytes > a.MaxTotalBytes {
		add("backup_max_total", SevWarn, "max_total_gb (%s) is smaller than the newest verified archive (%s); it is kept anyway", HumanBytes(a.MaxTotalBytes), HumanBytes(a.NewestVerifiedBytes))
	}
	if a.Unverified > 0 {
		add("backup_unverified", SevWarn, "%d archive(s) without a verification file (failed or interrupted backup_create); rotation keeps them", a.Unverified)
	}
	for _, p := range a.ModeProblems {
		add("backup_mode", SevWarn, "%s: the archives include secrets", p)
	}
	return w
}

// BackupFailStreakWarn is how many backup_create failures in a row (cut
// off, verification failed, anything) make backup_not_running fire.
const BackupFailStreakWarn = 3

// judgeBackupRuns warns backup_not_running when backup_create is enabled
// and its last success is older than twice its interval (or it never
// succeeded), or its last BackupFailStreakWarn runs failed.
func judgeBackupRuns(tasks []TaskStatus, now time.Time) []Warning {
	for _, t := range tasks {
		if t.Spec.Name != "backup_create" || t.Spec.Policy == PolicyOff {
			continue
		}
		every := t.Spec.Every
		if every <= 0 {
			every = 24 * time.Hour
		}
		mk := func(format string, args ...any) []Warning {
			return []Warning{{Code: "backup_not_running", Severity: SevWarn, Subject: "backup_create", Detail: fmt.Sprintf(format, args...)}}
		}
		switch {
		case t.FailStreak >= BackupFailStreakWarn:
			return mk("the last %d scheduled backups failed or were cut off", t.FailStreak)
		case t.LastSuccess == nil:
			return mk("no scheduled backup has succeeded yet (is the nightly `conduit maintenance run` installed?)")
		case now.Sub(t.LastSuccess.Finished) > 2*every:
			return mk("no successful scheduled backup since %s", t.LastSuccess.Finished.UTC().Format(time.RFC3339))
		}
	}
	return nil
}
