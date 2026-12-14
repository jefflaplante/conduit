package ai

import (
	"context"
	"sync"
)

// Streaming the rounds after a tool call.
//
// Only the first model round of a turn used to stream: the tool loop asked
// for every later round whole, so on a turn that called a tool the client
// saw no reply text until all of it existed. A streamed turn now carries
// its delta callback on the context (WithTurnStream); the tool loop asks
// for a round's stream with WithRoundStream and the context guard, which
// already makes every later call of the turn, streams that one call when
// its provider can.
//
// What a client sees is unchanged in kind: text arrives as deltas and the
// turn's final content, delivered at the end, replaces it. Text of a round
// that goes on to call tools is streamed too, as the first round's always
// was. Calls made by the empty-reply guard, the length continuation and
// the claim check are not streamed; their result is in the final content.

// TurnStream is a streamed turn's delta callback, shared by its rounds.
type TurnStream struct {
	onDelta StreamCallback
	mu      sync.Mutex
	emitted bool // some text of the turn has reached the client
}

// NewTurnStream wraps a turn's delta callback; nil for a nil callback.
func NewTurnStream(onDelta StreamCallback) *TurnStream {
	if onDelta == nil {
		return nil
	}
	return &TurnStream{onDelta: onDelta}
}

// Deliver passes one delta of the turn on.
func (t *TurnStream) Deliver(delta string, done bool) {
	if delta != "" {
		t.mu.Lock()
		t.emitted = true
		t.mu.Unlock()
	}
	t.onDelta(delta, done)
}

// Round returns the callback for one later round of the turn. Its first
// text is set off from what the turn already streamed by a blank line, so
// two rounds' words do not run together. onFirst, when not nil, is called
// once, before the round's first text is delivered.
func (t *TurnStream) Round(onFirst func()) StreamCallback {
	first := true
	return func(delta string, done bool) {
		if delta != "" && first {
			first = false
			if onFirst != nil {
				onFirst()
			}
			t.mu.Lock()
			sep := t.emitted
			t.mu.Unlock()
			if sep {
				delta = "\n\n" + delta
			}
		}
		t.Deliver(delta, done)
	}
}

type turnStreamKey struct{}
type roundStreamKey struct{}

// WithTurnStream marks ctx as a streamed turn. A nil stream clears the
// mark: a turn that does not stream (a sub-agent started from inside a
// streamed turn, say) must not write into its parent's reply.
func WithTurnStream(ctx context.Context, t *TurnStream) context.Context {
	return context.WithValue(ctx, turnStreamKey{}, t)
}

// TurnStreamFrom returns the turn's stream, or nil.
func TurnStreamFrom(ctx context.Context) *TurnStream {
	t, _ := ctx.Value(turnStreamKey{}).(*TurnStream)
	return t
}

// WithRoundStream asks that the provider call made under ctx be streamed
// to cb. The tracker mutes a retry once text has been delivered, so a
// replayed generation never repeats streamed text.
func WithRoundStream(ctx context.Context, cb StreamCallback) context.Context {
	if cb == nil {
		return ctx
	}
	return context.WithValue(ctx, roundStreamKey{}, newStreamTracker(cb))
}

func roundStreamFrom(ctx context.Context) *streamTracker {
	s, _ := ctx.Value(roundStreamKey{}).(*streamTracker)
	return s
}
