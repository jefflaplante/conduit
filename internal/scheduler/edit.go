package scheduler

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Changing a job in place (docs/top.md, "Cron jobs"). AddJob replaces a job
// and forgets its history; UpdateJob keeps it, and leaves the job as it was
// when the change is refused.

var (
	// ErrJobChanged: the job is not the one the caller last saw.
	ErrJobChanged = errors.New("the job has changed since you looked at it")
	// ErrNoJob: there is no such job.
	ErrNoJob = errors.New("there is no such job any more")
	// ErrRunStopped is what an executor returns (wrapped) for a run a
	// person stopped. It neither extends nor ends a failure streak.
	ErrRunStopped = errors.New("the run was stopped")
)

// JobChange names what to change; nil fields stay.
type JobChange struct {
	Name, Schedule, Command, Model *string
	Enabled                        *bool
}

// JobState is a copy of a job with whether it runs now.
type JobState struct {
	*Job
	Running bool
}

// Rev identifies what a person sees of a job's definition: it changes when
// one of those fields does, and not when the job runs.
func (j *Job) Rev() string {
	raw, _ := json.Marshal([]any{j.ID, j.Type, j.Name, j.Schedule, j.Command, j.Model, j.Target, j.Enabled, j.OneShot, j.Skills})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:6])
}

// States returns copies of all jobs, safe to read without the scheduler.
func (s *Scheduler) States() []JobState {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]JobState, 0, len(s.jobs))
	for id, j := range s.jobs {
		out = append(out, JobState{snapshotJob(j), s.running[id]})
	}
	return out
}

// NextAfter is when the job comes up next after t; zero when it never does
// or its schedule cannot be read.
func (j *Job) NextAfter(t time.Time) time.Time {
	if j.Type == JobTypeSystem {
		if next, err := NextCrontabFires(j.Schedule, crontabDaemonLocation(), t, 1); err == nil && len(next) > 0 {
			return next[0]
		}
		return time.Time{}
	}
	sched, err := ParseJobSchedule(j.Schedule, j.Type)
	if err != nil {
		return time.Time{}
	}
	return sched.Next(t)
}

// UpdateJob changes a job and returns a copy of the result. rev, when not
// "", must be the job's present Rev.
func (s *Scheduler) UpdateJob(id, rev string, c JobChange) (*Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	job, ok := s.jobs[id]
	switch {
	case !ok:
		return nil, ErrNoJob
	case rev != "" && rev != job.Rev():
		return nil, ErrJobChanged
	}
	next := snapshotJob(job)
	set := func(to *string, v *string) {
		if v != nil {
			*to = *v
		}
	}
	set(&next.Name, c.Name)
	set(&next.Schedule, c.Schedule)
	set(&next.Command, c.Command)
	set(&next.Model, c.Model)
	if c.Enabled != nil {
		next.Enabled = *c.Enabled
	}
	if err := validateJobText(next); err != nil {
		return nil, err
	}
	norm, err := normalizeSchedule(next.Schedule, next.Type)
	if err != nil {
		return nil, err
	}
	next.Schedule = norm
	if next.Rev() == job.Rev() {
		return snapshotJob(job), nil
	}
	moved := next.Schedule != job.Schedule || next.Enabled != job.Enabled
	if moved && next.Enabled && next.NextAfter(time.Now().In(s.location)).IsZero() {
		return nil, fmt.Errorf("that schedule never comes up")
	}
	if moved && job.OneShot && s.running[id] {
		return nil, errors.New("it runs now and is removed when it ends, so there is nothing to reschedule")
	}

	switch {
	case next.Type == JobTypeSystem && next.Enabled:
		err = s.addSystemCrontab(next) // replaces the line it has
	case next.Type == JobTypeSystem && job.Enabled:
		err = s.removeSystemCrontab(next)
	case next.Type == JobTypeGo && moved:
		// The new entry first: a schedule that is refused leaves the old.
		old := job.entryID
		next.entryID, next.NextRun = 0, nil
		if next.Enabled {
			err = s.scheduleGoJob(next)
		}
		if err == nil && old != 0 {
			s.cron.Remove(old)
		}
	}
	if err != nil {
		return nil, err
	}
	*job = *next // the live job keeps its address: a run in progress reports to it
	if err := s.saveJobs(); err != nil {
		return nil, fmt.Errorf("the change is in effect but could not be saved, so a restart undoes it: %w", err)
	}
	return snapshotJob(job), nil
}
