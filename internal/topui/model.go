// Package topui is the screen of `conduit top` (docs/top.md): htop for the
// gateway. It draws internal/top snapshots, and asks for the stop of a turn
// and for changes to the scheduled jobs (jobs.go, jobform.go) and their
// failures (failures.go), the core files
// (edit.go), the providers and aliases (extra.go, fieldform.go), the skills
// (skills.go) and what is wrong with a service or plugin (health.go). The command reads over the gateway's control socket; the
// gateway's own terminal (/top over SSH) reads in process.
package topui

import (
	"context"
	"io"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"conduit/internal/top"
)

// Source is the gateway.
type Source interface {
	Snapshot(ctx context.Context) (top.Snapshot, error)
	// Stop stops the named turn while it is still running, and says how
	// many sub-agents stopped with it.
	Stop(ctx context.Context, session, turn string) (subAgents int, err error)
	// Job does one thing to a scheduled job and returns it as it is then.
	Job(ctx context.Context, req top.JobRequest) (top.Job, error)
	// Failure does one thing to a failure of a job and returns it.
	Failure(ctx context.Context, req top.FailureRequest) (top.JobFailure, error)
	// File does one thing about the core markdown files: the list, or the
	// one file it is about.
	File(ctx context.Context, req top.FileRequest) ([]top.File, error)
	// AI does the same for the model providers and aliases.
	AI(ctx context.Context, req top.AIRequest) ([]top.AIEntry, error)
	// Skill does the same for the skills.
	Skill(ctx context.Context, req top.SkillRequest) ([]top.Skill, error)
	// Fix does one of the fixes offered for a service or a plugin. One
	// that takes long is answered while it still runs.
	Fix(ctx context.Context, req top.FixRequest) (top.FixResult, error)
}

// Options set up a screen.
type Options struct {
	// Interval is the time between snapshots, 0 = one second.
	Interval time.Duration
	// NoStop, when set, is why nothing is stopped or changed here.
	NoStop string
}

// Msg is a message for this screen only.
type Msg interface{ topMsg() }

type snapMsg struct {
	snap top.Snapshot
	err  error
}
type tickMsg struct{ round int }
type stopMsg struct {
	name string
	subs int
	err  error
}

func (snapMsg) topMsg() {}
func (tickMsg) topMsg() {}
func (stopMsg) topMsg() {}

const (
	viewTurns = iota
	viewProcs
	viewModels
	viewPlugins
	viewServices
	viewJobs
	viewFiles
	viewAI
	viewFailed
	viewSkills
	viewCount
)

type boxKind int

const (
	boxNone boxKind = iota
	boxDetail
	boxHelp
)

// listState is where one view's list stands. The selection is a row's id,
// so it stays on its row while others come and go.
type listState struct {
	id  string
	idx int
	// by is the title of the column it is sorted by, "" = its own order,
	// and col that column's place in a row. high says that it starts with
	// the highest by itself, flip that S turned it round.
	by         string
	col        int
	high, flip bool
}

// stopAsk is a stop waiting for its yes.
type stopAsk struct {
	session, turn, name string
	subs, queued        int
}

// Model is the screen.
type Model struct {
	src  Source
	o    Options
	p    *painter
	w, h int

	snap     top.Snapshot
	have     bool
	at       time.Time // of snap, by this side's clock
	err      error
	round    int
	asking   bool
	paused   bool
	done     bool
	view     int
	lists    [viewCount]listState
	flat     bool
	filter   string
	typing   bool
	box      boxKind
	boxID    string
	stop     *stopAsk
	jobAsk   *jobAsk
	form     *jobForm
	files    []top.File
	filesAt  fetched
	file     *fileEdit
	ai       []top.AIEntry
	aiAt     fetched
	aiForm   *fieldForm
	skills   []top.Skill
	skillsAt fetched
	skillAsk *skillAsk
	fixAsk   *fixAsk
	scroll   int // of the open service or plugin
	aiAsk    *top.AIEntry
	whole    top.Job        // the job in the detail box with all of its prompt
	failure  top.JobFailure // the failure in the detail box, whole
	noteForm *noteForm
	note     string
	noteBad  bool
	noteEnd  time.Time
	now      func() time.Time
}

// New returns a screen; a nil renderer is the default one.
func New(src Source, r *lipgloss.Renderer, o Options) Model {
	if r == nil {
		r = lipgloss.DefaultRenderer()
	}
	if o.Interval <= 0 {
		o.Interval = time.Second
	}
	return Model{src: src, o: o, p: &painter{r: r, styles: map[ink]lipgloss.Style{}}, w: 120, h: 32, now: time.Now}
}

// Done reports that the person closed the screen.
func (m Model) Done() bool { return m.done }

// Init asks for the first snapshot.
func (m Model) Init() tea.Cmd { return m.ask() }

const askTimeout = 5 * time.Second

func (m Model) ask() tea.Cmd {
	src := m.src
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), askTimeout)
		defer cancel()
		s, err := src.Snapshot(ctx)
		return snapMsg{s, err}
	}
}

