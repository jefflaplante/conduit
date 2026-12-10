package housekeeping

import (
	"encoding/json"
	"path/filepath"
	"time"

	"conduit/internal/logrotate"
)

// The deletion audit: every deletion a task makes is one line in
// <data_dir>/logs/housekeeping.jsonl, by id, never content. The run
// history keeps only counts. Destructive tasks run under the housekeeping
// lease, so one process writes the file at a time; within a process the
// Writer's mutex serializes writers and rotation.

// Deletion audit file and bounds: audit files keep the longest history.
const (
	DeletionLogFile        = "housekeeping.jsonl"
	DeletionLogMaxBytes    = 10 << 20
	DeletionLogGenerations = 10
	// maxIDsPerLine splits a large deletion over several lines.
	maxIDsPerLine = 1000
)

// DeletionRecord is one line of the deletion audit.
type DeletionRecord struct {
	Time    time.Time `json:"time"`
	Task    string    `json:"task"`
	Trigger Trigger   `json:"trigger"`
	Holder  string    `json:"holder"`
	Kind    string    `json:"kind"`
	Count   int       `json:"count"`
	IDs     []string  `json:"ids"`
}

// DeletionLog writes the deletion audit.
type DeletionLog struct{ w *logrotate.Writer }

// NewDeletionLog writes to <logsDir>/housekeeping.jsonl.
func NewDeletionLog(logsDir string) *DeletionLog {
	return &DeletionLog{w: logrotate.New(filepath.Join(logsDir, DeletionLogFile), DeletionLogMaxBytes, DeletionLogGenerations)}
}

// Path is the live file.
func (l *DeletionLog) Path() string { return l.w.Path }

// Write appends the deletions of one run.
func (l *DeletionLog) Write(run Run, dels []Deletion) error {
	var buf []byte
	for _, d := range dels {
		for start := 0; start < len(d.IDs); start += maxIDsPerLine {
			end := min(start+maxIDsPerLine, len(d.IDs))
			b, err := json.Marshal(DeletionRecord{
				Time: run.Finished.UTC(), Task: run.Task, Trigger: run.Trigger, Holder: run.Holder,
				Kind: d.Kind, Count: end - start, IDs: d.IDs[start:end],
			})
			if err != nil {
				return err
			}
			buf = append(append(buf, b...), '\n')
		}
	}
	if len(buf) == 0 {
		return nil
	}
	return l.w.Append(buf)
}
