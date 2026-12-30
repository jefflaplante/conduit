package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"conduit/internal/housekeeping"
	"conduit/internal/scheduler"
	"conduit/internal/surface"
	"conduit/internal/top"
)

func newTopJobsGateway(t *testing.T) (*Gateway, *turnProvider, func(top.JobRequest) (int, top.Job, string)) {
	t.Helper()
	gw, p, s, _ := newCronDrainGateway(t)
	for _, j := range []*scheduler.Job{
		{ID: "job-a", Name: "Job A", Schedule: "0 7 * * *", Command: strings.Repeat("Collect the news.\n", 40), Type: scheduler.JobTypeGo, Enabled: true},
		{ID: agentHeartbeatJobID, Name: "Heartbeat", Schedule: "*/5 * * * *", Command: "beat", Type: scheduler.JobTypeGo, Enabled: true},
	} {
		if err := s.AddJob(j); err != nil {
			t.Fatal(err)
		}
	}
	hub := surface.NewHub(surface.NewStore(surface.DefaultLimits(), 0))
	hub.SetRefreshScheduler(homeRefresher{g: gw})
	gw.surface = hub
	path := filepath.Join(controlDir(t), "conduit.pid"+ControlSocketSuffix)
	gw.SetControlSocket(path)
	gw.startControlSocket()
	t.Cleanup(func() { gw.stopControlSocket(context.Background()) })
	return gw, p, func(r top.JobRequest) (int, top.Job, string) {
		raw, _ := json.Marshal(ControlRequest{Op: ControlOpTopJob, Job: &r})
		a := controlAsk(t, path, string(raw))
		var j top.Job
		_ = json.Unmarshal(a.Body, &j)
		return a.Status, j, string(a.Body)
	}
}

func text(s string) *string { return &s }

func TestTopJobChanges(t *testing.T) {
	gw, _, do := newTopJobsGateway(t)
	var in top.Snapshot
	gw.fillTop(&in)
	var a top.Job
	for _, j := range in.Jobs {
		if j.ID == "job-a" {
			a = j
		}
	}
	if len(in.Jobs) != 3 || a.When != "daily 7:00" || !a.Clipped || len(a.Prompt) > topPromptStart || a.Next == nil {
		t.Fatalf("%+v", a)
	}
	st, full, _ := do(top.JobRequest{ID: "job-a", Action: top.JobGet})
	if st != http.StatusOK || full.Clipped || strings.Count(full.Prompt, "\n") < 39 || full.Rev != a.Rev {
		t.Fatalf("get: %d %+v", st, full)
	}

	st, j, body := do(top.JobRequest{ID: "job-a", Action: top.JobSet, Rev: a.Rev, Schedule: text("every 15 min"), Name: text("Job B")})
	if st != http.StatusOK || j.When != "every 15 min" || j.Name != "Job B" || j.Prompt != full.Prompt {
		t.Fatalf("set: %d %s", st, body)
	}
	if st, _, _ := do(top.JobRequest{ID: "job-a", Action: top.JobPause, Rev: a.Rev}); st != http.StatusConflict {
		t.Errorf("an old rev was accepted: %d", st)
	}
	if _, j, _ = do(top.JobRequest{ID: "job-a", Action: top.JobPause, Rev: j.Rev}); j.Enabled || j.Next != nil || j.Name != "Job B" {
		t.Errorf("pause: %+v", j)
	}
	if _, j, _ = do(top.JobRequest{ID: "job-a", Action: top.JobResume}); !j.Enabled || j.Next == nil {
		t.Errorf("resume: %+v", j)
	}

	for what, r := range map[string]top.JobRequest{
		"a schedule nobody can read": {ID: "job-a", Action: top.JobSet, Schedule: text("now and then")},
		"no prompt":                  {ID: "job-a", Action: top.JobSet, Prompt: text(" ")},
		"too long a prompt":          {ID: "job-a", Action: top.JobSet, Prompt: text(strings.Repeat("x", topMaxPrompt+1))},
		"a fixed prompt":             {ID: agentHeartbeatJobID, Action: top.JobSet, Prompt: text("other")},
	} {
		if st, _, body := do(r); st != http.StatusUnprocessableEntity || !strings.Contains(body, `"error"`) {
			t.Errorf("%s: %d %s", what, st, body)
		}
	}
	if st, _, _ := do(top.JobRequest{ID: "job-a", Action: "burn"}); st != http.StatusBadRequest {
		t.Errorf("unknown action: %d", st)
	}
	if st, _, _ := do(top.JobRequest{ID: "job-a", Action: top.JobRemove}); st != http.StatusOK {
		t.Errorf("remove: %d", st)
	}
	if st, _, _ := do(top.JobRequest{ID: "job-a", Action: top.JobRemove}); st != http.StatusGone {
		t.Errorf("removed twice: %d", st)
	}
}

// Stop ends the run and keeps the job; it is no failure.
func TestTopJobRunAndStop(t *testing.T) {
	_, p, do := newTopJobsGateway(t)
	p.hold(1)
	if st, _, body := do(top.JobRequest{ID: "job-a", Action: top.JobStop}); st != http.StatusConflict {
		t.Fatalf("stopped what does not run: %d %s", st, body)
	}
	if st, j, body := do(top.JobRequest{ID: "job-a", Action: top.JobRun}); st != http.StatusOK || !j.Running {
		t.Fatalf("run: %d %s", st, body)
	}
	waitEntered(t, p, 1)
	if st, _, body := do(top.JobRequest{ID: "job-a", Action: top.JobStop}); st != http.StatusOK {
		t.Fatalf("stop: %d %s", st, body)
	}
	var j top.Job
	waitForCond(t, "the run to end", func() bool {
		_, j, _ = do(top.JobRequest{ID: "job-a", Action: top.JobGet})
		return !j.Running
	})
	if j.Failures != 0 || !j.Enabled || j.Runs != 1 {
		t.Errorf("%+v", j)
	}
}

