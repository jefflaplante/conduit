package types

import (
	"context"
	"sort"
	"sync"
)

// Untrusted sources of a turn (multi-user review M3). The untrusted
// envelope protects one hop: the model sees other people's text marked as
// data. What the model then writes (quoting a shared note, summarizing a
// relayed message) is the agent's own reply and is stored as such. A turn
// that read household text records it here, and the turn runner marks the
// reply it stores with MetaUntrustedSources, so later readers of the
// transcript can tell. It is a label, not a filter: compaction and search
// still see the message.

// MetaUntrustedSources is the stored message metadata key listing the
// untrusted sources (comma separated) the turn read before the reply.
const MetaUntrustedSources = "untrusted_sources"

// UntrustedHousehold names the household space and relayed messages.
const UntrustedHousehold = "household"

// UntrustedSources collects the sources a turn read. Safe for concurrent
// use (parallel tool calls).
type UntrustedSources struct {
	mu  sync.Mutex
	set map[string]bool
}

type ctxKeyUntrusted struct{}

// WithUntrustedSources returns ctx carrying a fresh collector.
func WithUntrustedSources(ctx context.Context) (context.Context, *UntrustedSources) {
	u := &UntrustedSources{set: map[string]bool{}}
	return context.WithValue(ctx, ctxKeyUntrusted{}, u), u
}

// NoteUntrustedSource records that the turn in ctx read source (no-op
// without a collector).
func NoteUntrustedSource(ctx context.Context, source string) {
	if ctx == nil {
		return
	}
	if u, ok := ctx.Value(ctxKeyUntrusted{}).(*UntrustedSources); ok && u != nil {
		u.mu.Lock()
		u.set[source] = true
		u.mu.Unlock()
	}
}

// List returns the recorded sources, sorted. A nil collector has none.
func (u *UntrustedSources) List() []string {
	if u == nil {
		return nil
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	out := make([]string, 0, len(u.set))
	for s := range u.set {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}
