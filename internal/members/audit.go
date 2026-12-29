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

// auditMaxBytes is the size at which the log is rotated: AuditFile becomes
// AuditFile+".1", ".1" becomes ".2", up to auditGenerations kept, so the
// log is bounded (about 60 MiB) and still holds weeks of history.
const (
	auditMaxBytes    = 10 << 20
	auditGenerations = 5
)

// Refusal lines (tool_refused, turn_refused, ingress_refused) are what a
// member can produce at will, so each member gets at most
// refusalBurst of them per refusalWindow; the rest are counted and written
// as one refusals_suppressed line when the window allows again. A member
// therefore cannot flush the log's history.
const (
	refusalBurst  = 30
	refusalWindow = time.Minute
)

// Audit event names.
const (
	EventTurnStart      = "turn_start"
	EventTurnEnd        = "turn_end"
	EventTurnRefused    = "turn_refused"
	EventTool           = "tool"
	EventToolRefused    = "tool_refused"
	EventIngressRefused = "ingress_refused"
	EventSuppressed     = "refusals_suppressed"
	// EventMemoryWrite is a change to the member's own memory (a note, the
	// profile, a Brain entry): Tool names the tool, Action what it did
	// ("notes.write", "brain.store"), Bytes the size written. Never the
	// note name, key or content.
	EventMemoryWrite = "memory_write"
	// EventSharedWrite is a change to the household space (phase 3):
	// Principal is the author, Action what was done ("shared.create",
	// "shared.delete"), Item the item id, Bytes the size written. Never
	// the title or text.
	EventSharedWrite = "shared_write"
	// EventRelay is one Relay outcome (phase 3): Principal the sender, To
	// the recipient, Bytes the message length, Action "relay.requested",
	// "relay.delivered" or "relay.refused" with Reason. Never the text.
	EventRelay = "relay"
	// EventEntity is one home device decision for a member (phase 4):
	// Item the entity id, Action the command, Tier its tier, Channel
	// "tap" or "agent", Reason the outcome ("ok", "needs_confirm",
	// "needs_approval", a refusal code). Never a command value.
	EventEntity = "entity"
	// EventAreaGrant is an area grant newly covering a device (phase 4):
	// Item the entity id, Action the area id. For the owner's review: a
	// device moved into a granted area is now the member's to control.
	EventAreaGrant = "area_grant_covers"
	// EventCamera is a member's camera request the owner would want to
	// know of: Item the camera id, Action "live" (a live view opened) or
	// "detections" (they looked back at what the cameras saw;
	// stills and the list are not logged, a tile asks every few seconds),
	// "play" (recorded video) or "clip" (a part of it saved), Reason "ok" or why it was refused ("off": no cameras or recordings switch).
	EventCamera = "camera"
	// EventPluginConsent is a member's own answer about a plugin that
	// keeps records for them: Item the plugin, Action "accept",
	// "withdraw" or "delete" (their copy's files), Channel the client.
	// Action "sign_in" is a run of the plugin's sign-in tool for them;
	// neither what they sent nor the answer is recorded.
	EventPluginConsent = "plugin_consent"
	// EventReminder is a member's reminder or scheduled task: Item its
	// number, Action "set", "delete", "sent" or "failed", Tier "task" for
	// one the assistant works on. Never its text.
	EventReminder = "reminder"
	// EventTileRefresh is a timed refresh of a tile on a member's home
	// screen: Item the tile's id, Action sent or failed.
	EventTileRefresh = "tile_refresh"

	// EventInvite is a device that exchanged an invite for the member's
	// token (Action "used").
	EventInvite = "invite"
)

