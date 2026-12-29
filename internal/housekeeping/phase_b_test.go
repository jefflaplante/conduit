package housekeeping

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Only the destructive tasks that deleted before the registry existed may
// default to policy "on".
func TestValidate_InheritedDestructive(t *testing.T) {
	if got := strings.Join(InheritedDestructive, ","); got != "media_sweep,surface_sessions_prune,rem_cycle" {
		t.Fatalf("InheritedDestructive = %s: changing it changes what an untouched install deletes", got)
	}
	if got := strings.Join(OwnRetention, ","); got != "camera_detections_retention" {
		t.Fatalf("OwnRetention = %s: a task belongs there only when the limit it keeps came with its store", got)
	}
	for _, name := range append(OwnRetention, InheritedDestructive...) {
		if err := Validate(Spec{Name: name, Description: "d", Destructive: true, DryRun: true, Policy: PolicyOn}); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := Validate(Spec{Name: "tokens_prune", Description: "d", Destructive: true, DryRun: true, Policy: PolicyOn}); err == nil {
		t.Error("a new destructive task defaulted to on")
	}
	if err := Validate(Spec{Name: "x_task", Description: "d", Policy: PolicyOn, Host: "elsewhere"}); err == nil {
		t.Error("unknown host accepted")
	}
}

// Host-bound tasks: due runs skip another host's tasks, naming one fails.
func TestRunner_HostRouting(t *testing.T) {
	g, c := newTestTask("g_task", time.Hour), newTestTask("c_task", time.Hour)
	g.spec.Host, c.spec.Host = HostGateway, HostCLI
	any := newTestTask("any_task", time.Hour)
	r, _, _, _ := newRunner(t, g, c, any)
	rep, err := r.Run(context.Background(), Request{Trigger: TriggerCLI, Host: HostCLI})
	if err != nil || len(rep.Runs) != 2 || g.count() != 0 {
		t.Fatalf("cli due run: %+v, %v", rep, err)
	}
	if _, err := r.Run(context.Background(), Request{Trigger: TriggerCLI, Host: HostCLI, Tasks: []string{"g_task"}}); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "gateway") {
		t.Fatalf("naming a gateway task in the CLI: %v", err)
	}
	if _, err := r.Run(context.Background(), Request{Trigger: TriggerScheduler, Host: HostGateway, Tasks: []string{"g_task"}}); err != nil || g.count() != 1 {
		t.Fatalf("gateway running its task: %v", err)
	}
}

// An owner command may apply a destructive task whatever its policy, never
// from the tool shell.
func TestRunner_OwnerCommand(t *testing.T) {
	d := newTestTask("tokens_prune", time.Hour)
	d.spec.Destructive, d.spec.Policy = true, PolicyReport
	r, _, _, _ := newRunner(t, d)
	ctx := context.Background()
	if _, err := r.Run(ctx, Request{Trigger: TriggerCLI, Tasks: []string{"tokens_prune"}, Apply: true, OwnerCommand: true}); err != nil || d.dry[0] {
		t.Fatalf("owner command: dry=%v, %v", d.dry, err)
	}
	if _, err := r.Run(ctx, Request{Trigger: TriggerCLI, Tasks: []string{"tokens_prune"}, Apply: true, OwnerCommand: true, ToolShell: true}); !errors.Is(err, ErrRefused) {
		t.Fatalf("owner command from the tool shell: %v", err)
	}
	if _, err := r.Run(ctx, Request{Trigger: TriggerCLI, Tasks: []string{"tokens_prune"}, OwnerCommand: true}); err != nil || !d.dry[1] {
		t.Fatalf("owner command without --yes/--apply must be a dry run: dry=%v, %v", d.dry, err)
	}
}

// Deletions go to the audit by id (split into bounded lines), the history
// keeps counts only, and a dry run deletes (and audits) nothing.
func TestRunner_DeletionAudit(t *testing.T) {
	d := newTestTask("media_sweep", time.Hour)
	d.spec.Destructive = true
	ids := make([]string, maxIDsPerLine+5)
	for i := range ids {
		ids[i] = "id" + strings.Repeat("a", 3)
	}
	d.fn = func(context.Context) Result {
		return Result{OK: true, Summary: "swept", Deleted: []Deletion{{Kind: "media", IDs: ids}}}
	}
	r, h, _, _ := newRunner(t, d)
	logs := t.TempDir()
	r.Audit = NewDeletionLog(logs)
	if _, err := r.Run(context.Background(), Request{Trigger: TriggerScheduler}); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(filepath.Join(logs, DeletionLogFile))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var recs []DeletionRecord
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		var rec DeletionRecord
		if err := json.Unmarshal(sc.Bytes(), &rec); err != nil {
			t.Fatal(err)
		}
		recs = append(recs, rec)
	}
	if len(recs) != 2 || recs[0].Count != maxIDsPerLine || recs[1].Count != 5 || recs[0].Task != "media_sweep" || recs[0].Kind != "media" {
		t.Fatalf("audit = %d lines: %+v", len(recs), recs[0].Count)
	}
	runs := h.all()
	if len(runs) != 1 || runs[0].Removed != len(ids) || strings.Contains(string(runs[0].Details), "idaaa") {
		t.Fatalf("history = %+v", runs)
	}
	// Dry: nothing audited.
	r2, _, _, _ := newRunner(t, d)
	logs2 := t.TempDir()
	r2.Audit = NewDeletionLog(logs2)
	if _, err := r2.Run(context.Background(), Request{Trigger: TriggerCLI, DryRun: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(logs2, DeletionLogFile)); !os.IsNotExist(err) {
		t.Fatal("a dry run wrote the deletion audit")
	}
}

