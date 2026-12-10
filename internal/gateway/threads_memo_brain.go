package gateway

import (
	"context"
	"fmt"

	"conduit/internal/brain"
	"conduit/internal/principal"
	"conduit/internal/threads"
	"conduit/internal/tools"
	"conduit/internal/tools/types"
)

// The Brain copy of a memo. Unlike a briefing, which the gateway writes
// itself, a memo is a model's summary of (or the very text of) a
// conversation, which may hold text anyone pasted: it is untrusted memory.
// So, deviating from "store it like briefings":
//   - the stored value is already in the untrusted-content envelope (with
//     marker look-alikes defanged), so every path that returns it (Brain
//     get/recall/list, MemorySearch over the brain index, Chain, Code)
//     hands the model the envelope, not bare text;
//   - its source is MemoBrainSource, which REM consolidation skips (no
//     merging into other entries) and which no prompt section lists (the
//     Situation section reads fixed prefixes; member highlights skip it);
//   - it is written only after the thread is deleted, and removed with the
//     memo; the Brain deletes memo keys without archiving them.

// MemoBrainSource is the Brain source of memo copies.
const MemoBrainSource = "system:thread_memo"

// memoBrainText is the Brain value of m: a labelled copy in the
// untrusted-content envelope, at most maxBytes long (a member Brain's
// value limit counts bytes).
func memoBrainText(m threads.Memo, maxBytes int) string {
	label := "Summary written by a model from the whole conversation; it may be incomplete or wrong."
	if m.Kind == threads.MemoKindVerbatim {
		label = "The conversation's own messages."
	}
	head := fmt.Sprintf("Memo of the archived conversation %q (%d messages, deleted). %s\n", m.Title, m.MessageCount, label)
	const note = "\n[… shortened for memory; the full memo is in the app]"
	body := m.Summary
	room := maxBytes - len(tools.EnvelopeUntrusted("thread memo", head+note))
	if len(body) > room {
		body, _ = threads.Cut(body, max(room, 0))
		body += note
	}
	return tools.EnvelopeUntrusted("thread memo", head+body)
}

// memoBrain implements threads.BrainWriter: the owner's memos go to the
// owner's Brain, a member's to that member's own Brain only while their
// memory is on. Never across.
type memoBrain struct{ g *Gateway }

func (b memoBrain) WriteMemo(ctx context.Context, principalID, key string, m threads.Memo) error {
	g := b.g
	p, err := principal.Parse(principalID)
	if err != nil {
		return threads.ErrNoBrain
	}
	if p.IsOwner() {
		if g.cognition.Brain == nil {
			return threads.ErrNoBrain
		}
		return g.cognition.Brain.Store(brain.WithUserID(ctx, "system"), key, memoBrainText(m, 1<<20), brain.TierLongTerm, MemoBrainSource)
	}
	if !p.IsMember() || g.memberStores == nil {
		return threads.ErrNoBrain
	}
	mem, err := g.memberFor(p)
	if err != nil || !mem.MemoryOn() {
		return threads.ErrNoBrain
	}
	mb := g.memberStores.For(p).Brain
	if mb == nil {
		return threads.ErrNoBrain
	}
	return mb.Store(principal.With(ctx, p), key, memoBrainText(m, memberBrainMaxValue), types.BrainTierLongTerm, MemoBrainSource)
}

// DeleteMemo removes a memo's Brain copy (threads.BrainWriter).
func (b memoBrain) DeleteMemo(ctx context.Context, principalID, key string) {
	b.g.deleteMemoBrainKey(ctx, principalID, key)
}

// deleteMemoBrain removes a memo's Brain copy from its principal's Brain,
// by its deterministic key (also when the key was never recorded: a memo
// deleted between the copy and recording the key). The Brain drops memo
// keys without archiving them (brain.Delete), so no copy of the text is
// kept.
func (g *Gateway) deleteMemoBrain(ctx context.Context, m threads.Memo) {
	g.deleteMemoBrainKey(ctx, m.Principal, threads.MemoBrainKey(m.ID))
}

func (g *Gateway) deleteMemoBrainKey(ctx context.Context, principalID, key string) {
	p, err := principal.Parse(principalID)
	if err != nil {
		return
	}
	var derr error
	switch {
	case p.IsOwner() && g.cognition.Brain != nil:
		derr = g.cognition.Brain.Delete(brain.WithUserID(ctx, "system"), key)
	case p.IsMember() && g.memberStores != nil:
		if mb := g.memberStores.For(p).Brain; mb != nil {
			derr = mb.Delete(principal.With(ctx, p), key)
		}
	}
	if derr != nil {
		g.logger.Warn("threads: memo's Brain copy not deleted", "principal", principalID, "error", derr)
	}
}
