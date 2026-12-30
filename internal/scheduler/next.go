package scheduler

import "time"

// Next returns how many jobs are enabled and the one that runs soonest
// (name "" when none has a time).
func (s *Scheduler) Next() (enabled int, name string, at time.Time) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, j := range s.jobs {
		if !j.Enabled {
			continue
		}
		enabled++
		if j.NextRun == nil || j.NextRun.IsZero() || (!at.IsZero() && !j.NextRun.Before(at)) {
			continue
		}
		if name, at = j.Name, *j.NextRun; name == "" {
			name = j.ID
		}
	}
	return enabled, name, at
}

// JobName returns a job's name, its id when it has none, "" for no such
// job.
func (s *Scheduler) JobName(id string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	j := s.jobs[id]
	switch {
	case j == nil:
		return ""
	case j.Name == "":
		return j.ID
	}
	return j.Name
}
