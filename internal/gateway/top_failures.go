package gateway

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"

	"conduit/internal/datadir"
	"conduit/internal/scheduler"
	"conduit/internal/tools"
	"conduit/internal/tools/types"
	"conduit/internal/top"
)

// The failed runs of scheduled jobs, to be looked at and repaired
// (docs/top.md, "Failed jobs"): for `conduit top`, the System page and the
// agent's Cron tool. The scheduler keeps them (scheduler/failures.go).

// Under the data directory.
const (
	cronFailuresFile = "cron-failures.json"
	cronRunsDir      = "cron-runs"
)

// topMaxFailures bounds what a snapshot carries; open ones come first.
const topMaxFailures = 60

// jobFailureOptions keep the failures, and have cron scripts report their
// runs, in the data directory.
func jobFailureOptions(dataDir string, logger *slog.Logger) []scheduler.Option {
	dd, err := datadir.New(dataDir)
	if err != nil {
		logger.Warn("scheduler: no data dir; failures of jobs are only logged", "component", "scheduler", "error", err)
		return nil
	}
	root, err := filepath.Abs(dd.Root())
	if err != nil {
		return nil
	}
	return []scheduler.Option{
		scheduler.WithFailures(filepath.Join(root, cronFailuresFile)),
		scheduler.WithRunReports(filepath.Join(root, cronRunsDir)),
	}
}

// jobFailures is what the scheduler offers for them.
type jobFailures interface {
	Failures() []scheduler.Failure
	SetFailure(id, rev string, c scheduler.FailureChange) (scheduler.Failure, error)
	RetryFailure(id string) error
	States() []scheduler.JobState
}

func (g *Gateway) topFailures() []top.JobFailure {
	src, ok := g.scheduler.(jobFailures)
	if !ok {
		return nil
	}
	list := src.Failures()
	if len(list) == 0 {
		return nil
	}
	jobs := statesByID(src)
	out := make([]top.JobFailure, 0, min(len(list), topMaxFailures))
	for _, f := range list[:min(len(list), topMaxFailures)] {
		v := topFailure(f, jobs)
		v.Error, _ = clipStart(v.Error, topPromptStart)
		v.Note, _ = clipStart(v.Note, topPromptStart)
		v.Runs = nil
		out = append(out, v)
	}
	return out
}

func statesByID(src jobFailures) map[string]scheduler.JobState {
	out := map[string]scheduler.JobState{}
	for _, s := range src.States() {
		out[s.ID] = s
	}
	return out
}

func topFailure(f scheduler.Failure, jobs map[string]scheduler.JobState) top.JobFailure {
	v := top.JobFailure{ID: f.ID, JobID: f.JobID, Name: f.JobName, Kind: top.JobPrompt, Cause: f.Cause, Error: f.Error, Hint: f.CauseHint(),
		First: f.First, Last: f.Last, Count: f.Count, Reopened: f.Reopened, State: f.State, By: f.By, Changed: f.Changed, Note: f.Note, Rev: f.Rev()}
	for _, r := range f.Runs {
		v.Runs = append(v.Runs, top.FailedRun(r))
	}
	if v.Name == "" {
		v.Name = f.JobID
	}
	j, there := jobs[f.JobID]
	switch {
	case !there:
		v.Job = top.JobIsGone
		if f.Job == nil {
			v.NoRetry = "The job is not there any more."
		}
	case j.Running:
		v.Job, v.NoRetry = top.JobIsRunning, "The job is running."
	case !j.Enabled:
		v.Job = top.JobIsPaused
	case f.JobRev != "" && f.JobRev != j.Rev():
		v.Job = top.JobIsChanged
	}
	if f.Type == scheduler.JobTypeSystem {
		v.Kind = top.JobShell
		v.NoRetry = "The system's cron starts this script; it runs again when it comes up."
	} else if there && isREMJob(j.Job) {
		v.Kind = top.JobBuiltin
	}
	return v
}