func (m Model) tick() tea.Cmd {
	n := m.round
	return tea.Tick(m.o.Interval, func(time.Time) tea.Msg { return tickMsg{n} })
}

func (m *Model) say(s string, bad bool) {
	m.note, m.noteBad, m.noteEnd = s, bad, m.now().Add(6*time.Second)
}

// Update handles a message.
func (m Model) Update(msg tea.Msg) (Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.w, m.h = msg.Width, msg.Height
	case snapMsg:
		m.asking = false
		m.err = msg.err
		if msg.err == nil && !m.paused {
			m.snap, m.have, m.at = msg.snap, true, m.now()
		}
		if m.paused {
			return m, nil
		}
		m.round++
		return m, tea.Batch(m.tick(), m.extra(), m.followFailure())
	case tickMsg:
		if msg.round != m.round || m.paused || m.asking || m.done {
			return m, nil
		}
		m.asking = true
		return m, m.ask()
	case stopMsg:
		switch {
		case msg.err != nil:
			m.say("Not stopped: "+msg.err.Error(), true)
		case msg.subs > 0:
			m.say("Stopped "+msg.name+" and "+plural(msg.subs, "sub-agent", "sub-agents")+".", false)
		default:
			m.say("Stopped "+msg.name+".", false)
		}
	case jobMsg:
		return m.jobDone(msg)
	case failureMsg:
		return m.failureDone(msg), nil
	case filesMsg:
		if msg.req.Action != top.EditList {
			m.filesAt.stale = msg.req.Action == top.EditSave
			m = m.fileDone(msg)
			return m, m.extra()
		}
		m.filesAt.answered(m.now(), msg.err)
		if msg.err == nil {
			m.files = msg.files
		}
		return m, m.extra()
	case aiMsg:
		m = m.aiDone(msg)
		return m, m.extra()
	case skillMsg:
		m, cmd := m.skillDone(msg)
		return m, tea.Batch(cmd, m.extra())
	case fixMsg:
		return m.fixDone(msg), nil
	case tea.KeyMsg:
		next, cmd := m.key(msg)
		return next, tea.Batch(cmd, next.extra())
	}
	return m, nil
}

func (m Model) key(k tea.KeyMsg) (Model, tea.Cmd) {
	s := k.String()
	if s == "ctrl+c" {
		m.done = true
		return m, nil
	}
	if m.stop != nil {
		return m.stopKey(s)
	}
	if m.jobAsk != nil {
		return m.jobAskKey(s)
	}
	if m.form != nil {
		return m.formKey(k)
	}
	if m.noteForm != nil {
		return m.noteKey(k)
	}
	if m.file != nil {
		return m.fileKey(k)
	}
	if m.aiAsk != nil {
		return m.aiAskKey(s)
	}
	if m.skillAsk != nil {
		return m.skillAskKey(s)
	}
	if m.fixAsk != nil {
		return m.fixAskKey(s)
	}
	if m.aiForm != nil {
		return m.aiFormKey(k)
	}
	if m.typing {
		return m.filterKey(k), nil
	}
	if m.view == viewFiles && m.box == boxNone {
		if next, cmd, ok := m.filesKey(s); ok {
			return next, cmd
		}
	}
	if m.view == viewSkills && m.box == boxNone {
		if next, cmd, ok := m.skillKey(s); ok {
			return next, cmd
		}
	}
	if (m.view == viewServices || m.view == viewPlugins) && m.box != boxHelp {
		if next, cmd, ok := m.healthKey(s); ok {
			return next, cmd
		}
	}
	if m.view == viewAI && m.box != boxHelp {
		if next, cmd, ok := m.aiKey(s); ok {
			return next, cmd
		}
	}
	if m.view == viewJobs && m.box != boxHelp {
		if next, cmd, ok := m.jobKey(s); ok {
			return next, cmd
		}
	}
	if m.view == viewFailed && m.box != boxHelp {
		if next, cmd, ok := m.failureKey(s); ok {
			return next, cmd
		}
	}
	if m.box != boxNone {
		switch s {
		case "esc", "q", "enter", "?":
			m.box = boxNone
			return m, nil
		case "x":
		default:
			return m, nil
		}
	}
	l := &m.lists[m.view]
	switch s {
	case "q", "f10":
		m.done = true
	case "esc":
		if m.filter == "" {
			m.done = true
		}
		m.filter = ""
	case "1", "2", "3", "4", "5", "6", "7", "8", "9":
		m.view = int(s[0] - '1')
	case "0":
		m.view = viewSkills
	case "tab", "right", "l":
		m.view = (m.view + 1) % viewCount
	case "shift+tab", "left", "h":
		m.view = (m.view + viewCount - 1) % viewCount
	case "up", "k":
		m.move(-1)
	case "down", "j":
		m.move(1)
	case "pgup", "ctrl+b":
		m.move(-10)
	case "pgdown", "ctrl+f", " ":
		m.move(10)
	case "home", "g":
		m.move(-1 << 20)
	case "end", "G":
		m.move(1 << 20)
	case "/":
		m.typing = true
	case "s":
		m.nextSort(m.rows())
	case "S":
		if l.by == "" {
			m.nextSort(m.rows())
		} else {
			l.flip = !l.flip
		}
	case "t":
		if l.by != "" {
			l.by, m.flat = "", false
		} else {
			m.flat = !m.flat
		}
	case "p":
		m.paused = !m.paused
		if !m.paused {
			m.round++
			m.asking = true
			return m, m.ask()
		}
	case "enter":
		if r, _, ok := m.selected(); ok {
			m.box, m.boxID, m.scroll = boxDetail, r.id, 0
			if m.view == viewJobs {
				m.whole = top.Job{}
				return m, m.askJob(top.JobRequest{ID: r.id, Action: top.JobGet}, "", false)
			}
			if m.view == viewFailed {
				m.failure = top.JobFailure{}
				return m, m.askFailure(top.FailureRequest{ID: r.id, Action: top.FailureGet}, "")
			}
		}
	case "?", "f1":
		m.box = boxHelp
	case "x", "f9":
		m.askStop()
	}
	return m, nil
}

