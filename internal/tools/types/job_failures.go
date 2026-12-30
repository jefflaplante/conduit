package types

import "time"

// JobFailure is one thing that goes wrong with a scheduled job, as the Cron
// tool shows it.
type JobFailure struct {
	ID         string    `json:"id"`
	JobID      string    `json:"job_id"`
	JobName    string    `json:"job_name"`
	State      string    `json:"state"` // open, seen, resolved
	Cause      string    `json:"cause"`
	Error      string    `json:"error"`
	Hint       string    `json:"hint,omitempty"`
	First      time.Time `json:"first"`
	Last       time.Time `json:"last"`
	Count      int       `json:"count"`
	JobState   string    `json:"job_state,omitempty"` // gone, paused, changed, running
	ResolvedBy string    `json:"resolved_by,omitempty"`
	Note       string    `json:"note,omitempty"`
}

// JobFailureService is an optional part of a GatewayService: the failures of
// scheduled jobs, those that need a look first.
type JobFailureService interface {
	JobFailures() []JobFailure
	ResolveJobFailure(id, note string) error
}
