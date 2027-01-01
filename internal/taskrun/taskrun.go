// Package taskrun keeps what a multi-step turn is working on: the agent's
// task list, the steps it took, the files it changed and the last check it
// ran (docs/task-runs.md). The tool loop writes it, the Tasks tool edits the
// list, the turn pipeline saves what is unfinished with the session, and
// clients are shown it. Standard library only.
package taskrun

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Status is where one task stands.
type Status string

const (
	Pending Status = "pending"
	Doing   Status = "doing"
	Done    Status = "done"
	// Blocked is a task the agent cannot finish; Note says why.
	Blocked Status = "blocked"
	// Dropped is a task that turned out not to be needed.
	Dropped Status = "dropped"
)

// ParseStatus reads a status a model wrote, with the words models commonly
// use for the same thing.
func ParseStatus(s string) (Status, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "pending", "todo", "open", "not_started":
		return Pending, true
	case "doing", "in_progress", "in progress", "active", "started":
		return Doing, true
	case "done", "completed", "complete", "finished":
		return Done, true
	case "blocked", "failed":
		return Blocked, true
	case "dropped", "skipped", "cancelled", "canceled":
		return Dropped, true
	}
	return "", false
}

// Open reports a task that still has to be worked on.
func (s Status) Open() bool { return s == Pending || s == Doing }

// Task is one item of the list.
type Task struct {
	Text   string `json:"text"`
	Status Status `json:"status"`
	Note   string `json:"note,omitempty"`
}

// Limits of a list and of what is kept of a run.
const (
	MaxTasks    = 20
	maxTaskText = 200
	maxNote     = 300
	maxSteps    = 40
	maxFiles    = 30
)

// Step is one tool call as the run shows it. Summary has credentials
// removed by the caller.
type Step struct {
	Tool    string    `json:"tool"`
	Summary string    `json:"summary,omitempty"`
	OK      bool      `json:"ok"`
	Err     string    `json:"err,omitempty"`
	At      time.Time `json:"at"`
}

// Snapshot is a copy of a run at one moment.
type Snapshot struct {
	Tasks     []Task    `json:"tasks,omitempty"`
	StartedAt time.Time `json:"started_at"`
	// Round counts rounds of tool calls; MaxRounds is where the circuit
	// breaker stops the run.
	Round     int `json:"round"`
	MaxRounds int `json:"max_rounds,omitempty"`
	// Current is the tool running now, "" between tools.
	Current string `json:"current,omitempty"`
	Steps   []Step `json:"steps,omitempty"`
	// StepCount is every step taken; Steps holds the last of them.
	StepCount int      `json:"step_count"`
	Files     []string `json:"files,omitempty"`
	Check     string   `json:"check,omitempty"`
	CheckOK   bool     `json:"check_ok,omitempty"`
	// Stopped is why the breaker ended the run, "" when it did not.
	Stopped string `json:"stopped,omitempty"`
}

// Run is one turn's work. A nil *Run accepts every call and does nothing.
type Run struct {
	mu      sync.Mutex
	s       Snapshot
	touched bool // the list was written in this turn
	changed func()
	earlier string // what an interrupted turn before this one left
	idle    int    // turns in a row that left a carried list alone
}

// New starts a run with the open tasks a former turn left.
func New(tasks []Task, earlier string) *Run {
	return &Run{s: Snapshot{StartedAt: time.Now(), Tasks: append([]Task(nil), tasks...)}, earlier: earlier}
}

// OnChange sets what is called, outside the run's lock, after every change.
func (r *Run) OnChange(f func()) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.changed = f
	r.mu.Unlock()
}

func (r *Run) update(f func()) {
	if r == nil {
		return
	}
	r.mu.Lock()
	f()
	changed := r.changed
	r.mu.Unlock()
	if changed != nil {
		changed()
	}
}

