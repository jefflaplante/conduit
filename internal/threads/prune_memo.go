package threads

import (
	"context"
	"errors"
	"fmt"
)

// Writing a thread's memo during a retention run.

// maxMemoMedia bounds the media ids a memo keeps.
const maxMemoMedia = 1000

// writeMemo writes and commits the memo of t (in state cov): verbatim when
// the whole transcript fits (in any deletion mode: no model call), or,
// with deletion on and mayCall "", summarised from all of it. It returns
// the memo, or the action and reason when there is none (yet).
func (p *Pruner) writeMemo(ctx context.Context, t Thread, cov Coverage, prev Memo, hasPrev bool, mayCall string, rep *Report) (Memo, string, string) {
	now := p.run.now
	wctx := context.WithoutCancel(ctx)
	// Size first, in SQL, without loading anything.
	n, chars, err := p.Store.TranscriptSize(ctx, t.SessionKey)
	if err != nil {
		return Memo{}, "", ReasonStoreError
	}
	if chars+int64(n)*80 <= VerbatimChars {
		var msgs []Message
		if _, err := p.Store.Transcript(ctx, t.SessionKey, func(m Message) error { msgs = append(msgs, m); return nil }); err != nil {
			return Memo{}, "", ReasonStoreError
		}
		if text, ok := Verbatim(msgs); ok {
			if p.DryRun {
				// Would be written now: the deletion checks decide.
				return Memo{ID: MemoID(t.Principal, t.SessionKey), Principal: t.Principal, Kind: MemoKindVerbatim}, "", ""
			}
			total := 0
			var media []string
			for _, m := range msgs {
				total += len([]rune(m.Content))
				media = appendMedia(media, m.Media)
			}
			memo, err := p.Store.SaveMemo(wctx, t, cov, MemoResult{Summary: text, Kind: MemoKindVerbatim,
				CharsRead: total, TotalChars: total, MediaIDs: media, At: now})
			if err != nil {
				p.logf("threads: memo of %s/%s not saved: %v", t.Principal, t.ID, err)
				return Memo{}, "", ReasonStoreError
			}
			p.written(memo, 0, rep)
			return memo, "", ""
		}
	}
	switch {
	case p.Mode != DeletionOn:
		if p.Mode == DeletionVerbatim {
			return Memo{}, "", ReasonVerbatimOnly
		}
		return Memo{}, "", ReasonDeletionOff
	case chars > MaxThreadChars:
		if !p.DryRun {
			p.fail(wctx, t, cov, prev, hasPrev, nil, ReasonTooLarge, 0)
		}
		return Memo{}, "", ReasonTooLarge
	case p.DryRun:
		return Memo{}, ActWouldSummary, ReasonNeedsMemo
	case mayCall != "":
		return Memo{}, "", mayCall
	case p.Summarizer == nil:
		return Memo{}, "", ReasonNoSummary
	case hasPrev && (prev.State == MemoWaiting || prev.State == MemoInProgress) && now.Before(prev.NextAttempt):
		return Memo{}, "", prev.Reason
	}
	// A counting pass (one chunk in memory at a time), collecting media.
	var media []string
	counter := &Chunker{}
	if _, err := p.Store.Transcript(ctx, t.SessionKey, func(m Message) error {
		media = appendMedia(media, m.Media)
		return counter.Add(m)
	}); err != nil {
		return Memo{}, "", ReasonStoreError
	}
	nChunks, _ := counter.Close()
	prog := prev.Progress
	if !hasPrev || !prog.Matches(cov) || prog.Chunks != nChunks || prog.TotalChars != counter.Chars {
		prog = NewProgress(cov, nChunks, counter.Chars) // a changed thread starts again
	}
	if !p.budgetLeft(t) {
		return Memo{}, "", ReasonRunLimit
	}
	sess, err := p.Summarizer.Open(ctx, t.Principal)
	if err != nil {
		r := Reason(err)
		p.fail(wctx, t, cov, prev, hasPrev, prog, r, 0)
		return Memo{}, "", r
	}
	p.run.threadCalls = 0
	saved := 0.0
	call := func(ctx context.Context, prompt string) (Answer, error) {
		if !p.budgetLeft(t) {
			return Answer{}, &ReasonError{Reason: ReasonRunLimit, Err: errors.New("model calls of this run used up")}
		}
		rep.ModelCalls++
		p.run.threadCalls++
		p.run.princCalls[t.Principal]++
		return sess.Call(ctx, prompt)
	}
	save := func(pr *Progress) error {
		c := sess.Cost()
		err := p.Store.SaveProgress(wctx, t, pr, sess.Model(), c-saved)
		saved = c
		return err
	}
	src := func(ctx context.Context, fn func(i int, c Chunk) error) error {
		ch := &Chunker{Emit: fn}
		if _, err := p.Store.Transcript(ctx, t.SessionKey, ch.Add); err != nil {
			return err
		}
		_, err := ch.Close()
		return err
	}
	summary, done, err := Advance(ctx, prog, src, call, save)
	cost := sess.Close() - saved
	if err == nil && done && (prog.ChunksRead != prog.Chunks || prog.CharsRead != prog.TotalChars) {
		err = fmt.Errorf("%w: read %d of %d chunks", ErrBadOutput, prog.ChunksRead, prog.Chunks)
	}
	if err != nil || !done {
		r := Reason(err)
		p.fail(wctx, t, cov, prev, hasPrev, prog, r, cost)
		return Memo{}, "", r
	}
	memo, err := p.Store.SaveMemo(wctx, t, cov, MemoResult{Summary: summary, Kind: MemoKindSummary, Model: sess.Model(), CostUSD: cost,
		ChunksRead: prog.ChunksRead, CharsRead: prog.CharsRead, TotalChars: prog.TotalChars, Notes: prog.EvidenceText(), MediaIDs: media, At: now})
	if err != nil {
		p.logf("threads: memo of %s/%s not saved: %v", t.Principal, t.ID, err)
		return Memo{}, "", ReasonStoreError
	}
	p.written(memo, prog.Calls, rep)
	return memo, "", ""
}

