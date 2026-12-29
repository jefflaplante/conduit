package gateway

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
	"unicode/utf8"

	"github.com/jefflaplante/vecgo/embedder"

	"conduit/internal/brain"
	"conduit/internal/config"
	"conduit/internal/database"
	"conduit/internal/memberindex"
	"conduit/internal/principal"
	"conduit/internal/sessions"
	"conduit/internal/tools/types"
)

// Search by meaning over a member's own notes, facts and messages: the
// owner has it through the vector database, a member through an index file
// of their own (internal/memberindex), filled in quiet moments and asked
// next to the word search. It exists only while vector search is on for
// the owner and its embeddings are made by an Ollama server: a paid
// embedding service would bill the owner for members and be sent what
// members write, so with one members keep the word search alone.

const (
	memberIndexInterval = 5 * time.Minute
	memberIndexBatch    = 8                      // texts per request
	memberIndexPacing   = 250 * time.Millisecond // between requests
	memberIndexPass     = 400                    // things embedded per member and pass
	memberIndexMessages = 8000                   // newest messages indexed

	memberIndexPart     = 1500 // characters embedded at once
	memberIndexParts    = 3    // parts of a fact or message
	memberIndexNotePart = 60   // parts of a note

	memberIndexFloor     = 0.3 // similarity a hit must have
	memberIndexEmbedTime = time.Minute
	memberIndexQueryTime = 5 * time.Second
)

// memberMeaning implements types.MemberMeaningSearcher for one member.
type memberMeaning struct {
	s *memberStores
	p principal.Principal
}

// useEmbedder turns search by meaning on for members when provider keeps
// their text and its cost in the house.
func (s *memberStores) useEmbedder(e embedder.Embedder, provider string, vc config.VectorConfig) {
	s.wordWeight, s.meaningWeight = vc.GetFTSWeight(), vc.GetVectorWeight()
	if e != nil && provider == "ollama" {
		s.embed = e
	}
}

func (s *memberStores) openIndex(ctx context.Context, p principal.Principal, create bool) (*memberindex.Index, error) {
	dir, err := s.memberDir(p.ID)
	if err != nil {
		return nil, err
	}
	if _, err := os.Lstat(dir); err != nil {
		return nil, err
	}
	model := fmt.Sprintf("%s/%d/%d", s.embed.Name(), s.embed.Dimensions(), memberIndexPart)
	return memberindex.Open(ctx, filepath.Join(dir, memberindex.FileName), model, create, database.BuildDSN)
}

// indexParts cuts text into the pieces that are embedded.
func indexParts(text string, most int) []string {
	var out []string
	for r := []rune(text); len(r) > 0 && len(out) < most; {
		n := min(len(r), memberIndexPart)
		out = append(out, string(r[:n]))
		r = r[n:]
	}
	return out
}

func factText(e *types.BrainEntry) string { return e.Key + ": " + e.Value }

// indexableFact: kept for good, and not one of the assistant's own notes.
func indexableFact(e *types.BrainEntry) bool {
	return e != nil && e.Tier == types.BrainTierLongTerm &&
		(brain.IsMemoKey(e.Key) || len(e.Source) < 7 || e.Source[:7] != "system:")
}

// indexMembersPeriodic keeps the members' indexes up to date.
func (g *Gateway) indexMembersPeriodic(ctx context.Context) {
	if g.memberStores == nil || g.memberStores.embed == nil {
		return
	}
	t := time.NewTicker(memberIndexInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			g.runSafe("member index", nil, func() { g.indexMembers(ctx) })
		}
	}
}

// indexMembers brings every member's index up to date, one member after
// the other.
func (g *Gateway) indexMembers(ctx context.Context) {
	s := g.memberStores
	if s == nil || s.reg == nil || s.embed == nil {
		return
	}
	for _, m := range s.reg.Active() {
		p, err := principal.Member(m.ID)
		if err != nil || !m.MemoryOn() {
			continue
		}
		n, err := g.indexMember(ctx, p)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			g.logger.Info("members: the search index is not up to date (tried again later)", "component", "members", "principal", p.ID, "indexed", n, "error_type", fmt.Sprintf("%T", err))
		} else if n > 0 {
			g.logger.Debug("members: search index updated", "component", "members", "principal", p.ID, "indexed", n)
		}
	}
}

// indexThing is one note, fact or message to embed. load gives its text.
type indexThing struct {
	kind, ref string
	parts     []string
	hash      []byte
}