// Snapshot copies the run.
func (r *Run) Snapshot() Snapshot {
	if r == nil {
		return Snapshot{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.s
	s.Tasks = append([]Task(nil), r.s.Tasks...)
	s.Steps = append([]Step(nil), r.s.Steps...)
	s.Files = append([]string(nil), r.s.Files...)
	return s
}

// SetTasks replaces the list. The first open task becomes the current one
// when none is marked.
func (r *Run) SetTasks(tasks []Task) error {
	if r == nil {
		return fmt.Errorf("no task list in this turn")
	}
	if len(tasks) > MaxTasks {
		return fmt.Errorf("at most %d tasks; group smaller steps under one", MaxTasks)
	}
	out := make([]Task, 0, len(tasks))
	for i, t := range tasks {
		t.Text, t.Note = oneLine(t.Text, maxTaskText), oneLine(t.Note, maxNote)
		if t.Text == "" {
			return fmt.Errorf("task %d has no text", i+1)
		}
		if t.Status == "" {
			t.Status = Pending
		}
		out = append(out, t)
	}
	startNext(out)
	r.update(func() { r.s.Tasks = out; r.touched = true })
	return nil
}

// SetStatus moves task n (1 is the first). Finishing the current task makes
// the next open one current.
func (r *Run) SetStatus(n int, st Status, note string) error {
	if r == nil {
		return fmt.Errorf("no task list in this turn")
	}
	var err error
	r.update(func() {
		if n < 1 || n > len(r.s.Tasks) {
			err = fmt.Errorf("no task %d; the list has %d", n, len(r.s.Tasks))
			return
		}
		if st == Blocked && strings.TrimSpace(note) == "" {
			err = fmt.Errorf("a blocked task needs a note that says why")
			return
		}
		if st == Doing {
			for i := range r.s.Tasks {
				if r.s.Tasks[i].Status == Doing {
					r.s.Tasks[i].Status = Pending
				}
			}
		}
		t := &r.s.Tasks[n-1]
		t.Status = st
		if note != "" {
			t.Note = oneLine(note, maxNote)
		}
		startNext(r.s.Tasks)
		r.touched = true
	})
	return err
}

func startNext(tasks []Task) {
	for _, t := range tasks {
		if t.Status == Doing {
			return
		}
	}
	for i := range tasks {
		if tasks[i].Status == Pending {
			tasks[i].Status = Doing
			return
		}
	}
}

// Touched reports whether this turn wrote the list. A list only carried
// over from an earlier turn does not hold this turn to it.
func (r *Run) Touched() bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.touched
}

// SetRound notes the round being run and the breaker's limit.
func (r *Run) SetRound(round, limit int) {
	r.update(func() { r.s.Round, r.s.MaxRounds = round, limit })
}

// Begin notes the tool that runs now.
func (r *Run) Begin(what string) {
	r.update(func() { r.s.Current = oneLine(what, maxTaskText) })
}

// AddStep records a finished call.
func (r *Run) AddStep(st Step) {
	r.update(func() {
		if st.At.IsZero() {
			st.At = time.Now()
		}
		r.s.Current = ""
		r.s.StepCount++
		r.s.Steps = append(r.s.Steps, st)
		if n := len(r.s.Steps); n > maxSteps {
			r.s.Steps = append([]Step(nil), r.s.Steps[n-maxSteps:]...)
		}
	})
}

// AddFile records a changed file, newest last.
func (r *Run) AddFile(path string) {
	r.update(func() {
		for i, f := range r.s.Files {
			if f == path {
				r.s.Files = append(append(r.s.Files[:i:i], r.s.Files[i+1:]...), path)
				return
			}
		}
		r.s.Files = append(r.s.Files, path)
		if n := len(r.s.Files); n > maxFiles {
			r.s.Files = append([]string(nil), r.s.Files[n-maxFiles:]...)
		}
	})
}

// SetCheck records the last test, build or lint command.
func (r *Run) SetCheck(cmd string, ok bool) {
	r.update(func() { r.s.Check, r.s.CheckOK = oneLine(cmd, maxTaskText), ok })
}

// Stop records why the breaker ended the run.
func (r *Run) Stop(reason string) { r.update(func() { r.s.Stopped = reason; r.s.Current = "" }) }

// OpenTasks returns the numbers of the tasks still to be done.
func (s Snapshot) OpenTasks() []int {
	var out []int
	for i, t := range s.Tasks {
		if t.Status.Open() {
			out = append(out, i+1)
		}
	}
	return out
}

// FinishedTasks counts the tasks that need no more work.
func (s Snapshot) FinishedTasks() int { return len(s.Tasks) - len(s.OpenTasks()) }

var marks = map[Status]string{Pending: "[ ]", Doing: "[>]", Done: "[x]", Blocked: "[!]", Dropped: "[-]"}

// RenderTasks is the list as the model reads it.
func RenderTasks(tasks []Task) string {
	var b strings.Builder
	for i, t := range tasks {
		if i > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "%d. %s %s", i+1, marks[t.Status], t.Text)
		if t.Note != "" {
			b.WriteString(" (" + t.Note + ")")
		}
	}
	return b.String()
}

