package members

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// AuditFile is the member audit log under <data_dir>/logs (design 5.8).
const AuditFile = "principals.jsonl"

// auditMaxBytes is the size at which the log is rotated to AuditFile+".1"
// (one generation kept), so it cannot grow without bound.
const auditMaxBytes = 10 << 20

// Audit event names.
const (
	EventTurnStart      = "turn_start"
	EventTurnEnd        = "turn_end"
	EventTurnRefused    = "turn_refused"
	EventTool           = "tool"
	EventToolRefused    = "tool_refused"
	EventIngressRefused = "ingress_refused"
)

// Event is one audit line. It holds metadata only, never message text or
// tool arguments: the owner reads this file and members are told it exists.
type Event struct {
	Time       time.Time `json:"time"`
	Event      string    `json:"event"`
	Principal  string    `json:"principal"`
	SessionKey string    `json:"session_key,omitempty"`
	Channel    string    `json:"channel,omitempty"`
	Model      string    `json:"model,omitempty"`
	Tool       string    `json:"tool,omitempty"`
	OK         *bool     `json:"ok,omitempty"`
	Reason     string    `json:"reason,omitempty"`
	Tokens     int       `json:"tokens,omitempty"`
	CostUSD    float64   `json:"cost_usd,omitempty"`
	DurationMS int64     `json:"duration_ms,omitempty"`
}

// Bool returns a pointer for Event.OK.
func Bool(b bool) *bool { return &b }

// Auditor appends events to the audit log. A nil *Auditor does nothing.
type Auditor struct {
	path string
	mu   sync.Mutex
}

// NewAuditor returns an auditor writing <logsDir>/principals.jsonl. The
// file is created on the first event, so an install without members never
// gets one.
func NewAuditor(logsDir string) *Auditor {
	return &Auditor{path: filepath.Join(logsDir, AuditFile)}
}

// Path returns the log path.
func (a *Auditor) Path() string { return a.path }

// Record appends e (Time defaults to now). Errors are returned for the
// caller to log; an audit failure never blocks a turn.
func (a *Auditor) Record(e Event) error {
	if a == nil {
		return nil
	}
	if e.Time.IsZero() {
		e.Time = time.Now().UTC()
	}
	line, err := json.Marshal(e)
	if err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(a.path), 0o700); err != nil {
		return err
	}
	if info, err := os.Stat(a.path); err == nil && info.Size()+int64(len(line))+1 > auditMaxBytes {
		if err := os.Rename(a.path, a.path+".1"); err != nil {
			return fmt.Errorf("rotate member audit log: %w", err)
		}
	}
	f, err := os.OpenFile(a.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.Write(append(line, '\n'))
	cerr := f.Close()
	if werr != nil {
		return werr
	}
	return cerr
}

// ReadAudit returns the events in path (and its rotated generation, oldest
// first) whose principal is id, or every event when id is "". A missing
// file is no events; malformed lines are skipped.
func ReadAudit(path, id string) ([]Event, error) {
	var out []Event
	for _, p := range []string{path + ".1", path} {
		f, err := os.Open(p)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		evs, err := readEvents(f, id)
		f.Close()
		if err != nil {
			return nil, err
		}
		out = append(out, evs...)
	}
	return out, nil
}

func readEvents(r io.Reader, id string) ([]Event, error) {
	var out []Event
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		var e Event
		if json.Unmarshal(sc.Bytes(), &e) != nil {
			continue
		}
		if id == "" || e.Principal == id {
			out = append(out, e)
		}
	}
	return out, sc.Err()
}
