// Package housekeeping is Conduit's single housekeeping system: one
// registry of tasks, one run history and one lease in gateway.db, a runner
// that both the in-process scheduler and `conduit maintenance run` use, and
// the report behind `conduit maintenance report` and GET /api/housekeeping.
//
// The package is stdlib only (database/sql, no driver): callers hand it
// opened databases or an Opener, so the gateway and the CLI choose the DSN
// and the tests can use fakes.
//
// Phase A (this package's first version) holds only tasks that delete
// nothing: inventory, PRAGMA optimize and WAL checkpoints, FTS5 optimize and
// integrity checks. The CLI's existing tasks (session cleanup and friends)
// are adapted into the same runner so they share the lease and the history;
// their behaviour is unchanged. See docs/housekeeping.md.
package housekeeping

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sync"
	"time"
)

// Policy is what a task does by default.
type Policy string

const (
	// PolicyOn runs the task.
	PolicyOn Policy = "on"
	// PolicyReport runs the task as a dry run: it plans and reports only.
	PolicyReport Policy = "report"
	// PolicyOff does not run the task (except by name, `run-task`).
	PolicyOff Policy = "off"
)

// Spec describes a task. It is what the registry, the report and the docs
// show, so every field is meant for a person as much as for the runner.
type Spec struct {
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Touches     []string `json:"touches"`
	// Destructive is true when the task can delete or rewrite something a
	// person wrote or would miss.
	Destructive bool `json:"destructive"`
	// DryRun is true when Run honours dryRun (plans without changing).
	DryRun bool `json:"dry_run"`
	// Every is how often the task is due. 0 means every run: the task runs
	// whenever the runner is asked for due tasks.
	Every time.Duration `json:"every_ns"`
	// Policy is the default policy.
	Policy Policy `json:"policy"`
	// Timeout bounds one run of the task; 0 means the runner's
	// TaskTimeout.
	Timeout time.Duration `json:"timeout_ns,omitempty"`
	// ModelCalls is true when the task calls a model; CostCapUSD must then
	// bound one run.
	ModelCalls bool    `json:"model_calls"`
	CostCapUSD float64 `json:"cost_cap_usd,omitempty"`
	// Legacy marks the `conduit maintenance` tasks that predate this
	// registry: they keep the defaults they had (session_cleanup deletes),
	// and the in-process scheduler never runs them.
	Legacy bool `json:"legacy,omitempty"`
	// Host names the only process that can run the task: HostGateway for
	// tasks that need the gateway's in-memory state (the media keep-set,
	// the REM cycle), HostCLI for the CLI's own; "" = either.
	Host string `json:"host,omitempty"`
	// Manual tasks are never picked by a due run: something else triggers
	// them by name (rem_cycle: the REM cron job). Every is then only
	// informational.
	Manual bool `json:"manual,omitempty"`
	// OwnBudget tasks run outside the run's shared budget: only their own
	// Timeout bounds them (backup_create: archiving a large install can
	// take longer than the whole nightly budget). They still stop when
	// the lease is lost or the run is cancelled.
	OwnBudget bool `json:"own_budget,omitempty"`
}

// Hosts a task can be bound to.
const (
	HostGateway = "gateway"
	HostCLI     = "cli"
)

// Result is what one run of a task produced.
type Result struct {
	OK      bool   `json:"ok"`
	Summary string `json:"summary"`
	// Removed counts what the task deleted (rows, files); 0 for Phase A.
	Removed int `json:"removed,omitempty"`
	// Reclaimed is the bytes the task freed, when it can tell.
	Reclaimed int64    `json:"reclaimed_bytes,omitempty"`
	Warnings  []string `json:"warnings,omitempty"`
	// Details is task-specific JSON-encodable output. It never holds
	// content (message text, memories, titles): counts, names and ids.
	Details any   `json:"details,omitempty"`
	Err     error `json:"-"`
	// Deleted lists what the task deleted, by id, for the deletion audit
	// (never content). The runner writes it to the DeletionLog and keeps
	// only the counts in the run history. Empty for a dry run.
	Deleted []Deletion `json:"-"`
	// RanDry is set by a task that was asked to delete but ran as a dry
	// run on its own decision (session_retention_human while the gateway
	// runs): the run is recorded as a dry run and nothing is audited.
	RanDry bool `json:"ran_dry,omitempty"`
}

// Deletion is one kind of thing a task deleted.
type Deletion struct {
	Kind string   `json:"kind"` // "media", "token", "surface_session", ...
	IDs  []string `json:"ids"`
}

// Task is one housekeeping task.
type Task interface {
	Spec() Spec
	// Run does the work. dryRun asks for a plan only; tasks whose Spec
	// says DryRun=false ignore it (they change nothing anyway).
	Run(ctx context.Context, dryRun bool) Result
}

var nameRe = regexp.MustCompile(`^[a-z][a-z0-9_]{1,47}$`)

// LegacyTaskNames are the `conduit maintenance` tasks that predate the
// registry. Only they may be Legacy (keep their old defaults, run by name
// as they always did, never run by the in-process scheduler); any other
// task goes through the registry's deletion rules.
var LegacyTaskNames = []string{"session_cleanup", "thread_retention", "fts_rebuild", "database_maintenance"}