func (m Model) filterKey(k tea.KeyMsg) Model {
	switch k.Type {
	case tea.KeyEnter:
		m.typing = false
	case tea.KeyEsc:
		m.typing, m.filter = false, ""
	case tea.KeyBackspace:
		if r := []rune(m.filter); len(r) > 0 {
			m.filter = string(r[:len(r)-1])
		}
	case tea.KeyRunes, tea.KeySpace:
		if len(m.filter) < 60 {
			m.filter += string(k.Runes)
		}
	}
	return m
}

// move takes the selection n rows down.
func (m *Model) move(n int) {
	rows := m.rows()
	_, at, ok := m.selected()
	if !ok {
		return
	}
	step := 1
	if n < 0 {
		step, n = -1, -n
	}
	for i := at + step; i >= 0 && i < len(rows) && n > 0; i += step {
		if rows[i].divider == "" {
			at = i
			n--
		}
	}
	m.lists[m.view].id, m.lists[m.view].idx = rows[at].id, at
}

// selected is the row under the cursor: the one chosen, or once that is
// gone the one in its place.
func (m Model) selected() (row, int, bool) { return pick(m.rows(), m.lists[m.view]) }

func pick(rows []row, l listState) (row, int, bool) {
	for i, r := range rows {
		if r.id == l.id && r.divider == "" && l.id != "" {
			return r, i, true
		}
	}
	for i := min(l.idx, len(rows)-1); i >= 0; i-- {
		if rows[i].divider == "" {
			return rows[i], i, true
		}
	}
	for i, r := range rows {
		if r.divider == "" {
			return r, i, true
		}
	}
	return row{}, 0, false
}

// askStop puts the question for the turn under the cursor.
func (m *Model) askStop() {
	if m.o.NoStop != "" {
		m.say(m.o.NoStop, true)
		return
	}
	turn := ""
	if m.view == viewTurns && m.box == boxDetail {
		turn = m.boxID
	} else if r, _, ok := m.selected(); ok {
		turn = r.turn
	}
	if turn == "" {
		m.say("x stops a turn: choose one under Turns, or a process that a turn started.", true)
		return
	}
	for _, t := range m.snap.Turns {
		if t.ID != turn {
			continue
		}
		if t.State == top.StateQueued {
			m.say("This message has not started. It goes when the turn in front of it is stopped.", true)
			return
		}
		a := &stopAsk{session: t.Session, turn: t.ID, name: t.Name, subs: len(m.below(t.Session))}
		for _, q := range m.snap.Turns {
			if q.Session == t.Session && q.ID != t.ID {
				a.queued++
			}
		}
		m.stop = a
		return
	}
	m.say("That turn has ended already.", true)
}

// below lists the running sub-agents under a session, all the way down.
func (m Model) below(session string) []top.Turn {
	var out []top.Turn
	seen := map[string]bool{session: true}
	for grew := true; grew; {
		grew = false
		for _, t := range m.snap.Turns {
			if t.Parent != "" && seen[t.Parent] && !seen[t.Session] {
				seen[t.Session], grew = true, true
				out = append(out, t)
			}
		}
	}
	return out
}

func (m Model) stopKey(s string) (Model, tea.Cmd) {
	switch s {
	case "y", "Y":
		a, src := *m.stop, m.src
		m.stop = nil
		m.say("Stopping "+a.name+"…", false)
		return m, func() tea.Msg {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			n, err := src.Stop(ctx, a.session, a.turn)
			return stopMsg{a.name, n, err}
		}
	case "n", "N", "esc", "q":
		m.stop = nil
	}
	return m, nil
}

// View draws the screen.
func (m Model) View() string {
	if m.w <= 0 || m.h <= 0 {
		return ""
	}
	return m.p.paint(m.draw())
}

// Text writes one screen of s without colours, w by h.
func Text(out io.Writer, s top.Snapshot, view, w, h int) error {
	m := New(nil, nil, Options{})
	m.snap, m.have, m.at, m.w, m.h, m.view = s, true, m.now(), w, h, view
	_, err := io.WriteString(out, strings.TrimRight(m.draw().text(), "\n")+"\n")
	return err
}
