package housekeeping

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func codes(ws []Warning) string {
	var out []string
	for _, w := range ws {
		out = append(out, w.Code+"/"+w.Severity+"/"+w.Subject)
	}
	return strings.Join(out, ",")
}

func TestJudge_Thresholds(t *testing.T) {
	now := time.Date(2026, 3, 1, 3, 0, 0, 0, time.UTC)
	old := now.Add(-10 * 24 * time.Hour)
	rep := &Report{
		Inventory: &Inventory{Databases: []DBStats{
			{Name: "gateway", Bytes: 100 << 20, WALBytes: 70 << 20, PageCount: 1000, FreePages: 300, PageSize: 4096, Reclaimable: 300 * 4096},
			{Name: "brain", Bytes: 1 << 20, WALBytes: 600 << 20, PageCount: 100, FreePages: 90}, // small: no free-page warning
			{Name: "search", Error: "locked"},
		}},
		Backups: &Backups{Count: 2, Newest: &old},
		Disk:    Disk{Path: "/data", TotalBytes: 100, FreeBytes: 4, FreePct: 4},
		Tasks: []TaskStatus{
			{Spec: Spec{Name: "db_integrity"}, LastRun: &Run{Outcome: OutcomeFailed, Summary: IntegrityFailedMark + "; checked 1 database(s); 1 failed: gateway: row 3 missing from index"}},
			{Spec: Spec{Name: "db_optimize"}, LastRun: &Run{Outcome: OutcomeOK}, LastSuccess: &Run{Outcome: OutcomeOK, Finished: now.Add(-time.Hour)}},
		},
		Scheduler: SchedulerInfo{Enabled: true},
	}
	got := codes(Judge(rep, DefaultThresholds(), now))
	want := "db_unreadable/warn/search,wal_large/warn/gateway,free_pages/warn/gateway,wal_large/crit/brain," +
		"backup_old/warn/maintenance backups,disk_free/crit//data,task_failed/crit/db_integrity"
	for _, w := range strings.Split(want, ",") {
		if !strings.Contains(got, w) {
			t.Errorf("missing %s in %s", w, got)
		}
	}
	if strings.Contains(got, "scheduler_stale") {
		t.Errorf("fresh success reported stale: %s", got)
	}

	// Scheduler on and nothing succeeded for days: stale.
	rep.Tasks[1].LastSuccess.Finished = now.Add(-4 * 24 * time.Hour)
	if got := codes(Judge(rep, DefaultThresholds(), now)); !strings.Contains(got, "scheduler_stale") {
		t.Errorf("stale scheduler not reported: %s", got)
	}
	// A healthy report has no warnings.
	clean := &Report{Inventory: &Inventory{Databases: []DBStats{{Name: "gateway", Bytes: 1 << 20, PageCount: 10}}},
		Disk: Disk{TotalBytes: 100, FreeBytes: 60, FreePct: 60}}
	if ws := Judge(clean, DefaultThresholds(), now); len(ws) != 0 {
		t.Errorf("clean report warned: %s", codes(ws))
	}
}

func TestBuild_SummaryGrowthAndTasks(t *testing.T) {
	now := time.Date(2026, 3, 2, 3, 0, 0, 0, time.UTC)
	a := newTestTask("a_task", 24*time.Hour)
	r, h, _, _ := newRunner(t, a)
	_ = h.Record(context.Background(), Run{Task: "a_task", Outcome: OutcomeOK, Started: now.Add(-2 * time.Hour), Finished: now.Add(-time.Hour)})
	states, _ := h.States(context.Background())

	prev := &Inventory{Taken: now.Add(-24 * time.Hour), Databases: []DBStats{{Name: "gateway", Bytes: 1000}},
		Files: []FileFamily{{Name: "logs", Bytes: 500}}}
	cur := &Inventory{Taken: now, Databases: []DBStats{{Name: "gateway", Bytes: 3000, WALBytes: 100, Reclaimable: 50}},
		Files: []FileFamily{{Name: "logs", Bytes: 400}, {Name: "media", Bytes: 7}}}
	rep := Build(BuildInput{Now: now, Inventory: cur, Previous: prev, Runner: r, States: states,
		Thresholds: DefaultThresholds(), Disk: Disk{TotalBytes: 100, FreeBytes: 50, FreePct: 50}})

	if rep.Summary.State != SevOK || rep.Summary.TotalBytes != 3507 || rep.Summary.ReclaimableBytes != 50 || rep.Summary.LastRun == nil {
		t.Fatalf("summary = %+v", rep.Summary)
	}
	if len(rep.Growth) != 2 || rep.Growth[0].Name != "db:gateway" || rep.Growth[0].Bytes != 2100 || rep.Growth[1].Bytes != -100 {
		t.Fatalf("growth = %+v", rep.Growth)
	}
	if len(rep.Tasks) != 1 || rep.Tasks[0].Due || rep.Tasks[0].NextDue == nil {
		t.Fatalf("tasks = %+v", rep.Tasks)
	}
	// JSON shape: summary and warnings always present (warnings as []).
	b, _ := json.Marshal(rep)
	if !strings.Contains(string(b), `"warnings":[]`) || !strings.Contains(string(b), `"summary":{"state":"ok"`) {
		t.Fatalf("json = %s", b)
	}

	// A crit warning wins the headline.
	cur.Databases[0].WALBytes = 1 << 30
	rep = Build(BuildInput{Now: now, Inventory: cur, Thresholds: DefaultThresholds()})
	if rep.Summary.State != SevCrit || !strings.HasPrefix(rep.Summary.Headline, "gateway: WAL is 1.0 GiB") {
		t.Fatalf("crit summary = %+v", rep.Summary)
	}
}