func TestTopJobModel(t *testing.T) {
	gw, _, do := newTopJobsGateway(t)
	cfg := *gw.config
	cfg.AI.ModelAliases = map[string]string{"fast": "testprov/small", "lost": "nowhere/x"}
	gw.config = &cfg
	st, j, body := do(top.JobRequest{ID: "job-a", Action: top.JobSet, Model: text("fast")})
	if st != http.StatusOK || j.Model != "fast" {
		t.Fatalf("alias: %d %s", st, body)
	}
	if st, _, body := do(top.JobRequest{ID: "job-a", Action: top.JobSet, Model: text("no-such-model-anywhere")}); st != http.StatusUnprocessableEntity {
		t.Errorf("a model without a provider: %d %s", st, body)
	}
	if st, j, _ = do(top.JobRequest{ID: "job-a", Action: top.JobSet, Model: text("")}); st != http.StatusOK || j.Model != "" {
		t.Errorf("back to the default: %d %+v", st, j)
	}
	if got := gw.topJobModels(); len(got) == 0 || strings.Contains(strings.Join(got, " "), "lost") {
		t.Errorf("models: %v", got)
	}
}

// A tile's job and the tile say the same, and the owner's model and pause
// outlive a change of the tile.
func TestTopJobOfATile(t *testing.T) {
	gw, _, do := newTopJobsGateway(t)
	root := surface.Node{"type": "text", "value": "sunny"}
	put := func(every string) {
		if _, err := gw.surface.ApplyHome(&surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{ID: "weather", Title: "Weather", Root: root,
			Refresh: &surface.Refresh{Every: every, Instructions: "look outside"}}}); err != nil {
			t.Fatal(err)
		}
	}
	put("30m")
	id := homeRefreshJobPrefix + "weather"
	st, j, body := do(top.JobRequest{ID: id, Action: top.JobSet, Schedule: text("mon,thu 18:00"), Model: text("testprov/small")})
	if st != http.StatusOK || j.When != "mon,thu 18:00" || j.Model != "testprov/small" {
		t.Fatalf("set: %d %s", st, body)
	}
	if w, _ := gw.surface.HomeWidget("weather"); !strings.HasPrefix(w.Refresh.Every, "0 18 * * ") || w.Refresh.Instructions == "" || w.Root == nil {
		t.Errorf("tile: %+v", w)
	}
	do(top.JobRequest{ID: id, Action: top.JobPause})
	put("1h")
	if _, j, _ = do(top.JobRequest{ID: id, Action: top.JobGet}); j.Enabled || j.Model != "testprov/small" || !strings.Contains(j.When, "hourly") {
		t.Errorf("after the tile changed: %+v", j)
	}
	if st, _, body := do(top.JobRequest{ID: id, Action: top.JobRemove}); st != http.StatusOK {
		t.Fatalf("remove: %d %s", st, body)
	}
	if w, ok := gw.surface.HomeWidget("weather"); !ok || w.Refresh != nil {
		t.Errorf("tile after: %+v", w)
	}
	if st, _, _ := do(top.JobRequest{ID: id, Action: top.JobGet}); st != http.StatusGone {
		t.Errorf("job still there: %d", st)
	}
}

func TestTopJobRequestBound(t *testing.T) {
	_, _, do := newTopJobsGateway(t)
	long := strings.Repeat("ü\n", topMaxPrompt/2-1) + "x"
	st, j, body := do(top.JobRequest{ID: "job-a", Action: top.JobSet, Prompt: &long})
	if st != http.StatusOK || j.Prompt != long {
		t.Fatalf("the longest prompt: %d %.200s", st, body)
	}
}

func TestTopJobKinds(t *testing.T) {
	gw, _, _ := newTopJobsGateway(t)
	was := remAvailable
	remAvailable = func(*Gateway) bool { return true }
	t.Cleanup(func() { remAvailable = was })
	rem := &scheduler.Job{ID: "rem", Schedule: "0 0 3 * * *", Type: scheduler.JobTypeGo, Metadata: map[string]any{"rem_sleep": true}}
	kind := func(j *scheduler.Job) top.Job { return gw.topJob(scheduler.JobState{Job: j}, time.Now(), false) }

	gw.housekeepingSvc = nil
	if v := kind(rem); v.Kind != top.JobPrompt || !v.UsesModel {
		t.Errorf("a REM job that falls back to a turn: %+v", v)
	}
	gw.housekeepingSvc = &housekeepingService{runner: &housekeeping.Runner{}}
	if v := kind(rem); v.Kind != top.JobBuiltin || v.UsesModel || v.Scheduler != top.ByConduit {
		t.Errorf("REM job: %+v", v)
	}
	gw.housekeepingSvc = nil
	if v := kind(&scheduler.Job{ID: "copy", Schedule: "30 3 * * 0", Command: "/opt/acme/copy", Type: scheduler.JobTypeSystem}); v.Kind != top.JobShell || v.UsesModel || v.Scheduler != top.ByCrontab {
		t.Errorf("system job: %+v", v)
	}
}