// InheritedDestructive are the destructive tasks that deleted before the
// registry existed (as in-process timers or the REM job). They keep their
// default policy "on", so an install that changes nothing deletes nothing
// it did not delete before; every other new destructive task starts as
// "report" or "off". They obey every other rule (dry run, --apply, policy
// override, tool shell, audit).
var InheritedDestructive = []string{"media_sweep", "surface_sessions_prune", "rem_cycle"}

// OwnRetention are the tasks that keep a store within the age and size its
// own config promises (cameras.detection_days, cameras.stills_mb). The
// store holds nothing the gateway did not record itself after the limit
// was in place, and keeping it longer would break the promise, so they
// delete by default. They obey every other rule.
var OwnRetention = []string{"camera_detections_retention"}

func isInherited(name string) bool {
	for _, n := range append(OwnRetention, InheritedDestructive...) {
		if n == name {
			return true
		}
	}
	return false
}

func isLegacyName(name string) bool {
	for _, n := range LegacyTaskNames {
		if n == name {
			return true
		}
	}
	return false
}

// Registry holds tasks in registration order.
type Registry struct {
	mu    sync.RWMutex
	order []Task
	byNm  map[string]Task
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry { return &Registry{byNm: map[string]Task{}} }

// ErrDuplicate is returned when a name is registered twice.
var ErrDuplicate = errors.New("housekeeping: task already registered")

// Validate checks the rules every task must meet (design section 2).
func Validate(s Spec) error {
	switch {
	case !nameRe.MatchString(s.Name):
		return fmt.Errorf("housekeeping: task name %q must be lower_snake (2-48 chars)", s.Name)
	case s.Description == "":
		return fmt.Errorf("housekeeping: task %s has no description", s.Name)
	case s.Policy != PolicyOn && s.Policy != PolicyReport && s.Policy != PolicyOff:
		return fmt.Errorf("housekeeping: task %s has policy %q (on, report or off)", s.Name, s.Policy)
	case s.Legacy && !isLegacyName(s.Name):
		return fmt.Errorf("housekeeping: task %s cannot be Legacy (only %v are)", s.Name, LegacyTaskNames)
	case s.Every < 0:
		return fmt.Errorf("housekeeping: task %s has a negative interval", s.Name)
	case s.Destructive && !s.DryRun:
		return fmt.Errorf("housekeeping: destructive task %s must support a dry run", s.Name)
	case s.Host != "" && s.Host != HostGateway && s.Host != HostCLI:
		return fmt.Errorf("housekeeping: task %s has host %q (gateway, cli or empty)", s.Name, s.Host)
	case s.Destructive && s.Policy == PolicyOn && !s.Legacy && !isInherited(s.Name):
		// New destructive tasks start report-only; the owner turns them on.
		return fmt.Errorf("housekeeping: destructive task %s must default to report or off", s.Name)
	case s.ModelCalls && s.CostCapUSD <= 0:
		return fmt.Errorf("housekeeping: task %s calls a model and needs a cost cap", s.Name)
	}
	return nil
}

// Register adds t after validating its spec.
func (r *Registry) Register(t Task) error {
	s := t.Spec()
	if err := Validate(s); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.byNm[s.Name]; ok {
		return fmt.Errorf("%w: %s", ErrDuplicate, s.Name)
	}
	r.byNm[s.Name] = t
	r.order = append(r.order, t)
	return nil
}

// Get returns the task named name.
func (r *Registry) Get(name string) (Task, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	t, ok := r.byNm[name]
	return t, ok
}

// Tasks returns the tasks in registration order.
func (r *Registry) Tasks() []Task {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return append([]Task(nil), r.order...)
}

// Names returns the task names in registration order.
func (r *Registry) Names() []string {
	var out []string
	for _, t := range r.Tasks() {
		out = append(out, t.Spec().Name)
	}
	return out
}

// Override is the owner's per-task setting (config maintenance.scheduler.tasks).
type Override struct {
	Every   time.Duration // 0 = the spec's
	Enabled *bool         // nil = the spec's policy decides
	// Policy, when set, replaces the policy (tasks.<name>.policy): the only
	// way to let a destructive task delete. Legacy tasks ignore it.
	Policy Policy
}

// Effective applies o to s: Every replaced when set; Policy replaced when
// set (not for legacy tasks); Enabled false turns the task off, Enabled
// true turns an off task on (report for destructive tasks: deleting needs
// policy "on", not this switch).
func Effective(s Spec, o Override) Spec {
	if o.Every > 0 {
		s.Every = o.Every
	}
	if o.Policy != "" && !s.Legacy {
		s.Policy = o.Policy
	}
	if o.Enabled != nil {
		switch {
		case !*o.Enabled:
			s.Policy = PolicyOff
		case s.Policy == PolicyOff && s.Destructive:
			s.Policy = PolicyReport
		case s.Policy == PolicyOff:
			s.Policy = PolicyOn
		}
	}
	return s
}
