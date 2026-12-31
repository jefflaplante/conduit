package scheduler

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"conduit/internal/redact"
)

// The failures of scheduled jobs, kept to be looked at and repaired
// (docs/top.md, "Failed jobs"). The failure log (scheduler_health.go) has a
// line for every failed run; this has one entry for each thing that goes
// wrong with a job, with how often it did and what became of it. A run that
// succeeds resolves its job's entries by itself; the same error later opens
// the entry again.

// The states of a Failure.
const (
	FailureOpen     = "open"
	FailureSeen     = "seen" // somebody knows; it still fails
	FailureResolved = "resolved"
)

// What resolved a Failure (Failure.By).
const (
	ByRun     = "run"     // a later run succeeded
	ByOwner   = "owner"   // a person said so
	ByAgent   = "agent"   // the agent did, with its Cron tool
	ByRemoval = "removed" // the job is no more
	ByAge     = "old"     // it was over before these entries were kept
)

const (
	maxFailures     = 200
	maxFailureRuns  = 10
	maxFailureNote  = 2000
	resolvedKeep    = 30 * 24 * time.Hour
	importedFailAge = 14 * 24 * time.Hour
)

// ErrNoFailure: there is no such entry.
var ErrNoFailure = errors.New("there is no such failure any more")

// ErrFailureChanged: the entry is not the one the caller last saw.
var ErrFailureChanged = errors.New("this failure has changed since you looked at it")

// FailedRun is one run that failed.
type FailedRun struct {
	At      time.Time `json:"at"` // its end
	Seconds float64   `json:"seconds,omitempty"`
	Error   string    `json:"error"`
}

// Failure is one thing that goes wrong with one job.
type Failure struct {
	ID       string    `json:"id"`
	JobID    string    `json:"job_id"`
	JobName  string    `json:"job_name,omitempty"`
	Type     JobType   `json:"type,omitempty"`
	Cause    string    `json:"cause"` // one of the Cause values
	Error    string    `json:"error"` // the latest
	First    time.Time `json:"first"`
	Last     time.Time `json:"last"`
	Count    int       `json:"count"`
	Reopened int       `json:"reopened,omitempty"` // how often it came back
	State    string    `json:"state"`
	By       string    `json:"by,omitempty"`
	// Changed is when State last did.
	Changed time.Time   `json:"changed"`
	Note    string      `json:"note,omitempty"`
	Runs    []FailedRun `json:"runs,omitempty"` // the newest first
	// JobRev is the job's Rev at the last failure. Job is the job itself
	// when it runs once: it is gone then, and a retry needs it.
	JobRev string `json:"job_rev,omitempty"`
	Job    *Job   `json:"job,omitempty"`
}

// Rev names this state of the entry.
func (f Failure) Rev() string {
	raw, _ := json.Marshal([]any{f.ID, f.State, f.Count, f.Note})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:6])
}

func (f Failure) clone() Failure {
	f.Runs = append([]FailedRun(nil), f.Runs...)
	if f.Job != nil {
		f.Job = snapshotJob(f.Job)
	}
	return f
}

// WithFailures keeps the failures in the file at path. Empty keeps none.
func WithFailures(path string) Option {
	return func(s *Scheduler) { s.failures = &failureBook{path: path} }
}

// failureBook holds the entries. Its lock comes after the scheduler's.
type failureBook struct {
	path string
	mu   sync.Mutex
	list []*Failure
	// broken: the file could not be read; it is left as it is.
	broken bool
}

// load reads the file; false = there is none yet.
func (b *failureBook) load() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	raw, err := os.ReadFile(b.path)
	if errors.Is(err, os.ErrNotExist) {
		return false
	}
	if err == nil {
		err = json.Unmarshal(raw, &b.list)
	}
	if err != nil {
		b.list = nil
		aside := b.path + ".bad"
		if mvErr := os.Rename(b.path, aside); mvErr != nil {
			b.broken = true
			log.Printf("[Scheduler] Failures: %v; new ones are kept in memory only", err)
		} else {
			log.Printf("[Scheduler] Failures: %v; the file is now %s", err, aside)
		}
	}
	kept := b.list[:0]
	for _, f := range b.list {
		if f != nil && f.ID != "" {
			kept = append(kept, f)
		}
	}
	b.list = kept
	return true
}

