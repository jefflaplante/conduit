package gateway

import (
	"context"
	"sort"
	"strings"

	"conduit/internal/agent"
	"conduit/internal/brain"
	"conduit/internal/members"
	"conduit/internal/principal"
	"conduit/internal/tools/types"
)

var (
	_ types.BrainService          = (*memberBrain)(nil)
	_ types.NotesService          = (*memberNotes)(nil)
	_ types.MemberMessageSearcher = (*memberMessages)(nil)
	_ types.MemberStores          = (*memberStores)(nil)
	_ agent.MemberMemory          = (*memberStores)(nil)
	_ agent.MemberReflection      = (*memberStores)(nil)
)

// memberNotes is types.NotesService over one member's notes and profile.
// Every call checks the registry (a disabled member's notes, or notes with
// memory turned off, are refused at once). Writes take the member's write
// lock, shared with Brain writes, and check the registry again under it
// immediately before touching a file, so a write racing a purge never
// recreates a removed member's directory. Writes are audited with their
// size only; errors that could carry a host path become a generic one.
type memberNotes struct {
	s *memberStores
	p principal.Principal
}

func (n *memberNotes) notes() (*members.Notes, error) {
	m, err := n.s.active(n.p)
	if err != nil {
		return nil, err
	}
	if _, err := n.s.memberDir(n.p.ID); err != nil {
		return nil, err
	}
	return n.s.reg.Notes(m), nil
}

// write runs fn on the member's notes under the member's write lock, with
// the registry checked again under it.
func (n *memberNotes) write(op string, fn func(*members.Notes) (int, error)) (int, error) {
	if _, err := n.s.active(n.p); err != nil {
		return 0, n.s.safeErr(n.p, op, err)
	}
	st := n.s.state(n.p.ID)
	st.writeMu.Lock()
	defer st.writeMu.Unlock()
	notes, err := n.notes()
	if err != nil {
		return 0, n.s.safeErr(n.p, op, err)
	}
	size, err := fn(notes)
	return size, n.s.safeErr(n.p, op, err)
}

func (n *memberNotes) record(ctx context.Context, action string, bytes int) {
	n.s.audit(members.Event{Event: members.EventMemoryWrite, Principal: n.p.ID, Tool: "Notes", Action: action,
		Bytes: bytes, SessionKey: types.RequestSessionKey(ctx), OK: members.Bool(true)})
}

func (n *memberNotes) List(context.Context) ([]members.NoteInfo, error) {
	notes, err := n.notes()
	if err != nil {
		return nil, n.s.safeErr(n.p, "notes.list", err)
	}
	list, err := notes.List()
	return list, n.s.safeErr(n.p, "notes.list", err)
}

func (n *memberNotes) Read(_ context.Context, name string) (string, error) {
	notes, err := n.notes()
	if err != nil {
		return "", n.s.safeErr(n.p, "notes.read", err)
	}
	text, err := notes.Read(name)
	return text, n.s.safeErr(n.p, "notes.read", err)
}

func (n *memberNotes) Write(ctx context.Context, name, content string) (int, error) {
	size, err := n.write("notes.write", func(notes *members.Notes) (int, error) { return notes.Write(name, content) })
	if err == nil {
		n.record(ctx, "notes.write", size)
	}
	return size, err
}

func (n *memberNotes) Append(ctx context.Context, name, content string) (int, error) {
	size, err := n.write("notes.append", func(notes *members.Notes) (int, error) { return notes.Append(name, content) })
	if err == nil {
		n.record(ctx, "notes.append", len(content))
	}
	return size, err
}

func (n *memberNotes) Delete(ctx context.Context, name string) error {
	_, err := n.write("notes.delete", func(notes *members.Notes) (int, error) { return 0, notes.Delete(name) })
	if err == nil {
		n.record(ctx, "notes.delete", 0)
	}
	return err
}

