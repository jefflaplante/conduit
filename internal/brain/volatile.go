package brain

// Volatile is a Brain's in-memory part: working memory and the scratchpad.
type Volatile struct {
	working map[string]map[string]*Entry
	scratch map[string][]string
}

// TakeVolatile hands out the in-memory part and leaves the Brain without
// one (nil when there is nothing). A household member's idle Brain is
// closed to save memory; what it held goes back in with RestoreVolatile
// when it is opened again in the same process.
func (b *Brain) TakeVolatile() *Volatile {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := 0
	for _, wm := range b.working {
		n += len(wm)
	}
	for _, s := range b.scratch {
		n += len(s)
	}
	if n == 0 {
		return nil
	}
	v := &Volatile{working: b.working, scratch: b.scratch}
	b.working, b.scratch = map[string]map[string]*Entry{}, map[string][]string{}
	return v
}

// RestoreVolatile puts back what TakeVolatile handed out. It is for a
// Brain nobody uses yet: what the Brain holds is replaced.
func (b *Brain) RestoreVolatile(v *Volatile) {
	if v == nil {
		return
	}
	b.mu.Lock()
	b.working, b.scratch = v.working, v.scratch
	b.mu.Unlock()
}

// WithGatedPromotion keeps hot idle working-memory facts as WithAutoPromote
// does, but asks gate before each one: it calls store to write the fact to
// long-term memory, or returns an error to leave it where it is. The
// periodic flush calls it without any lock of the Brain held. A fact
// dropped by the working-memory cap is not promoted.
func WithGatedPromotion(gate func(b *Brain, e Entry, store func() error) error) Option {
	return func(b *Brain) { b.promoteGate = gate }
}