// budgetLeft reports whether t may make one more model call this run: the
// run's budget, a quarter of it per thread, an equal share per principal.
func (p *Pruner) budgetLeft(t Thread) bool {
	r := &p.run
	used := 0
	for _, n := range r.princCalls {
		used += n
	}
	return used < p.MaxCalls && r.threadCalls < r.perThread && r.princCalls[t.Principal] < r.perPrinc
}

func appendMedia(have, ids []string) []string {
	for _, id := range ids {
		if len(have) >= maxMemoMedia {
			break
		}
		dup := false
		for _, h := range have {
			if h == id {
				dup = true
				break
			}
		}
		if !dup {
			have = append(have, id)
		}
	}
	return have
}

func (p *Pruner) written(m Memo, calls int, rep *Report) {
	rep.MemosWritten++
	p.audit(map[string]any{"event": "memo_written", "principal": m.Principal, "thread": m.ThreadID, "memo": m.ID,
		"kind": m.Kind, "coverage": m.Coverage, "chunks_read": m.ChunksRead, "chars_read": m.CharsRead,
		"total_chars": m.TotalChars, "model_calls": calls, "messages": m.MessageCount})
}

func (p *Pruner) fail(ctx context.Context, t Thread, cov Coverage, prev Memo, hasPrev bool, prog *Progress, reason string, cost float64) {
	attempts := 1
	if hasPrev {
		attempts = prev.Attempts + 1
	}
	if _, err := p.Store.RecordMemoFailure(ctx, t, cov, prog, reason, cost, nextAttempt(reason, attempts, p.run.now)); err != nil &&
		!errors.Is(err, ErrChanged) {
		p.logf("threads: memo failure of %s/%s not recorded: %v", t.Principal, t.ID, err)
	}
}
