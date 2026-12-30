package top

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"conduit/internal/activity"
)

// fakeProc writes a /proc tree. ticks are CPU hundredths.
type fakeProc struct {
	t    *testing.T
	root string
}

func (f fakeProc) write(rel, text string) {
	f.t.Helper()
	p := filepath.Join(f.root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f fakeProc) proc(pid, ppid int, comm, cmdline string, ticks, start, pages int) {
	f.write(fmt.Sprintf("%d/stat", pid), fmt.Sprintf("%d (%s) S %d 0 0 0 0 0 0 0 0 0 %d 0 0 0 20 0 7 0 %d 0 %d 0 0", pid, comm, ppid, ticks, start, pages))
	f.write(fmt.Sprintf("%d/cmdline", pid), strings.ReplaceAll(cmdline, " ", "\x00"))
	f.write(fmt.Sprintf("%d/fd/0", pid), "")
}

func (f fakeProc) cpu(user, idle int) {
	f.write("stat", fmt.Sprintf("cpu  %d 0 0 %d 0 0 0 0 0 0\n", user, idle))
}

func TestCollectorReadsProcesses(t *testing.T) {
	f := fakeProc{t, t.TempDir()}
	self := os.Getpid()
	f.write("uptime", "1000.0 900.0")
	f.cpu(100, 900)
	f.proc(self, 1, "conduit", "/opt/conduit server", 1000, 100, 50)
	f.write(fmt.Sprintf("%d/limits", self), "Limit  Soft Hard Units\nMax open files            1024                 4096                 files\n")
	f.proc(900001, self, "bash (x) y", "bash -c make TOKEN=secret", 10, 99000, 5)
	f.proc(900002, 900001, "cc1", "", 0, 99500, 3)
	f.proc(900003, 1, "other", "not ours", 0, 0, 1)

	now := time.Unix(1_800_000_000, 0)
	c := New(Options{ProcRoot: f.root, Now: func() time.Time { return now }, DiskPath: t.TempDir(), Tracker: activity.New(nil),
		Redact: func(s string) string { return strings.ReplaceAll(s, "secret", "***") }})
	c.Snapshot()
	now = now.Add(2 * time.Second)
	f.cpu(150, 1050) // 50 busy of 200
	f.proc(self, 1, "conduit", "/opt/conduit server", 1100, 100, 60)
	f.proc(900001, self, "bash (x) y", "bash -c make TOKEN=secret", 110, 99000, 5)
	s := c.Snapshot()

	if len(s.Procs) != 3 {
		t.Fatalf("processes: %+v", s.Procs)
	}
	gw, sh, cc := s.Procs[0], s.Procs[1], s.Procs[2]
	if gw.PID != self || gw.Owner != "gateway" || gw.Command != "/opt/conduit server" || gw.CPUPercent != 50 {
		t.Errorf("gateway: %+v", gw)
	}
	if sh.Command != "bash -c make TOKEN=***" || sh.CPUPercent != 50 || sh.Depth != 1 || sh.Age != 10 {
		t.Errorf("shell: %+v", sh)
	}
	if cc.Command != "[cc1]" || cc.Depth != 2 {
		t.Errorf("grandchild: %+v", cc)
	}
	page := uint64(os.Getpagesize())
	p := s.Process
	if p.RSSBytes != 60*page || p.CPUPercent != 50 || p.Children != 2 || p.ChildRSSBytes != 8*page || p.OpenFilesAllowed != 1024 || p.PeakRSSBytes != 60*page {
		t.Errorf("process: %+v", p)
	}
	if s.Host.CPUPercent != 25 && s.Host.Supported {
		t.Errorf("host CPU %v, want 25", s.Host.CPUPercent)
	}
}

func TestDecorateTurns(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	s := Snapshot{
		Turns: []Turn{
			{ID: "a", Session: "s1", Name: "Alpha", StartedAt: now.Add(-3 * time.Second)},
			{ID: "b", Session: "s2", Stats: activity.TurnStats{ToolsActive: []activity.ToolView{{Name: "Bash"}}}},
			{ID: "c", Session: "s3", State: StateQueued},
			{ID: "d", Session: "s4", Name: "(member)", Private: true},
		},
		Finished: []Turn{{Session: "s1", Name: "Old name"}, {Session: "s9", Name: "Gone"}},
	}
	names := decorateTurns(&s, []activity.CallView{{TurnID: "a", Provider: "acme", Model: "m", Stage: activity.StageWriting}}, now)
	for i, want := range []string{StateWriting, StateTool, StateQueued, StateBusy} {
		if s.Turns[i].State != want {
			t.Errorf("turn %d is %s, want %s", i, s.Turns[i].State, want)
		}
	}
	if s.Turns[0].Seconds != 3 || s.Turns[0].Stats.Model != "m" || s.Turns[0].Call == nil || s.Turns[1].Tool != "Bash" {
		t.Errorf("turns: %+v", s.Turns[:2])
	}
	if names["s1"].name != "Alpha" || names["s9"].name != "Gone" || !names["s4"].private {
		t.Errorf("names: %+v", names)
	}
}

func TestParseStat(t *testing.T) {
	for _, bad := range []string{"", "12", "x (y) S 1", "12 (y S 1 2 3", ") 1 ("} {
		if _, ok := parseStat(bad, 1); ok {
			t.Errorf("%q parsed", bad)
		}
	}
}

// The real /proc: whatever the machine, a snapshot has this process and is
// quick enough to take every second.
func TestSnapshotOfThisProcess(t *testing.T) {
	if _, err := os.Stat("/proc/" + strconv.Itoa(os.Getpid()) + "/stat"); err != nil {
		t.Skip("no /proc")
	}
	c := New(Options{DiskPath: t.TempDir()})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); c.Run(ctx) }()
	s := c.Snapshot()
	cancel()
	<-done
	if len(s.Procs) == 0 || s.Process.RSSBytes == 0 || s.Process.HeapBytes == 0 || s.Process.Goroutines == 0 || s.Host.MemTotalBytes == 0 {
		t.Fatalf("snapshot: %+v %+v", s.Process, s.Host)
	}
}

func BenchmarkSnapshot(b *testing.B) {
	c := New(Options{DiskPath: b.TempDir()})
	b.ReportAllocs()
	for b.Loop() {
		c.procsAt = time.Time{}
		c.Snapshot()
	}
}