// saveLocked drops what is too much or too old and writes the file.
func (b *failureBook) saveLocked(now time.Time) error {
	sort.SliceStable(b.list, func(i, k int) bool { return failureBefore(b.list[i], b.list[k]) })
	kept := b.list[:0]
	for i, f := range b.list {
		if i < maxFailures && !(f.State == FailureResolved && now.Sub(f.Changed) > resolvedKeep) {
			kept = append(kept, f)
		}
	}
	for i := len(kept); i < len(b.list); i++ {
		b.list[i] = nil
	}
	b.list = kept
	if b.path == "" || b.broken {
		return nil
	}
	raw, err := json.MarshalIndent(b.list, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(b.path), 0o700); err != nil {
		return err
	}
	tmp := b.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, b.path)
}

func (b *failureBook) save(now time.Time) {
	if err := b.saveLocked(now); err != nil {
		log.Printf("[Scheduler] Failures: not saved: %v", err)
	}
}

// failureBefore puts what needs a look first, then the latest.
func failureBefore(a, b *Failure) bool {
	rank := map[string]int{FailureOpen: 0, FailureSeen: 1, FailureResolved: 2}
	if ra, rb := rank[a.State], rank[b.State]; ra != rb {
		return ra < rb
	}
	return a.Last.After(b.Last)
}

// Numbers and ids differ from run to run of one and the same fault.
var (
	failureQuoted = regexp.MustCompile(`[0-9a-fA-F-]{8,}`)
	failureNumber = regexp.MustCompile(`[0-9]+`)
)

func failureID(jobID, cause, text string) string {
	if cause == CauseExit { // the status is what tells two of them apart, not what was printed
		text, _, _ = strings.Cut(text, ":")
	} else {
		text = failureNumber.ReplaceAllString(failureQuoted.ReplaceAllString(text, "#"), "#")
	}
	if r := []rune(text); len(r) > 160 {
		text = string(r[:160])
	}
	sum := sha256.Sum256([]byte(jobID + "\x00" + cause + "\x00" + text))
	return hex.EncodeToString(sum[:4])
}

// add records a failed run of job.
func (b *failureBook) add(job *Job, cause, text string, at time.Time, took time.Duration) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.addLocked(job, cause, text, at, took)
	b.save(at)
}

func (b *failureBook) addLocked(job *Job, cause, text string, at time.Time, took time.Duration) *Failure {
	text = truncate(redact.String(strings.ToValidUTF8(text, "�")), maxLoggedErrorLen)
	id := failureID(job.ID, cause, text)
	var f *Failure
	for _, x := range b.list {
		if x.ID == id {
			f = x
		}
	}
	if f == nil {
		f = &Failure{ID: id, JobID: job.ID, First: at, State: FailureOpen, Changed: at}
		b.list = append(b.list, f)
	}
	if f.State == FailureResolved {
		f.State, f.By, f.Changed = FailureOpen, "", at
		f.Reopened++
	}
	f.JobName, f.Type, f.Cause, f.Error, f.Last = job.Name, job.Type, cause, text, at
	f.Count++
	f.JobRev, f.Job = job.Rev(), nil
	if job.OneShot {
		f.Job = snapshotJob(job)
	}
	f.Runs = append([]FailedRun{{at, took.Round(time.Millisecond).Seconds(), text}}, f.Runs...)
	if len(f.Runs) > maxFailureRuns {
		f.Runs = f.Runs[:maxFailureRuns]
	}
	return f
}

// settle resolves what is left open of a job.
func (b *failureBook) settle(jobID, by string, now time.Time) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	any := false
	for _, f := range b.list {
		if f.JobID == jobID && f.State != FailureResolved {
			f.State, f.By, f.Changed = FailureResolved, by, now
			any = true
		}
	}
	if any {
		b.save(now)
	}
}