// indexMember removes from p's index what is gone and embeds what is new,
// up to memberIndexPass things. Between requests to the model server it
// waits for live turns to end, and it shares the one slot of the members'
// background work.
func (g *Gateway) indexMember(ctx context.Context, p principal.Principal) (int, error) {
	s := g.memberStores
	if _, err := s.check(p); err != nil {
		return 0, nil // turned off meanwhile
	}
	x, err := s.openIndex(ctx, p, true)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil // nothing of theirs yet
	}
	if err != nil {
		if ctx.Err() == nil {
			s.dropIndex(p) // damaged: built again by the next pass
		}
		return 0, err
	}
	defer x.Close()
	todo, err := s.indexWork(ctx, p, x)
	if err != nil {
		return 0, err
	}
	done := 0
	for len(todo) > 0 {
		n := min(len(todo), memberIndexBatch)
		if !g.waitForQuiet(ctx, func() bool { return g.draining() }) {
			return done, ctx.Err()
		}
		err := g.memberSlot(ctx, func() error { return s.embedThings(ctx, p, x, todo[:n]) })
		if err != nil {
			return done, err
		}
		done += n
		todo = todo[n:]
		select {
		case <-ctx.Done():
			return done, ctx.Err()
		case <-time.After(memberIndexPacing):
		}
	}
	return done, nil
}

// indexWork compares p's stores with the index, removes what is gone or
// changed, and returns what must be embedded.
func (s *memberStores) indexWork(ctx context.Context, p principal.Principal, x *memberindex.Index) ([]indexThing, error) {
	view := s.For(p)
	var todo []indexThing
	// sync handles things whose text is at hand.
	sync := func(kind string, things []indexThing) error {
		stored, err := x.Stored(ctx, kind)
		if err != nil {
			return err
		}
		for _, t := range things {
			h, ok := stored[t.ref]
			if ok && h == string(t.hash) {
				delete(stored, t.ref)
			} else if len(todo) < memberIndexPass {
				todo = append(todo, t)
			}
		}
		return x.Remove(ctx, kind, mapKeys(stored))
	}

	infos, err := view.Notes.List(ctx)
	if err != nil {
		return nil, err
	}
	var notes []indexThing
	for _, n := range infos {
		text, err := view.Notes.Read(ctx, n.Name)
		if err != nil {
			return nil, err
		}
		if parts := indexParts(n.Name+"\n"+text, memberIndexNotePart); len(parts) > 0 {
			notes = append(notes, indexThing{memberindex.KindNote, n.Name, parts, memberindex.Hash(parts)})
		}
	}
	if err := sync(memberindex.KindNote, notes); err != nil {
		return nil, err
	}

	if view.Brain != nil && s.brainExists(p.ID) {
		entries, err := view.Brain.List(ctx, "", "")
		if err != nil {
			return nil, err
		}
		var facts []indexThing
		for _, e := range entries {
			if indexableFact(e) {
				parts := indexParts(factText(e), memberIndexParts)
				facts = append(facts, indexThing{memberindex.KindFact, e.Key, parts, memberindex.Hash(parts)})
			}
		}
		if err := sync(memberindex.KindFact, facts); err != nil {
			return nil, err
		}
	}

	if s.sessions == nil {
		return todo, nil
	}
	// A message never changes, so its id is enough to know it.
	ids, err := s.sessions.PrincipalMessageIDs(ctx, p.ID, memberIndexMessages)
	if err != nil {
		return nil, err
	}
	stored, err := x.Stored(ctx, memberindex.KindMessage)
	if err != nil {
		return nil, err
	}
	var missing []string
	for _, id := range ids {
		if _, ok := stored[id]; ok {
			delete(stored, id)
		} else if len(todo)+len(missing) < memberIndexPass {
			missing = append(missing, id)
		}
	}
	if err := x.Remove(ctx, memberindex.KindMessage, mapKeys(stored)); err != nil {
		return nil, err
	}
	msgs, err := s.sessions.PrincipalMessagesByID(ctx, p.ID, missing)
	if err != nil {
		return nil, err
	}
	for _, m := range msgs {
		if parts := indexParts(m.Content, memberIndexParts); len(parts) > 0 {
			todo = append(todo, indexThing{memberindex.KindMessage, m.ID, parts, memberindex.Hash(parts)})
		}
	}
	return todo, nil
}