// Manual tasks never run in a due run; Only limits a due run.
func TestRunner_ManualAndOnly(t *testing.T) {
	m, a, b := newTestTask("rem_cycle", time.Hour), newTestTask("a_task", time.Hour), newTestTask("b_task", time.Hour)
	m.spec.Manual = true
	r, _, _, _ := newRunner(t, m, a, b)
	ctx := context.Background()
	rep, err := r.Run(ctx, Request{Trigger: TriggerScheduler, Only: []string{"b_task", "rem_cycle"}})
	if err != nil || len(rep.Runs) != 1 || b.count() != 1 || a.count() != 0 || m.count() != 0 {
		t.Fatalf("only: %+v, %v", rep, err)
	}
	if _, err := r.Run(ctx, Request{Trigger: TriggerScheduler}); err != nil || m.count() != 0 || a.count() != 1 {
		t.Fatalf("due run ran a manual task (%d) or skipped a due one (%d): %v", m.count(), a.count(), err)
	}
	if _, err := r.Run(ctx, Request{Trigger: TriggerScheduler, Tasks: []string{"rem_cycle"}}); err != nil || m.count() != 1 {
		t.Fatalf("named manual task: %v", err)
	}
}

// A named request with a lease wait waits for this process's running
// run instead of failing ErrBusy; without a wait it still fails at once.
func TestRunner_NamedRequestWaitsForBusyRunner(t *testing.T) {
	slow, rem := newTestTask("slow_task", time.Hour), newTestTask("rem_cycle", time.Hour)
	rem.spec.Manual = true
	slow.block = make(chan struct{})
	r, _, _, _ := newRunner(t, slow, rem)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = r.Run(context.Background(), Request{Trigger: TriggerScheduler, Only: []string{"slow_task"}})
	}()
	for slow.count() == 0 {
		time.Sleep(time.Millisecond)
	}
	if _, err := r.Run(context.Background(), Request{Trigger: TriggerScheduler, Tasks: []string{"rem_cycle"}}); !errors.Is(err, ErrBusy) {
		t.Fatalf("no wait: %v", err)
	}
	if _, err := r.Run(context.Background(), Request{Trigger: TriggerScheduler, Tasks: []string{"rem_cycle"}, LeaseWait: 30 * time.Millisecond}); !errors.Is(err, ErrBusy) {
		t.Fatalf("short wait: %v", err)
	}
	go func() { time.Sleep(50 * time.Millisecond); close(slow.block) }()
	if _, err := r.Run(context.Background(), Request{Trigger: TriggerScheduler, Tasks: []string{"rem_cycle"}, LeaseWait: 5 * time.Second}); err != nil || rem.count() != 1 {
		t.Fatalf("waited run: %v (ran %d)", err, rem.count())
	}
	<-done
}

// An own-budget task runs after the shared run budget is spent; the
// tasks that share the budget are not run.
func TestRunner_OwnBudget(t *testing.T) {
	slow, after, own := newTestTask("slow_task", time.Hour), newTestTask("after_task", time.Hour), newTestTask("own_task", time.Hour)
	slow.fn = func(ctx context.Context) Result {
		<-ctx.Done()
		return Result{OK: true, Summary: "slow"}
	}
	own.spec.OwnBudget = true
	var ownCtxErr error
	own.fn = func(ctx context.Context) Result {
		ownCtxErr = ctx.Err()
		return Result{OK: true, Summary: "own"}
	}
	r, _, _, _ := newRunner(t, slow, after, own)
	r.Budget = 30 * time.Millisecond
	rep, err := r.Run(context.Background(), Request{Trigger: TriggerCLI})
	if err != nil {
		t.Fatal(err)
	}
	if own.count() != 1 || ownCtxErr != nil || after.count() != 0 {
		t.Fatalf("own ran %d (ctx %v), after ran %d", own.count(), ownCtxErr, after.count())
	}
	if rep.Stopped != "run budget exhausted" || strings.Join(rep.NotRun, ",") != "after_task" {
		t.Fatalf("stopped %q, not run %v", rep.Stopped, rep.NotRun)
	}
}

func TestJudgeBackupRuns(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	spec := Spec{Name: "backup_create", Every: 24 * time.Hour, Policy: PolicyOn}
	if w := judgeBackupRuns([]TaskStatus{{Spec: spec}}, now); len(w) != 1 || w[0].Code != "backup_not_running" {
		t.Fatalf("never ran: %v", w)
	}
	ok := &Run{Finished: now.Add(-30 * time.Hour)}
	if w := judgeBackupRuns([]TaskStatus{{Spec: spec, LastSuccess: ok}}, now); len(w) != 0 {
		t.Fatalf("fresh: %v", w)
	}
	if w := judgeBackupRuns([]TaskStatus{{Spec: spec, LastSuccess: ok, FailStreak: 3}}, now); len(w) != 1 {
		t.Fatalf("streak: %v", w)
	}
	old := &Run{Finished: now.Add(-50 * time.Hour)}
	if w := judgeBackupRuns([]TaskStatus{{Spec: spec, LastSuccess: old}}, now); len(w) != 1 {
		t.Fatalf("old: %v", w)
	}
	spec.Policy = PolicyOff
	if w := judgeBackupRuns([]TaskStatus{{Spec: spec}}, now); len(w) != 0 {
		t.Fatalf("off: %v", w)
	}
}
