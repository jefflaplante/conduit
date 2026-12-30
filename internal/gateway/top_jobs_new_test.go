package gateway

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"conduit/internal/scheduler"
	"conduit/internal/top"
)

func TestTopJobCreate(t *testing.T) {
	gw, _, do := newTopJobsGateway(t)
	if err := gw.scheduler.AddJob(&scheduler.Job{ID: "job-t", Name: "Job T", Schedule: "0 8 * * *", Command: "x", Target: "123456789", Type: scheduler.JobTypeGo, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	status, blank, body := do(top.JobRequest{Action: top.JobNew, ID: "0a1b2c3d"})
	if status != 200 || blank.Target != "123456789" || blank.Kind != top.JobPrompt {
		t.Fatalf("new: %d %s", status, body)
	}
	req := top.JobRequest{Action: top.JobCreate, ID: "0a1b2c3d", Name: text(" Job N "), Schedule: text("weekdays 7:30"), Model: text(""), Target: text("123456789"), Prompt: text("Say hello.")}
	status, j, body := do(req)
	if status != 200 || j.Name != "Job N" || j.When != "weekdays 7:30" || j.Next == nil || !j.Enabled || j.Once || j.Rev == "" {
		t.Fatalf("create: %d %s", status, body)
	}
	jobs := len(gw.scheduler.(jobEditor).States())
	if status, _, body = do(req); status != 200 || len(gw.scheduler.(jobEditor).States()) != jobs {
		t.Errorf("asked again: %d %s", status, body)
	}
	req.Prompt = text("Something else.")
	if status, _, body = do(req); status != 422 && status != 400 {
		t.Errorf("same id, other job: %d %s", status, body)
	}
	once := req
	once.ID, once.Schedule = "0a1b2c3e", text("in 20 min")
	if status, j, body = do(once); status != 200 || !j.Once {
		t.Errorf("once: %d %s", status, body)
	}

	for name, change := range map[string]func(*top.JobRequest){
		"id":            func(r *top.JobRequest) { r.ID = "../x" },
		"a name":        func(r *top.JobRequest) { r.Name = text(" ") },
		"a prompt":      func(r *top.JobRequest) { r.Prompt = nil },
		"control":       func(r *top.JobRequest) { r.Name = text("a\nb") },
		"known chats":   func(r *top.JobRequest) { r.Target = text("987654321") },
		"120":           func(r *top.JobRequest) { r.Name = text(strings.Repeat("n", 121)) },
		"write it like": func(r *top.JobRequest) { r.Schedule = text("whenever") },
		"never comes":   func(r *top.JobRequest) { r.Schedule = text("0 0 31 2 *") },
		"no model":      func(r *top.JobRequest) { r.Model = text("nobody/none") },
	} {
		r := top.JobRequest{Action: top.JobCreate, ID: "ffffffff", Name: text("Job X"), Schedule: text("daily 7:30"), Prompt: text("x")}
		change(&r)
		before := len(gw.scheduler.(jobEditor).States())
		status, _, body := do(r)
		if status == 200 || len(gw.scheduler.(jobEditor).States()) != before {
			t.Errorf("%s: made", name)
		}
		if name != "no model" && !strings.Contains(body, name) {
			t.Errorf("%s: %s", name, body)
		}
	}
}

// fakeCrontab puts a stand-in crontab command first on PATH and gives the
// file it keeps.
func fakeCrontab(t *testing.T) string {
	t.Helper()
	bin, store := t.TempDir(), filepath.Join(t.TempDir(), "tab")
	script := "#!/bin/sh\ncase \"$1\" in\n-l) cat " + store + " ;;\n-) cat > " + store + " ;;\nesac\n"
	for path, text := range map[string]string{filepath.Join(bin, "crontab"): script, store: "15 3 * * * /usr/bin/true\n"} {
		if err := os.WriteFile(path, []byte(text), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return store
}

func TestTopJobCreateCronScript(t *testing.T) {
	store := fakeCrontab(t)
	tab := func() string { b, _ := os.ReadFile(store); return string(b) }
	_, _, do := newTopJobsGateway(t)
	was := tab()
	req := func() top.JobRequest {
		return top.JobRequest{Action: top.JobCreate, Kind: top.JobShell, ID: "0a1b2c3d", Name: text("Copy"), Schedule: text("daily 3:30"), Model: text(""), Target: text(""), Prompt: text("/opt/acme/copy --all")}
	}
	for want, change := range map[string]func(*top.JobRequest){
		"one line":           func(r *top.JobRequest) { r.Prompt = text("true\n* * * * * payload") },
		"a command":          func(r *top.JobRequest) { r.Prompt = text(" ") },
		"no model":           func(r *top.JobRequest) { r.Model = text("haiku") },
		"no chat":            func(r *top.JobRequest) { r.Target = text("123456789") },
		"run something once": func(r *top.JobRequest) { r.Schedule = text("tomorrow 9:00") },
		"no seconds":         func(r *top.JobRequest) { r.Schedule = text("30 0 3 * * *") },
		"a script":           func(r *top.JobRequest) { r.Prompt = text(strings.Repeat("x", 1200)) },
		"or a shell":         func(r *top.JobRequest) { r.Kind = "root" },
	} {
		r := req()
		change(&r)
		if status, _, body := do(r); status == 200 || !strings.Contains(body, want) || tab() != was {
			t.Errorf("%s: %d %s\n%s", want, status, body, tab())
		}
	}
	for range 2 { // the second asks again
		status, j, body := do(req())
		if status != 200 || j.Kind != top.JobShell || j.UsesModel || j.When != "daily 3:30" || j.Next == nil {
			t.Fatalf("%d %s", status, body)
		}
		if got := tab(); got != was+"30 3 * * * /opt/acme/copy --all # CONDUIT-MANAGED CONDUIT-JOB-ID:0a1b2c3d\n" {
			t.Errorf("crontab:\n%s", got)
		}
	}
	if status, _, body := do(top.JobRequest{Action: top.JobRemove, ID: "0a1b2c3d"}); status != 200 || tab() != was {
		t.Errorf("remove: %d %s\n%s", status, body, tab())
	}
	t.Setenv("PATH", t.TempDir())
	if status, _, body := do(top.JobRequest{Action: top.JobCheck, Kind: top.JobShell, Schedule: text("daily 3:30")}); status == 200 || !strings.Contains(body, "no crontab command") {
		t.Errorf("without crontab: %d %s", status, body)
	}
}

func TestTopJobCheckChangesNothing(t *testing.T) {
	gw, _, do := newTopJobsGateway(t)
	before := gw.scheduler.(jobEditor).States()
	for _, c := range []struct {
		id, in, sched string
		day           int
		once          bool
	}{
		{"", "every 15 min", "*/15 * * * *", 96, false},
		{"", "* * * * * *", "", top.MaxPerDay, false},
		{"", "tomorrow 9:00", "", -1, true},
		{"job-a", "daily 9:00", "0 9 * * *", 1, false},
	} {
		status, j, body := do(top.JobRequest{Action: top.JobCheck, ID: c.id, Schedule: text(c.in)})
		if status != 200 || j.Once != c.once || c.sched != "" && j.Schedule != c.sched || c.day >= 0 && j.PerDay != c.day {
			t.Errorf("%q: %d %s", c.in, status, body)
		}
		if want := 5; c.once && len(j.Upcoming) != 1 || !c.once && len(j.Upcoming) != want {
			t.Errorf("%q: %v", c.in, j.Upcoming)
		}
	}
	if status, _, _ := do(top.JobRequest{Action: top.JobCheck, ID: "job-a", Schedule: text("nonsense")}); status == 200 {
		t.Error("nonsense is fine")
	}
	was := map[string]string{}
	for _, s := range before {
		was[s.ID] = s.Schedule
	}
	for _, s := range gw.scheduler.(jobEditor).States() {
		if s.Schedule != was[s.ID] || len(was) != len(before) {
			t.Errorf("%s changed", s.ID)
		}
	}
}
