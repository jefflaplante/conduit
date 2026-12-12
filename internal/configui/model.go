package configui

import (
	"context"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/textarea"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"conduit/internal/config"
)

// Msg is a message the editor sends itself (results of backend calls). A
// host model that embeds the editor forwards every Msg to Update.
type Msg interface{ configuiMsg() }

type snapshotMsg struct {
	snap *Snapshot
	err  error
}

type planMsg struct {
	res   *Result
	err   error
	patch map[string]interface{}
}

type applyMsg struct {
	res *Result
	err error
}

func (snapshotMsg) configuiMsg() {}
func (planMsg) configuiMsg()     {}
func (applyMsg) configuiMsg()    {}

type pane int

const (
	paneSections pane = iota
	paneFields
)

type mode int

const (
	modeBrowse mode = iota
	modeText        // one-line input in the focused cell
	modeChoice      // dropdown under the focused cell
	modeArea        // multi-line editor in the focused cell
	modeFilter      // typing in the search box
	modeReview      // the change list before saving
	modeQuit        // unsaved changes: discard?
)

const backendTimeout = 30 * time.Second

// Model is the config editor. It is driven like a tea.Model but returns
// its own type, so a host can embed it; Standalone wraps it as a program.
type Model struct {
	backend Backend
	st      styles
	width   int
	height  int

	snap     *Snapshot
	sections []*Section
	loading  bool
	loadErr  error

	sec    int
	pane   pane
	cur    int // index into fields()
	scroll int // first visible line of the fields pane
	filter string

	mode      mode
	input     textinput.Model
	area      textarea.Model
	choices   []string
	choice    int
	editErr   string
	filterBox textinput.Model

	pending map[string]*edit

	review       *Result
	reviewErr    error
	reviewPatch  map[string]interface{}
	reviewScroll int
	busy         bool

	status    string
	statusErr bool
	done      bool
}

// New creates the editor. r is the Lip Gloss renderer of the terminal it
// draws on (nil = the local terminal).
func New(backend Backend, r *lipgloss.Renderer) Model {
	if r == nil {
		r = lipgloss.DefaultRenderer()
	}
	in := textinput.New()
	in.Prompt = ""
	in.Cursor.Blink = false
	fb := textinput.New()
	fb.Prompt = "/ "
	fb.Placeholder = "search every setting"
	fb.Cursor.Blink = false
	ta := textarea.New()
	ta.ShowLineNumbers = false
	ta.Prompt = ""
	ta.Cursor.Blink = false
	ta.CharLimit = 0
	ta.FocusedStyle.CursorLine = r.NewStyle()
	ta.BlurredStyle.CursorLine = r.NewStyle()
	return Model{
		backend: backend, st: newStyles(r), width: 120, height: 36,
		input: in, filterBox: fb, area: ta,
		pending: map[string]*edit{}, loading: true,
	}
}

// Init loads the config.
func (m Model) Init() tea.Cmd { return m.loadCmd() }

// Done reports that the user left the editor.
func (m Model) Done() bool { return m.done }

// Dirty reports unsaved changes.
func (m Model) Dirty() bool { return len(m.pending) > 0 }

func (m Model) loadCmd() tea.Cmd {
	b := m.backend
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), backendTimeout)
		defer cancel()
		s, err := b.Snapshot(ctx)
		return snapshotMsg{snap: s, err: err}
	}
}

func (m Model) planCmd() tea.Cmd {
	b, patch := m.backend, BuildPatch(m.edits(), m.snap.Raw)
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), backendTimeout)
		defer cancel()
		if len(patch) == 0 {
			return planMsg{res: &Result{}, patch: patch}
		}
		res, err := b.Plan(ctx, patch)
		return planMsg{res: res, err: err, patch: patch}
	}
}

func (m Model) applyCmd() tea.Cmd {
	b, patch := m.backend, m.reviewPatch
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), backendTimeout)
		defer cancel()
		res, err := b.Apply(ctx, patch)
		return applyMsg{res: res, err: err}
	}
}

// edits returns the pending edits in key order.
func (m Model) edits() []edit {
	keys := make([]string, 0, len(m.pending))
	for k := range m.pending {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]edit, 0, len(keys))
	for _, k := range keys {
		out = append(out, *m.pending[k])
	}
	return out
}

// groups returns what the fields pane shows: the current section, or with
// a search every matching field grouped by where it lives.
func (m Model) groups() []*Group {
	if m.filter == "" {
		if m.sec < len(m.sections) {
			return m.sections[m.sec].Groups
		}
		return nil
	}
	terms := strings.Fields(strings.ToLower(m.filter))
	var out []*Group
	for _, s := range m.sections {
		for _, g := range s.Groups {
			var hit []*Field
			for _, f := range g.Fields {
				hay := strings.ToLower(f.Key() + " " + f.Label)
				ok := true
				for _, t := range terms {
					if !strings.Contains(hay, t) {
						ok = false
						break
					}
				}
				if ok {
					hit = append(hit, f)
				}
			}
			if len(hit) > 0 {
				title := s.Title
				if g.Title != "Settings" && g.Title != "Gateway" {
					title += " › " + g.Title
				}
				out = append(out, &Group{Title: title, Path: g.Path, Fields: hit})
			}
		}
	}
	return out
}

