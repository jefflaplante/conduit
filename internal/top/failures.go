package top

import "time"

// JobFailure is one thing that goes wrong with one scheduled job, with all
// its runs that did (docs/top.md, "Failed jobs").
type JobFailure struct {
	ID    string `json:"id"`
	JobID string `json:"job_id"`
	Name  string `json:"name"`
	Kind  string `json:"kind"` // one of the Job kinds
	// Cause sorts the error, Hint says what usually repairs it.
	Cause string `json:"cause"`
	Error string `json:"error"` // of the latest run; in a snapshot only its start
	Hint  string `json:"hint,omitempty"`

	First time.Time `json:"first"`
	Last  time.Time `json:"last"`
	Count int       `json:"count"`
	// Reopened counts how often it came back after it was resolved.
	Reopened int `json:"reopened,omitempty"`

	State string `json:"state"`
	// By is what resolved it: run (a later run succeeded), owner, agent,
	// removed (the job is gone) or old. Changed is when State last did.
	By      string    `json:"by,omitempty"`
	Changed time.Time `json:"changed"`
	Note    string    `json:"note,omitempty"`

	// Job is what became of the job: "", or gone, paused, changed (since
	// the last failure) or running.
	Job string `json:"job_state,omitempty"`
	// NoRetry is why it cannot be run again from here, "" = it can.
	NoRetry string `json:"no_retry,omitempty"`

	Runs []FailedRun `json:"runs,omitempty"` // the newest first; not in a snapshot
	Rev  string      `json:"rev"`
}

// FailedRun is one run that failed.
type FailedRun struct {
	At      time.Time `json:"at"`
	Seconds float64   `json:"seconds,omitempty"`
	Error   string    `json:"error"`
}

// The states of a JobFailure, and what a FailureRequest asks for besides.
const (
	FailureOpen     = "open"
	FailureSeen     = "seen" // known, and not repaired yet
	FailureResolved = "resolved"

	FailureGet   = "get"
	FailureRetry = "retry"
	FailureNote  = "note"
)

// What became of a failure's job.
const (
	JobIsGone    = "gone"
	JobIsPaused  = "paused"
	JobIsChanged = "changed"
	JobIsRunning = "running"
)

// FailureRequest asks for one thing about one failure: a state sets it.
type FailureRequest struct {
	ID     string  `json:"id"`
	Action string  `json:"action"`
	Rev    string  `json:"rev,omitempty"`
	Note   *string `json:"note,omitempty"` // with any change; FailureNote changes only this
}

// OpenFailures counts what nobody has looked at yet.
func (s Snapshot) OpenFailures() int {
	n := 0
	for _, f := range s.Failures {
		if f.State == FailureOpen {
			n++
		}
	}
	return n
}