// TopFailure does what req asks and returns the failure as it is then. by
// says who asked, for the log.
func (g *Gateway) TopFailure(req top.FailureRequest, by string) (top.JobFailure, error) {
	src, ok := g.scheduler.(jobFailures)
	if !ok {
		return top.JobFailure{}, &topJobError{http.StatusServiceUnavailable, "unavailable", "the scheduler is not running"}
	}
	find := func() (top.JobFailure, error) {
		for _, f := range src.Failures() {
			if f.ID == req.ID {
				return topFailure(f, statesByID(src)), nil
			}
		}
		return top.JobFailure{}, scheduler.ErrNoFailure
	}
	v, err := find()
	if err != nil || req.Action == top.FailureGet {
		return v, err
	}
	change := scheduler.FailureChange{Note: req.Note}
	switch req.Action {
	case top.FailureRetry:
		if req.Rev != "" && req.Rev != v.Rev {
			return v, scheduler.ErrFailureChanged
		}
		if v.NoRetry != "" {
			return v, jobRefused("%s", v.NoRetry)
		}
		err = src.RetryFailure(req.ID)
	case top.FailureOpen, top.FailureSeen, top.FailureResolved:
		change.State, change.By = req.Action, scheduler.ByOwner
		_, err = src.SetFailure(req.ID, req.Rev, change)
	case top.FailureNote:
		if req.Note == nil {
			return v, &topJobError{http.StatusBadRequest, "invalid_request", "no note"}
		}
		_, err = src.SetFailure(req.ID, req.Rev, change)
	default:
		return v, &topJobError{http.StatusBadRequest, "invalid_request", "unknown action"}
	}
	if err != nil {
		return v, err
	}
	g.logger.Info("job failure changed from conduit top", "component", "top", "failure", req.ID, "job_id", v.JobID, "action", req.Action, "by", by)
	return find()
}

// answerTopFailure gives the HTTP status and body of a failure request.
func (g *Gateway) answerTopFailure(req top.FailureRequest, by string) (int, any) {
	f, err := g.TopFailure(req, by)
	switch {
	case err == nil:
		return http.StatusOK, f
	case errors.Is(err, scheduler.ErrNoFailure):
		return http.StatusGone, topRefusal{err.Error(), "no_failure"}
	case errors.Is(err, scheduler.ErrFailureChanged):
		return http.StatusConflict, topRefusal{err.Error() + ": look again and repeat it", "changed"}
	}
	return topJobRefusal(err)
}

// clipText is the first n characters of s.
func clipText(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

func (g *Gateway) handleTopFailure(w http.ResponseWriter, r *http.Request) {
	var req top.FailureRequest
	if by, ok := readTopPost(w, r, &req); ok {
		w.Header().Set("Cache-Control", "no-store")
		status, body := g.answerTopFailure(req, by)
		writeJSON(w, status, body)
	}
}

// JobFailures implements types.JobFailureService for the agent. What a
// script printed may be anybody's text, so it is marked as such.
func (g *Gateway) JobFailures() []types.JobFailure {
	src, ok := g.scheduler.(jobFailures)
	if !ok {
		return nil
	}
	jobs := statesByID(src)
	var out []types.JobFailure
	for _, f := range src.Failures() {
		v := topFailure(f, jobs)
		text := v.Error
		if v.Kind == top.JobShell {
			text = tools.EnvelopeUntrusted("cron script", clipText(text, 1500))
		}
		out = append(out, types.JobFailure{ID: v.ID, JobID: v.JobID, JobName: v.Name, State: v.State, Cause: v.Cause, Error: text, Hint: v.Hint,
			First: v.First, Last: v.Last, Count: v.Count, JobState: v.Job, ResolvedBy: v.By, Note: v.Note})
	}
	return out
}

// ResolveJobFailure implements types.JobFailureService.
func (g *Gateway) ResolveJobFailure(id, note string) error {
	src, ok := g.scheduler.(jobFailures)
	if !ok {
		return fmt.Errorf("scheduler not initialized")
	}
	c := scheduler.FailureChange{State: scheduler.FailureResolved, By: scheduler.ByAgent}
	if note = strings.TrimSpace(note); note != "" {
		c.Note = &note
	}
	_, err := src.SetFailure(id, "", c)
	return err
}