func (m Model) fields() []*Field {
	var out []*Field
	for _, g := range m.groups() {
		out = append(out, g.Fields...)
	}
	return out
}

func (m Model) current() *Field {
	fs := m.fields()
	if m.cur >= 0 && m.cur < len(fs) {
		return fs[m.cur]
	}
	return nil
}

// Value sources.
const (
	srcUnset   = "not set"
	srcFile    = "set in the file"
	srcDefault = "default"
	srcPending = "changed, not saved"
)

// value returns what f currently shows and where it comes from.
func (m Model) value(f *Field) (interface{}, string) {
	if e, ok := m.pending[f.Key()]; ok {
		if !e.del {
			return e.value, srcPending
		}
		if v, ok := lookup(m.snap.Effective, f.Path); ok && !m.rawHas(f) {
			return v, srcPending
		}
		return nil, srcPending
	}
	if v, ok := lookup(m.snap.Raw, f.Path); ok {
		return v, srcFile
	}
	if v, ok := lookup(m.snap.Effective, f.Path); ok {
		return v, srcDefault
	}
	return nil, srcUnset
}

func (m Model) rawHas(f *Field) bool {
	_, ok := lookup(m.snap.Raw, f.Path)
	return ok
}

func (m Model) locked(f *Field) string {
	if m.snap == nil || m.snap.Locked == nil {
		return ""
	}
	return m.snap.Locked(f.Path)
}

// setPending records an edit of f, or drops it when it restores the
// file's value.
func (m *Model) setPending(f *Field, v interface{}, del bool) {
	raw, has := lookup(m.snap.Raw, f.Path)
	if (del && !has) || (!del && has && reflect.DeepEqual(raw, v)) {
		delete(m.pending, f.Key())
		return
	}
	m.pending[f.Key()] = &edit{field: f, value: v, del: del}
}

func (m *Model) say(format string, args ...interface{}) {
	m.status, m.statusErr = fmt.Sprintf(format, args...), false
}

func (m *Model) fail(format string, args ...interface{}) {
	m.status, m.statusErr = fmt.Sprintf(format, args...), true
}

// Update handles a message.
func (m Model) Update(msg tea.Msg) (Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.ensureVisible()
		return m, nil

	case snapshotMsg:
		m.loading = false
		if msg.err != nil {
			m.loadErr = msg.err
			return m, nil
		}
		m.loadErr = nil
		key := ""
		if m.sec < len(m.sections) {
			key = m.sections[m.sec].Key
		}
		m.snap = msg.snap
		m.sections = BuildSchema(msg.snap.Effective)
		m.sec = 0
		for i, s := range m.sections {
			if s.Key == key {
				m.sec = i
			}
		}
		if n := len(m.fields()); m.cur >= n {
			m.cur = max(0, n-1)
		}
		m.ensureVisible()
		return m, nil

	case planMsg:
		m.busy = false
		m.review, m.reviewErr, m.reviewPatch = msg.res, msg.err, msg.patch
		m.reviewScroll = 0
		m.mode = modeReview
		return m, nil

	case applyMsg:
		m.busy = false
		if msg.err != nil {
			m.reviewErr = msg.err
			return m, nil
		}
		live, restart := 0, 0
		for _, c := range msg.res.Changes {
			if c.Mode == ModeLive {
				live++
			} else {
				restart++
			}
		}
		switch {
		case len(msg.res.Changes) == 0:
			m.say("Nothing to save: every value already matched the file.")
		case restart == 0:
			m.say("Saved %d %s. All of it is live now.", live, plural(live, "change"))
		case live == 0:
			m.say("Saved %d %s. Restart the gateway for it to take effect.", restart, plural(restart, "change"))
		default:
			m.say("Saved. %d live now, %d after a gateway restart.", live, restart)
		}
		m.pending = map[string]*edit{}
		m.mode, m.review, m.reviewPatch = modeBrowse, nil, nil
		m.loading = true
		return m, m.loadCmd()

	case tea.KeyMsg:
		return m.key(msg)
	}

	// Cursor and paste messages for the active editor.
	var cmd tea.Cmd
	switch m.mode {
	case modeText:
		m.input, cmd = m.input.Update(msg)
	case modeArea:
		m.area, cmd = m.area.Update(msg)
	case modeFilter:
		m.filterBox, cmd = m.filterBox.Update(msg)
	}
	return m, cmd
}

// risk is why changing f is security-sensitive, or "".
func risk(f *Field) string { return config.KeyRisk(f.Path) }
