package gateway

import (
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"conduit/internal/heartbeat"
	"conduit/internal/scheduler"
	"conduit/internal/surface"
	"conduit/internal/tools/approvalgate"
	"conduit/internal/top"
)

// The scheduled jobs in `conduit top` (docs/top.md, "Cron jobs"): what the
// Jobs view shows and the changes it asks for. Everything here is the
// owner's; members' reminders are no part of the scheduler.

// jobEditor is what the scheduler offers beyond SchedulerInterface.
type jobEditor interface {
	States() []scheduler.JobState
	UpdateJob(id, rev string, c scheduler.JobChange) (*scheduler.Job, error)
	RemoveJobIf(id, rev string) error
	Location() *time.Location
}

const (
	// topPromptStart is how much of a prompt a snapshot carries.
	topPromptStart = 200
	topMaxPrompt   = 32_000
	topMaxJobName  = 120
	topMaxModel    = 200
)

// topJobError is a refusal with its HTTP status and code.
type topJobError struct {
	status int
	code   string
	msg    string
}

func (e *topJobError) Error() string { return e.msg }

func jobRefused(f string, a ...any) error {
	return &topJobError{http.StatusUnprocessableEntity, "refused", fmt.Sprintf(f, a...)}
}

func (g *Gateway) topJobs(now time.Time) []top.Job {
	ed, ok := g.scheduler.(jobEditor)
	if !ok {
		return nil
	}
	now = now.In(ed.Location())
	states := ed.States()
	out := make([]top.Job, 0, len(states))
	for _, s := range states {
		out = append(out, g.topJob(s, now, false))
	}
	rank := func(j top.Job) int {
		switch {
		case j.Running:
			return 0
		case !j.Enabled:
			return 3
		case j.Next == nil:
			return 2
		}
		return 1
	}
	sort.Slice(out, func(i, k int) bool {
		a, b := out[i], out[k]
		if ra, rb := rank(a), rank(b); ra != rb {
			return ra < rb
		}
		if a.Next != nil && b.Next != nil && !a.Next.Equal(*b.Next) {
			return a.Next.Before(*b.Next)
		}
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		return a.ID < b.ID
	})
	return out
}

// topJob describes a job; full gives the whole prompt.
func (g *Gateway) topJob(s scheduler.JobState, now time.Time, full bool) top.Job {
	j := s.Job
	v := top.Job{ID: j.ID, Name: j.Name, Schedule: j.Schedule, When: j.Words(), Edit: j.EditText(now),
		Prompt: j.Command, Model: j.Model, Target: j.Target, Enabled: j.Enabled, Once: j.OneShot, Running: s.Running,
		Last: j.LastRun, Seconds: float64(j.LastRunMs) / 1000, Runs: j.RunCount, Failures: j.ConsecutiveFailures(), Error: j.LastError, Rev: j.Rev()}
	v.SetKind(top.JobPrompt)
	if v.Name == "" {
		v.Name = j.ID
	}
	if j.Enabled {
		if next := j.NextAfter(now); !next.IsZero() {
			v.Next = &next
		}
	}
	tile, isTile := strings.CutPrefix(j.ID, homeRefreshJobPrefix)
	switch {
	case j.Type == scheduler.JobTypeSystem:
		// Its command is shown without its secrets, so it cannot be edited
		// from what is shown.
		v.SetKind(top.JobShell)
		v.Fixed = []string{"prompt", "model", "run", "stop"}
		v.Note = "The system's cron runs this command, not Conduit, and reports how it ended. The command itself is not edited here: remove the job and add it anew."
		if rep, ok := g.scheduler.(interface{ Reports(string) bool }); (!ok || !rep.Reports(j.ID)) && (j.Enabled || j.RunCount == 0) {
			v.Unreported = true
			v.Note = "The system's cron runs this command, not Conduit. Its line in the crontab does not report its runs, so they are not known here. The command itself is not edited here: remove the job and add it anew."
		}
		v.Prompt = approvalgate.RedactCommand(v.Prompt)
	case isTile:
		v.Fixed = []string{"name", "prompt"}
		v.Note = "Refreshes the home tile " + tile + ". A new schedule is the tile's from then on; removing the job ends the refreshes and leaves the tile."
	case j.ID == agentHeartbeatJobID:
		v.Fixed = []string{"name", "prompt"}
		v.Note = "The config sets this job (agent_heartbeat): a change here lasts until the gateway restarts, and a removed job is back then."
	case heartbeat.IsHeartbeatJob(j):
		v.Fixed = []string{"prompt"}
		v.Note = "Works through HEARTBEAT.md."
	case isREMJob(j) && g.remRunsDirectly(): // else it is a turn like any other
		v.SetKind(top.JobBuiltin)
		v.Fixed = []string{"prompt", "model", "stop"}
		v.Note = "Tidies the brain at night, without a model. A removed job is back after a restart while brain.rem_enabled is on: pause it instead."
	}
	if !full {
		v.Prompt, v.Clipped = clipStart(v.Prompt, topPromptStart)
		v.Error, _ = clipStart(v.Error, topPromptStart)
	}
	return v
}