func (n *memberNotes) Search(_ context.Context, query string, limit int) ([]members.NoteHit, error) {
	notes, err := n.notes()
	if err != nil {
		return nil, n.s.safeErr(n.p, "notes.search", err)
	}
	hits, err := notes.Search(query, limit)
	return hits, n.s.safeErr(n.p, "notes.search", err)
}

func (n *memberNotes) Profile(context.Context) (string, error) {
	notes, err := n.notes()
	if err != nil {
		return "", n.s.safeErr(n.p, "notes.profile", err)
	}
	text, err := notes.Profile()
	return text, n.s.safeErr(n.p, "notes.profile", err)
}

func (n *memberNotes) SetProfile(ctx context.Context, content string) (int, error) {
	size, err := n.write("notes.set_profile", func(notes *members.Notes) (int, error) { return notes.SetProfile(content) })
	if err == nil {
		n.record(ctx, "notes.profile", size)
	}
	return size, err
}

// memberMessages searches the messages of one member's own sessions,
// scoped to the principal in SQL (sessions.Store.SearchPrincipalMessages).
type memberMessages struct {
	s *memberStores
	p principal.Principal
}

func (m *memberMessages) SearchOwnMessages(ctx context.Context, query string, limit int) ([]types.MemberMessage, error) {
	if _, err := m.s.active(m.p); err != nil {
		return nil, m.s.safeErr(m.p, "messages.search", err)
	}
	if m.s.sessions == nil {
		return nil, nil
	}
	found, err := m.s.sessions.SearchPrincipalMessages(ctx, m.p.ID, query, limit)
	if err != nil {
		return nil, m.s.safeErr(m.p, "messages.search", err)
	}
	out := make([]types.MemberMessage, 0, len(found))
	for _, f := range found {
		out = append(out, types.MemberMessage{SessionKey: f.SessionKey, Role: f.Role, Content: f.Content,
			Timestamp: f.Timestamp, Score: f.Score})
	}
	return out, nil
}

// MemberProfile implements agent.MemberMemory: the member's own profile,
// or "" when the member may not act, has memory off or has no profile.
func (s *memberStores) MemberProfile(_ context.Context, p principal.Principal) string {
	if _, err := s.check(p); err != nil {
		return ""
	}
	n := &memberNotes{s: s, p: p}
	notes, err := n.notes()
	if err != nil {
		return ""
	}
	text, err := notes.Profile()
	if err != nil {
		return ""
	}
	return text
}

// MemberHighlights implements agent.MemberMemory: the member's most
// salient long-term facts. It opens the member's Brain only when the
// database file exists, so a member who never stored anything gets no
// brain.db from merely talking.
func (s *memberStores) MemberHighlights(ctx context.Context, p principal.Principal, limit int) []agent.MemberFact {
	if s == nil || s.brainCfg == nil || !p.IsMember() || limit <= 0 {
		return nil
	}
	if _, err := s.check(p); err != nil || !s.brainExists(p.ID) {
		return nil
	}
	entries, err := (&memberBrain{s: s, p: p}).List(ctx, "", "")
	if err != nil {
		return nil
	}
	var ltm []*types.BrainEntry
	for _, e := range entries {
		// Memo copies are untrusted memory: never in a prompt section. What
		// the assistant noted by itself has sections of its own.
		if e != nil && e.Tier == types.BrainTierLongTerm && !brain.IsMemoKey(e.Key) && !strings.HasPrefix(e.Source, "system:") {
			ltm = append(ltm, e)
		}
	}
	sort.SliceStable(ltm, func(i, j int) bool { return ltm[i].Salience > ltm[j].Salience })
	if len(ltm) > limit {
		ltm = ltm[:limit]
	}
	out := make([]agent.MemberFact, 0, len(ltm))
	for _, e := range ltm {
		out = append(out, agent.MemberFact{Key: e.Key, Value: e.Value})
	}
	return out
}
