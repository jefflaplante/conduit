package top

import "time"

// Health is what the detail box shows of a service or a plugin: what is
// known, what is wrong, and what can be done about it from here
// (docs/top.md, "Services" and "Plugins").
type Health struct {
	Facts    []Fact    `json:"facts,omitempty"`
	Problems []Problem `json:"problems,omitempty"`
	// Fixes are what the gateway can do now, the most useful first.
	Fixes []Fix `json:"fixes,omitempty"`
	// Since is when it came to the state it is in, as far as this gateway
	// has seen; Changes are the states before, the latest first.
	Since   *time.Time `json:"since,omitempty"`
	Changes []Change   `json:"changes,omitempty"`
	// Last is the last fix that was tried.
	Last *FixResult `json:"last,omitempty"`
}

// Fact is one thing known.
type Fact struct {
	Name string `json:"name"`
	Text string `json:"text"`
}

// Problem is one thing that is wrong, and what a person can do about it
// where no fix does.
type Problem struct {
	State string `json:"state"` // warn, crit
	Text  string `json:"text"`
	Do    string `json:"do,omitempty"`
}

// Fix is something the gateway can do about a service or a plugin.
type Fix struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	// Ask says what it disturbs, when it needs a yes first.
	Ask string `json:"ask,omitempty"`
	// Helps says that it may put right what is wrong now; the others are
	// there for a person who wants them.
	Helps bool `json:"helps,omitempty"`
}

// Help is the first fix that may put right what is wrong now.
func (h Health) Help() (Fix, bool) {
	for _, f := range h.Fixes {
		if f.Helps {
			return f, true
		}
	}
	return Fix{}, false
}

// Change is a state it came to.
type Change struct {
	At     time.Time `json:"at"`
	State  string    `json:"state"`
	Detail string    `json:"detail,omitempty"`
}

// Kinds of a FixRequest.
const (
	KindService = "service"
	KindPlugin  = "plugin"
)

// FixRequest asks for one of the fixes that a snapshot offered.
type FixRequest struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
	Fix  string `json:"fix"`
}

// States of a FixResult.
const (
	FixRunning = "running"
	FixDone    = "done"
	FixFailed  = "failed"
)

// FixResult is how a fix went, or that it still runs.
type FixResult struct {
	Label string    `json:"label"`
	State string    `json:"state"`
	Text  string    `json:"text,omitempty"`
	At    time.Time `json:"at"`
}