// handoffSteps is how many of the last steps a hand-off names.
const handoffSteps = 15

// Record describes the work of a run that did not end normally, for the
// turn that picks it up. "" when no tool ran.
func (s Snapshot) Record() string {
	if s.StepCount == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "It ran %d tool calls.", s.StepCount)
	if len(s.Files) > 0 {
		b.WriteString("\nFiles changed: " + strings.Join(s.Files, ", "))
	}
	if s.Check != "" {
		b.WriteString("\nLast check: `" + s.Check + "` " + okWord(s.CheckOK))
	}
	steps := s.Steps
	if len(steps) > handoffSteps {
		steps = steps[len(steps)-handoffSteps:]
	}
	b.WriteString("\nLast calls:")
	for _, st := range steps {
		b.WriteString("\n- " + strings.TrimSpace(st.Tool+" "+st.Summary) + " " + okWord(st.OK))
		if st.Err != "" {
			b.WriteString(": " + st.Err)
		}
	}
	return b.String()
}

func okWord(ok bool) string {
	if ok {
		return "ok"
	}
	return "FAILED"
}

// OpenWork is the text that tells a new turn what earlier ones left: an
// open task list and the record of an interrupted run. "" when nothing.
func (r *Run) OpenWork() string {
	if r == nil {
		return ""
	}
	s := r.Snapshot()
	r.mu.Lock()
	earlier, touched := r.earlier, r.touched
	r.mu.Unlock()
	if touched {
		return ""
	}
	var parts []string
	if len(s.OpenTasks()) > 0 {
		parts = append(parts, "Your task list from earlier in this conversation is still open:\n"+RenderTasks(s.Tasks))
	}
	if earlier != "" {
		parts = append(parts, "Conduit's record of your last run, which was cut off before it could report:\n"+earlier)
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, "\n\n") +
		"\n\nWhen the user wants this continued, pick it up from here and check the current state first instead of starting over. When the message is about something else, just answer it."
}

// Saved is the form kept with the session.
type Saved struct {
	Tasks  []Task `json:"tasks,omitempty"`
	Record string `json:"record,omitempty"`
	// Idle counts the turns in a row that did not touch the list.
	Idle int `json:"idle,omitempty"`
}

// maxIdleTurns is how many turns an open list survives untouched: by then
// the conversation has moved on.
const maxIdleTurns = 4

// Save returns what the next turn needs, "" when nothing is left: open
// tasks, and with interrupted the record of this run.
func (r *Run) Save(interrupted bool) string {
	if r == nil {
		return ""
	}
	s := r.Snapshot()
	r.mu.Lock()
	earlier, idle := r.earlier, r.idle+1
	if r.touched {
		idle = 0
	}
	r.mu.Unlock()
	var v Saved
	if len(s.OpenTasks()) > 0 && idle < maxIdleTurns {
		v.Tasks, v.Idle = s.Tasks, idle
	}
	if interrupted {
		v.Record = s.Record()
		if v.Record == "" { // it did nothing: keep what the one before left
			v.Record = earlier
		}
	}
	if len(v.Tasks) == 0 && v.Record == "" {
		return ""
	}
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(b)
}

// Load starts a run from Save's text. Unreadable text is a fresh run.
func Load(saved string) *Run {
	var v Saved
	if saved == "" || json.Unmarshal([]byte(saved), &v) != nil {
		v = Saved{}
	}
	r := New(v.Tasks, v.Record)
	r.idle = v.Idle
	return r
}

type runKey struct{}

// With puts the turn's run on ctx.
func With(ctx context.Context, r *Run) context.Context { return context.WithValue(ctx, runKey{}, r) }

// From is the run on ctx, nil when there is none.
func From(ctx context.Context) *Run {
	r, _ := ctx.Value(runKey{}).(*Run)
	return r
}

func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}