// clipStart is the first n characters of s on one line.
func clipStart(s string, n int) (string, bool) {
	cut := false
	if utf8.RuneCountInString(s) > n {
		s, cut = string([]rune(s)[:n]), true
	}
	return strings.Join(strings.Fields(s), " "), cut
}

// topJobModels are the names a job's model may be given: the aliases and
// each provider's own model.
func (g *Gateway) topJobModels() []string {
	if g.ai == nil {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	add := func(name string) {
		if name != "" && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	for _, p := range g.ai.ListProviders() {
		if p.Routable() && p.DefaultModel != "" {
			add(p.Name + "/" + p.DefaultModel)
		}
	}
	for alias, model := range g.getModelAliases() {
		if model != "" && g.checkJobModel(alias) == nil {
			add(alias)
		}
	}
	sort.Strings(out)
	return out
}

// checkJobModel refuses a model no provider is known for: the job would
// run, on some other model or into an error, when nobody watches.
func (g *Gateway) checkJobModel(model string) error {
	if model == "" || g.ai == nil {
		return nil
	}
	if full := g.getModelAliases()[strings.ToLower(model)]; full != "" {
		model = full
	}
	provider := g.ai.ResolveProviderForModel(model)
	if provider == "" {
		return jobRefused("no provider is known for the model %q: write provider/model or an alias, or leave it empty for the default", model)
	}
	if err := g.ai.CheckRoutable(provider, model); err != nil {
		return jobRefused("%v", err)
	}
	return nil
}

// TopJob does what req asks and returns the job as it is then (as it was,
// for a removed one). by says who asked, for the log.
func (g *Gateway) TopJob(req top.JobRequest, by string) (top.Job, error) {
	ed, ok := g.scheduler.(jobEditor)
	if !ok {
		return top.Job{}, &topJobError{http.StatusServiceUnavailable, "unavailable", "the scheduler is not running"}
	}
	now := time.Now().In(ed.Location())
	switch req.Action {
	case top.JobNew:
		targets := g.jobTargets(ed)
		v := top.Job{Enabled: true, Targets: targets}
		v.SetKind(top.JobPrompt)
		if len(targets) > 0 {
			v.Target = targets[0]
		}
		return v, nil
	case top.JobCreate:
		return g.createTopJob(ed, req, now, by)
	}
	find := func() (scheduler.JobState, error) {
		for _, s := range ed.States() {
			if s.ID == req.ID {
				return s, nil
			}
		}
		return scheduler.JobState{}, scheduler.ErrNoJob
	}
	if req.Action == top.JobCheck && req.ID == "" {
		return g.checkSchedule(nil, req, now)
	}
	st, err := find()
	if err != nil {
		return top.Job{}, err
	}
	if req.Action == top.JobCheck {
		return g.checkSchedule(st.Job, req, now)
	}
	v := g.topJob(st, now, true)
	if req.Action == top.JobGet {
		return v, nil
	}
	if req.Rev != "" && req.Rev != v.Rev {
		return top.Job{}, scheduler.ErrJobChanged
	}
	switch req.Action {
	case top.JobRun:
		if !v.Can("run") {
			return top.Job{}, jobRefused("the system's cron runs this job; it cannot be started from here")
		}
		err = g.scheduler.RunNow(req.ID)
	case top.JobStop:
		err = g.stopJobRun(v)
	case top.JobPause, top.JobResume:
		on := req.Action == top.JobResume
		_, err = ed.UpdateJob(req.ID, v.Rev, scheduler.JobChange{Enabled: &on})
	case top.JobSet:
		err = g.setTopJob(ed, st.Job, v, req, now)
	case top.JobRemove:
		if tile, isTile := strings.CutPrefix(req.ID, homeRefreshJobPrefix); isTile && g.hasRefreshTile(tile) {
			err = g.setTileRefresh(tile, surface.RefreshOff)
		} else {
			err = ed.RemoveJobIf(req.ID, v.Rev)
		}
	default:
		return top.Job{}, &topJobError{http.StatusBadRequest, "invalid_request", "unknown action"}
	}
	if err != nil {
		return top.Job{}, err
	}
	g.logger.Info("scheduled job changed from conduit top", "component", "top", "job_id", req.ID, "action", req.Action, "by", by)
	if req.Action == top.JobRemove {
		return v, nil
	}
	if st, err = find(); err != nil {
		return v, nil // it ran once and is gone already
	}
	return g.topJob(st, now, true), nil
}

func (g *Gateway) hasRefreshTile(id string) bool {
	if g.surface == nil {
		return false
	}
	w, ok := g.surface.HomeWidget(id)
	return ok && w.Refresh != nil
}

func (g *Gateway) setTileRefresh(tile, every string) error {
	res, err := g.surface.SetHomeRefresh(tile, every)
	if err != nil {
		return jobRefused("%v", err)
	}
	if len(res.Warnings) > 0 {
		return jobRefused("%s", strings.Join(res.Warnings, "; "))
	}
	return nil
}

// setTopJob changes a job's fields; what is the same already is no change.
func (g *Gateway) setTopJob(ed jobEditor, j *scheduler.Job, v top.Job, req top.JobRequest, now time.Time) error {
	var c scheduler.JobChange
	take := func(field string, in *string, have string, most int) (*string, error) {
		if in == nil {
			return nil, nil
		}
		s := strings.TrimSpace(*in)
		switch {
		case s == strings.TrimSpace(have):
			return nil, nil
		case !v.Can(field):
			return nil, jobRefused("the %s of this job cannot be changed here. %s", field, v.Note)
		case utf8.RuneCountInString(s) > most:
			return nil, jobRefused("the %s is longer than %d characters", field, most)
		}
		return &s, nil
	}
	var err error
	if c.Name, err = take("name", req.Name, v.Name, topMaxJobName); err != nil {
		return err
	}
	if c.Model, err = take("model", req.Model, j.Model, topMaxModel); err != nil {
		return err
	}
	if c.Command, err = take("prompt", req.Prompt, j.Command, topMaxPrompt); err != nil {
		return err
	}
	if c.Command != nil && *c.Command == "" {
		return jobRefused("a job needs a prompt")
	}
	if c.Model != nil {
		if err := g.checkJobModel(*c.Model); err != nil {
			return err
		}
	}
	if c.Schedule, err = take("schedule", req.Schedule, v.Edit, 200); err != nil {
		return err
	}
	if c.Schedule != nil {
		s, err := scheduler.ParseWords(*c.Schedule, j, now)
		if err != nil {
			return jobRefused("%v", err)
		}
		c.Schedule = &s
	}
	// A tile keeps its own schedule and makes the job from it.
	if tile, isTile := strings.CutPrefix(j.ID, homeRefreshJobPrefix); isTile && c.Schedule != nil && g.hasRefreshTile(tile) {
		if c.Model != nil {
			next, err := ed.UpdateJob(j.ID, v.Rev, scheduler.JobChange{Model: c.Model})
			if err != nil {
				return err
			}
			v.Rev = next.Rev()
		}
		return g.setTileRefresh(tile, *c.Schedule)
	}
	_, err = ed.UpdateJob(j.ID, v.Rev, c)
	return err
}

// stopJobRun ends the run in progress: its turn, with what that started.
func (g *Gateway) stopJobRun(v top.Job) error {
	if !v.Running {
		return &topJobError{http.StatusConflict, "not_running", "it is not running any more"}
	}
	if !v.Can("stop") {
		return jobRefused("this job runs without a turn and cannot be stopped; it ends by itself")
	}
	live, _ := g.turns().LiveTurns()
	for _, t := range live {
		if t.ScheduledJob == v.ID && t.Running {
			_, err := g.turns().StopTurn(t.SessionKey, t.ID, "conduit top")
			return err
		}
	}
	return &topJobError{http.StatusConflict, "not_running", "its turn has not started or has just ended: try again in a moment"}
}

// answerTopJob gives the HTTP status and body of a job request.
func (g *Gateway) answerTopJob(req top.JobRequest, by string) (int, any) {
	j, err := g.TopJob(req, by)
	if err != nil {
		return topJobRefusal(err)
	}
	return http.StatusOK, j
}

func topJobRefusal(err error) (int, any) {
	var refused *topJobError
	switch {
	case errors.As(err, &refused):
		return refused.status, topRefusal{refused.msg, refused.code}
	case errors.Is(err, scheduler.ErrNoJob):
		// Not 404: to the CLI that says the gateway knows no such route.
		return http.StatusGone, topRefusal{err.Error(), "no_job"}
	case errors.Is(err, scheduler.ErrJobChanged):
		return http.StatusConflict, topRefusal{err.Error() + ": look again and repeat it", "changed"}
	case errors.Is(err, scheduler.ErrJobRunning), errors.Is(err, scheduler.ErrDraining), errors.Is(err, errTurnGone):
		return http.StatusConflict, topRefusal{err.Error(), "conflict"}
	}
	return http.StatusUnprocessableEntity, topRefusal{err.Error(), "failed"}
}