// Failures returns copies of the entries: open ones first, then those
// somebody has seen, then the resolved, each the latest first.
func (s *Scheduler) Failures() []Failure {
	b := s.failures
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]Failure, 0, len(b.list))
	for _, f := range b.list {
		out = append(out, f.clone())
	}
	sort.SliceStable(out, func(i, k int) bool { return failureBefore(&out[i], &out[k]) })
	return out
}

// FailureChange names what to change; nil and "" stay.
type FailureChange struct {
	State string
	By    string // for FailureResolved
	Note  *string
}

// SetFailure changes the state or the note of an entry. rev, when not "",
// must be its present Rev.
func (s *Scheduler) SetFailure(id, rev string, c FailureChange) (Failure, error) {
	b := s.failures
	if b == nil {
		return Failure{}, ErrNoFailure
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, f := range b.list {
		if f.ID != id {
			continue
		}
		if rev != "" && rev != f.Rev() {
			return Failure{}, ErrFailureChanged
		}
		was, now := *f, time.Now()
		switch c.State {
		case "", f.State:
		case FailureOpen, FailureSeen:
			f.State, f.By, f.Changed = c.State, "", now
		case FailureResolved:
			f.State, f.By, f.Changed = c.State, c.By, now
		default:
			return Failure{}, fmt.Errorf("unknown state %q", c.State)
		}
		if c.Note != nil {
			note := strings.TrimSpace(*c.Note)
			if len(note) > maxFailureNote {
				*f = was
				return Failure{}, fmt.Errorf("the note is longer than %d bytes", maxFailureNote)
			}
			f.Note = note
		}
		out := f.clone()
		if err := b.saveLocked(now); err != nil {
			*f = was
			return Failure{}, fmt.Errorf("not saved: %w", err)
		}
		return out, nil
	}
	return Failure{}, ErrNoFailure
}

// RetryFailure runs the entry's job again now. A job that was to run once
// is put back for it.
func (s *Scheduler) RetryFailure(id string) error {
	for _, f := range s.Failures() {
		if f.ID != id {
			continue
		}
		s.mu.RLock()
		job, there := s.jobs[f.JobID]
		system := f.Type == JobTypeSystem || there && job.Type == JobTypeSystem
		s.mu.RUnlock()
		switch {
		case system:
			return errors.New("the system's cron runs this job: it runs again when it comes up")
		case there:
			return s.RunNow(f.JobID)
		case f.Job == nil:
			return ErrNoJob
		}
		// Off, so that only this run is started; it goes when it ends.
		again := snapshotJob(f.Job)
		again.entryID, again.NextRun, again.Enabled = 0, nil, false
		if err := s.AddJob(again); err != nil {
			return err
		}
		if err := s.RunNow(again.ID); err != nil {
			s.mu.Lock()
			delete(s.jobs, again.ID)
			_ = s.saveJobs()
			s.mu.Unlock()
			return err
		}
		return nil
	}
	return ErrNoFailure
}

// openFailures reads the entries at start. The first time it takes over
// what the failure log knows of the last two weeks.
func (s *Scheduler) openFailures() {
	b := s.failures
	if b == nil || b.load() {
		return
	}
	raw, err := os.ReadFile(s.failureLog)
	if s.failureLog == "" || err != nil {
		return
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	for _, line := range strings.Split(string(raw), "\n") {
		var r failureLogRecord
		if json.Unmarshal([]byte(line), &r) != nil || r.Source != "scheduler" || r.JobID == "" {
			continue
		}
		at, err := time.Parse(time.RFC3339, r.TS)
		if err != nil || now.Sub(at) > importedFailAge {
			continue
		}
		cause := causeOf(errors.New(r.Error))
		if r.Status == "interrupted" {
			cause = CauseInterrupted
		}
		job := &Job{ID: r.JobID, Name: r.Job, Type: JobTypeGo}
		if j := s.jobs[r.JobID]; j != nil {
			job = j
		}
		b.addLocked(job, cause, r.Error, at, time.Duration(r.DurationSeconds*float64(time.Second)))
	}
	for _, f := range b.list {
		if j := s.jobs[f.JobID]; j == nil || j.FailureStreak == nil {
			f.State, f.By, f.Changed = FailureResolved, ByAge, f.Last
		}
	}
	b.save(now)
}