func TestDecodeInventory_RoundTrip(t *testing.T) {
	inv := &Inventory{Taken: time.Unix(100, 0).UTC(), Databases: []DBStats{{Name: "gateway", Bytes: 9}}}
	run := Run{Details: encodeDetails(Result{Details: inv})}
	got, err := DecodeInventory(&run)
	if err != nil || got == nil || got.Databases[0].Bytes != 9 || !got.Taken.Equal(inv.Taken) {
		t.Fatalf("decode = %+v, %v", got, err)
	}
	if got, err := DecodeInventory(nil); got != nil || err != nil {
		t.Fatal("nil run")
	}
}

func TestStatFamily(t *testing.T) {
	dir := t.TempDir()
	logs := filepath.Join(dir, "logs")
	if err := os.MkdirAll(filepath.Join(logs, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(p string, n int, age time.Duration) {
		if err := os.WriteFile(p, make([]byte, n), 0o600); err != nil {
			t.Fatal(err)
		}
		mt := time.Now().Add(-age)
		if err := os.Chtimes(p, mt, mt); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(logs, "a.jsonl"), 10, time.Hour)
	write(filepath.Join(logs, "sub", "b.jsonl"), 20, 48*time.Hour)
	if err := os.Symlink("/etc/hostname", filepath.Join(logs, "link")); err != nil {
		t.Fatal(err)
	}
	ff := StatFamily(FamilySpec{Name: "logs", Path: logs})
	if ff.Files != 2 || ff.Bytes != 30 || ff.Error != "" || !ff.Oldest.Before(ff.Newest) {
		t.Fatalf("dir family = %+v", ff)
	}

	log := filepath.Join(dir, "cron-log.jsonl")
	write(log, 5, 0)
	write(log+".1", 7, time.Hour)
	write(log+".2", 9, 2*time.Hour)
	if ff := StatFamily(FamilySpec{Name: "cron", Path: log, Rotations: true}); ff.Files != 3 || ff.Bytes != 21 {
		t.Fatalf("rotated family = %+v", ff)
	}
	if ff := StatFamily(FamilySpec{Name: "cron", Path: log}); ff.Files != 1 || ff.Bytes != 5 {
		t.Fatalf("single file = %+v", ff)
	}
	// Rotations survive a missing live file.
	if err := os.Remove(log); err != nil {
		t.Fatal(err)
	}
	if ff := StatFamily(FamilySpec{Name: "cron", Path: log, Rotations: true}); ff.Files != 2 || ff.Error != "" {
		t.Fatalf("rotations only = %+v", ff)
	}
	if ff := StatFamily(FamilySpec{Name: "none", Path: filepath.Join(dir, "missing")}); ff.Files != 0 || ff.Error != "" {
		t.Fatalf("missing = %+v", ff)
	}
	only := StatFamily(FamilySpec{Name: "bk", Path: logs, Match: func(b string) bool { return strings.HasPrefix(b, "a.") }})
	if only.Files != 1 {
		t.Fatalf("match = %+v", only)
	}
}

func TestDBCare_MissingTargetsAreSkippedNotCreated(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "brain.db")
	opened := 0
	care := &DBCare{
		Targets: func() []DBTarget { return []DBTarget{{Name: "brain", Kind: KindBrain, Path: missing}} },
		Open:    func(string) (*sql.DB, error) { opened++; return nil, errors.New("must not open") },
	}
	for _, task := range []Task{&OptimizeTask{Care: care}, &FTSOptimizeTask{Care: care}, &IntegrityTask{Care: care}} {
		res := task.Run(context.Background(), false)
		outs := res.Details.([]DBOutcome)
		if !res.OK || len(outs) != 1 || !outs[0].Skipped {
			t.Errorf("%s: %+v", task.Spec().Name, res)
		}
	}
	if opened != 0 {
		t.Fatal("opener called for a missing file")
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatal("a missing database was created")
	}
	st := StatDB(context.Background(), DBTarget{Name: "brain", Path: missing}, nil)
	if st.Present || st.Error != "" {
		t.Fatalf("stat of missing db = %+v", st)
	}
}

func TestHumanBytes(t *testing.T) {
	for n, want := range map[int64]string{0: "0 B", 1023: "1023 B", 1536: "1.5 KiB", 5 << 20: "5.0 MiB", -2048: "-2.0 KiB", 3 << 40: "3.0 TiB"} {
		if got := HumanBytes(n); got != want {
			t.Errorf("HumanBytes(%d) = %s, want %s", n, got, want)
		}
	}
}

// M3: only an actual integrity failure is critical; a check that could not
// open a database is a plain failure (warn), and an incomplete check is a
// task warning.
func TestJudge_IntegritySeverities(t *testing.T) {
	now := time.Date(2026, 3, 1, 3, 0, 0, 0, time.UTC)
	rep := &Report{Inventory: &Inventory{}, Tasks: []TaskStatus{
		{Spec: Spec{Name: "db_integrity"}, LastRun: &Run{Outcome: OutcomeFailed, Summary: "checked 0 database(s); 1 failed: brain: unable to open"}},
		{Spec: Spec{Name: "fts_optimize"}, LastRun: &Run{Outcome: OutcomeOK, Warnings: []string{"brain: integrity check incomplete (timed out after 5m0s)"}}},
	}}
	got := codes(Judge(rep, DefaultThresholds(), now))
	if !strings.Contains(got, "task_failed/warn/db_integrity") || strings.Contains(got, "crit") || !strings.Contains(got, "task_warning/warn/fts_optimize") {
		t.Fatalf("warnings = %s", got)
	}
}

// M4: the existing CLI tasks' last success is watched whether the
// scheduler is on or not.
func TestJudge_NightlyMaintenanceNotRunning(t *testing.T) {
	now := time.Date(2026, 3, 10, 3, 0, 0, 0, time.UTC)
	legacy := func(ago time.Duration) TaskStatus {
		ts := TaskStatus{Spec: Spec{Name: "session_cleanup", Legacy: true}}
		if ago > 0 {
			r := &Run{Outcome: OutcomeOK, Trigger: TriggerCLI, Finished: now.Add(-ago)}
			ts.LastRun, ts.LastSuccess = r, r
		}
		return ts
	}
	for _, c := range []struct {
		name  string
		ago   time.Duration
		sched bool
		warn  bool
	}{
		{"never ran", 0, false, true},
		{"ran last night", 20 * time.Hour, false, false},
		{"stale, scheduler off", 4 * 24 * time.Hour, false, true},
		{"stale, scheduler on", 4 * 24 * time.Hour, true, true},
	} {
		rep := &Report{Inventory: &Inventory{}, Tasks: []TaskStatus{legacy(c.ago)}, Scheduler: SchedulerInfo{Enabled: c.sched}}
		got := strings.Contains(codes(Judge(rep, DefaultThresholds(), now)), "maintenance_not_running")
		if got != c.warn {
			t.Errorf("%s: warned = %v, want %v", c.name, got, c.warn)
		}
	}
	th := DefaultThresholds()
	th.CLIStaleDays = 0
	rep := &Report{Inventory: &Inventory{}, Tasks: []TaskStatus{legacy(0)}}
	if strings.Contains(codes(Judge(rep, th, now)), "maintenance_not_running") {
		t.Error("cli_stale_days 0 still warns")
	}
}

// Low: the run history never keeps a member id; members' databases are
// one folded entry, and growth compares the folded forms.
func TestInventory_ForHistoryFoldsMembers(t *testing.T) {
	inv := &Inventory{Databases: []DBStats{
		{Name: "gateway", Kind: KindGateway, Bytes: 10},
		{Name: "member_brain:m_alpha", Kind: KindMemberBrain, Member: "m_alpha", Path: "/d/members/m_alpha/brain.db", Bytes: 5, Present: true,
			Tables: []TableCount{{Name: "brain_ltm", Rows: 3}}},
		{Name: "member_brain:m_beta", Kind: KindMemberBrain, Member: "m_beta", Bytes: 7, Present: true},
	}}
	h := inv.ForHistory()
	b, _ := json.Marshal(h)
	if strings.Contains(string(b), "m_alpha") || strings.Contains(string(b), "m_beta") || strings.Contains(string(b), "brain_ltm") {
		t.Fatalf("history inventory carries member detail: %s", b)
	}
	if len(h.Databases) != 2 || h.Databases[1].Name != MemberBrainsName || h.Databases[1].Bytes != 12 {
		t.Fatalf("folded = %+v", h.Databases)
	}
	if len(inv.Databases) != 3 {
		t.Fatal("ForHistory changed the live inventory")
	}
	prev := &Inventory{Databases: []DBStats{{Name: MemberBrainsName, Kind: KindMemberBrain, Bytes: 2}}}
	rep := Build(BuildInput{Now: time.Now(), Inventory: inv, Previous: prev, Thresholds: DefaultThresholds()})
	if len(rep.Growth) != 1 || rep.Growth[0].Name != "db:"+MemberBrainsName || rep.Growth[0].Bytes != 10 {
		t.Fatalf("growth = %+v", rep.Growth)
	}
}

// Item 1: members' databases never appear by id in a DB task's result: one
// folded outcome, errors and warnings named member_brains#n with the path
// and id scrubbed.
func TestDBCare_MemberTargetsFolded(t *testing.T) {
	dir := t.TempDir()
	present := filepath.Join(dir, "members", "m_beta", "brain.db")
	if err := os.MkdirAll(filepath.Dir(present), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(present, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	care := &DBCare{
		Targets: func() []DBTarget {
			return []DBTarget{
				{Name: "gateway", Kind: KindGateway, Path: filepath.Join(dir, "missing-gateway.db")},
				{Name: "member_brain:m_alpha", Kind: KindMemberBrain, Member: "m_alpha", Path: filepath.Join(dir, "members", "m_alpha", "brain.db")},
				{Name: "member_brain:m_beta", Kind: KindMemberBrain, Member: "m_beta", Path: present},
			}
		},
		Open: func(path string) (*sql.DB, error) { return nil, errors.New("open " + path + ": refused for m_beta") },
	}
	for _, task := range []Task{&OptimizeTask{Care: care}, &FTSOptimizeTask{Care: care}, &IntegrityTask{Care: care}} {
		res := task.Run(context.Background(), false)
		b, _ := json.Marshal(struct {
			R Result
			S string
		}{res, res.Summary})
		for _, id := range []string{"m_alpha", "m_beta", dir} {
			if strings.Contains(string(b), id) {
				t.Fatalf("%s result names %q: %s", task.Spec().Name, id, b)
			}
		}
		outs := res.Details.([]DBOutcome)
		if len(outs) != 2 || outs[1].Target != MemberBrainsName || !strings.Contains(outs[1].Detail, "2 member database(s): 0 ok, 1 not present, 1 failed") {
			t.Fatalf("%s outcomes = %+v", task.Spec().Name, outs)
		}
		if !strings.Contains(res.Summary, "member_brains#2: open <member database>") {
			t.Fatalf("%s summary = %s", task.Spec().Name, res.Summary)
		}
	}
}

func TestIsCorrupt(t *testing.T) {
	for msg, want := range map[string]bool{
		"database disk image is malformed (11)": true,
		"file is not a database (26)":           true,
		"SQLITE_CORRUPT":                        true,
		"unable to open database file (14)":     false,
		"database is locked (5) (SQLITE_BUSY)":  false,
		"context deadline exceeded":             false,
		"open /x/brain.db: permission denied":   false,
	} {
		if got := IsCorrupt(errors.New(msg)); got != want {
			t.Errorf("IsCorrupt(%q) = %v", msg, got)
		}
	}
}

// Item 3: SQLite refusing a file as damaged when it is opened is a failed
// integrity check (critical); any other open error is not.
func TestIntegrity_OpenErrorsClassified(t *testing.T) {
	path := filepath.Join(t.TempDir(), "brain.db")
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for msg, damaged := range map[string]bool{
		"file is not a database (26)":           true,
		"database disk image is malformed (11)": true,
		"unable to open database file (14)":     false,
	} {
		care := &DBCare{
			Targets: func() []DBTarget { return []DBTarget{{Name: "brain", Path: path}} },
			Open:    func(string) (*sql.DB, error) { return nil, errors.New(msg) },
		}
		res := (&IntegrityTask{Care: care}).Run(context.Background(), false)
		if res.OK || strings.Contains(res.Summary, IntegrityFailedMark) != damaged {
			t.Errorf("%q: %+v", msg, res)
		}
	}
}