// isRefusal reports whether e is a line a member can produce at will: a
// refusal, or any device decision other than one that ran (a member can
// tap an ungranted control in a loop), so it counts toward the per-member
// refusal budget.
func isRefusal(e Event) bool {
	switch e.Event {
	case EventToolRefused, EventTurnRefused, EventIngressRefused:
		return true
	case EventEntity, EventCamera:
		return e.Reason != "ok"
	}
	return false
}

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
	Action     string    `json:"action,omitempty"`
	Item       string    `json:"item,omitempty"`
	To         string    `json:"to,omitempty"`
	Bytes      int       `json:"bytes,omitempty"`
	OK         *bool     `json:"ok,omitempty"`
	Reason     string    `json:"reason,omitempty"`
	Tokens     int       `json:"tokens,omitempty"`
	Tier       string    `json:"tier,omitempty"`
	Count      int       `json:"count,omitempty"` // refusals_suppressed: how many
	CostUSD    float64   `json:"cost_usd,omitempty"`
	DurationMS int64     `json:"duration_ms,omitempty"`
}

// Bool returns a pointer for Event.OK.
func Bool(b bool) *bool { return &b }

// Auditor appends events to the audit log. A nil *Auditor does nothing.
type Auditor struct {
	path string
	mu   sync.Mutex
	// refusals tracks the refusal-line budget per principal.
	refusals map[string]*refusalBudget
}

type refusalBudget struct {
	windowStart time.Time
	written     int
	suppressed  int
}

// NewAuditor returns an auditor writing <logsDir>/principals.jsonl. The
// file is created on the first event, so an install without members never
// gets one.
func NewAuditor(logsDir string) *Auditor {
	return &Auditor{path: filepath.Join(logsDir, AuditFile), refusals: map[string]*refusalBudget{}}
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
	a.mu.Lock()
	defer a.mu.Unlock()
	var lines [][]byte
	if isRefusal(e) {
		b := a.refusals[e.Principal]
		if b == nil {
			b = &refusalBudget{}
			a.refusals[e.Principal] = b
		}
		if e.Time.Sub(b.windowStart) >= refusalWindow {
			if b.suppressed > 0 {
				sup, err := json.Marshal(Event{Time: e.Time, Event: EventSuppressed, Principal: e.Principal, Count: b.suppressed})
				if err == nil {
					lines = append(lines, sup)
				}
			}
			b.windowStart, b.written, b.suppressed = e.Time, 0, 0
		}
		if b.written >= refusalBurst {
			b.suppressed++
			return nil
		}
		b.written++
	}
	line, err := json.Marshal(e)
	if err != nil {
		return err
	}
	lines = append(lines, line)
	if err := os.MkdirAll(filepath.Dir(a.path), 0o700); err != nil {
		return err
	}
	size := 0
	for _, l := range lines {
		size += len(l) + 1
	}
	if info, err := os.Stat(a.path); err == nil && info.Size()+int64(size) > auditMaxBytes {
		if err := a.rotateLocked(); err != nil {
			return err
		}
	}
	f, err := os.OpenFile(a.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	var werr error
	for _, l := range lines {
		if _, werr = f.Write(append(l, '\n')); werr != nil {
			break
		}
	}
	cerr := f.Close()
	if werr != nil {
		return werr
	}
	return cerr
}

// rotateLocked shifts the generations up by one, dropping the oldest.
func (a *Auditor) rotateLocked() error {
	_ = os.Remove(fmt.Sprintf("%s.%d", a.path, auditGenerations))
	for i := auditGenerations - 1; i >= 1; i-- {
		from := fmt.Sprintf("%s.%d", a.path, i)
		if _, err := os.Stat(from); err == nil {
			if err := os.Rename(from, fmt.Sprintf("%s.%d", a.path, i+1)); err != nil {
				return fmt.Errorf("rotate member audit log: %w", err)
			}
		}
	}
	if err := os.Rename(a.path, a.path+".1"); err != nil {
		return fmt.Errorf("rotate member audit log: %w", err)
	}
	return nil
}

// ReadAudit returns the events in path (and its rotated generations, oldest
// first) whose principal is id, or every event when id is "". A missing
// file is no events; malformed lines are skipped.
func ReadAudit(path, id string) ([]Event, error) {
	var out []Event
	paths := make([]string, 0, auditGenerations+1)
	for i := auditGenerations; i >= 1; i-- {
		paths = append(paths, fmt.Sprintf("%s.%d", path, i))
	}
	for _, p := range append(paths, path) {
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