// embedThings embeds one batch and stores it, unless p was turned off
// meanwhile.
func (s *memberStores) embedThings(ctx context.Context, p principal.Principal, x *memberindex.Index, things []indexThing) error {
	if _, err := s.check(p); err != nil {
		return err
	}
	var texts []string
	for _, t := range things {
		texts = append(texts, t.parts...)
	}
	bounded, cancel := context.WithTimeout(ctx, memberIndexEmbedTime)
	defer cancel()
	var vecs [][]float32
	for len(vecs) < len(texts) {
		part := texts[len(vecs):min(len(texts), len(vecs)+memberIndexBatch)]
		got, err := s.embed.Embed(bounded, part)
		if err != nil {
			return err
		}
		if len(got) != len(part) {
			return fmt.Errorf("%d embeddings for %d texts", len(got), len(part))
		}
		vecs = append(vecs, got...)
	}
	if _, err := s.check(p); err != nil {
		return err
	}
	for _, t := range things {
		if err := x.Put(ctx, t.kind, t.ref, t.hash, vecs[:len(t.parts)]); err != nil {
			return err
		}
		vecs = vecs[len(t.parts):]
	}
	return nil
}

// dropIndex deletes p's index file. It is derived data only.
func (s *memberStores) dropIndex(p principal.Principal) {
	dir, err := s.memberDir(p.ID)
	if err != nil {
		return
	}
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		_ = os.Remove(filepath.Join(dir, memberindex.FileName+suffix))
	}
}

// SearchByMeaning implements types.MemberMeaningSearcher. Every hit's text
// is read from the member's own store now; one that is gone or changed
// since it was indexed is left out.
func (m *memberMeaning) SearchByMeaning(ctx context.Context, query string, limit int) (out types.MemberMeaningHits, err error) {
	s := m.s
	if _, err := s.check(m.p); err != nil {
		return out, s.safeErr(m.p, "meaning.search", err)
	}
	x, err := s.openIndex(ctx, m.p, false)
	if errors.Is(err, fs.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return out, s.safeErr(m.p, "meaning.search", err)
	}
	defer x.Close()
	bounded, cancel := context.WithTimeout(ctx, memberIndexQueryTime)
	defer cancel()
	q := indexParts(query, 1)
	vecs, err := s.embed.Embed(bounded, q)
	if err != nil || len(vecs) != 1 {
		return out, s.safeErr(m.p, "meaning.search", errors.Join(errors.New("no embedding of the query"), err))
	}
	near := func(kind string) []memberindex.Hit {
		if err != nil {
			return nil
		}
		var hits []memberindex.Hit
		hits, err = x.Search(ctx, kind, vecs[0], memberIndexFloor, limit)
		return hits
	}
	notes, facts, messages := near(memberindex.KindNote), near(memberindex.KindFact), near(memberindex.KindMessage)
	if err != nil {
		return out, s.safeErr(m.p, "meaning.search", err)
	}
	out.WordWeight, out.MeaningWeight = s.wordWeight, s.meaningWeight
	view := s.For(m.p)
	for _, h := range notes {
		text, err := view.Notes.Read(ctx, h.Ref)
		if err != nil {
			continue
		}
		parts := indexParts(h.Ref+"\n"+text, memberIndexNotePart)
		if h.Part < len(parts) && string(memberindex.Hash(parts)) == h.Hash {
			out.Notes = append(out.Notes, types.MemberMeaningNote{Name: h.Ref, Text: clipRunesUTF8(parts[h.Part], 400)})
		}
	}
	if len(facts) > 0 && view.Brain != nil {
		entries, err := view.Brain.List(ctx, "", "")
		if err != nil {
			return out, err
		}
		byKey := map[string]*types.BrainEntry{}
		for _, e := range entries {
			if indexableFact(e) {
				byKey[e.Key] = e
			}
		}
		for _, h := range facts {
			if e := byKey[h.Ref]; e != nil && string(memberindex.Hash(indexParts(factText(e), memberIndexParts))) == h.Hash {
				out.Facts = append(out.Facts, e)
			}
		}
	}
	if len(messages) > 0 && s.sessions != nil {
		ids := make([]string, len(messages))
		for i, h := range messages {
			ids[i] = h.Ref
		}
		found, err := s.sessions.PrincipalMessagesByID(ctx, m.p.ID, ids)
		if err != nil {
			return out, s.safeErr(m.p, "meaning.search", err)
		}
		byID := map[string]sessions.PrincipalMessage{}
		for _, f := range found {
			byID[f.ID] = f
		}
		for _, id := range ids {
			if f, ok := byID[id]; ok {
				out.Messages = append(out.Messages, types.MemberMessage{SessionKey: f.SessionKey, Role: f.Role, Content: f.Content, Timestamp: f.Timestamp})
			}
		}
	}
	return out, nil
}

// clipRunesUTF8 is the first n characters of s.
func clipRunesUTF8(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}

func mapKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
