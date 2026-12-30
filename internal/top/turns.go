package top

import (
	"time"

	"conduit/internal/activity"
)

type turnName struct {
	name    string
	private bool
}

// decorateTurns gives each running turn its state from its calls and
// tools, and returns the names of the sessions that have one.
func decorateTurns(s *Snapshot, calls []activity.CallView, now time.Time) map[string]turnName {
	byTurn := map[string]*activity.CallView{}
	for i := range calls {
		if id := calls[i].TurnID; id != "" {
			byTurn[id] = &calls[i] // the newest: a retry follows the call it replaces
		}
	}
	names := map[string]turnName{}
	for i := range s.Finished {
		t := &s.Finished[len(s.Finished)-1-i]
		names[t.Session] = turnName{t.Name, t.Private}
	}
	for i := range s.Turns {
		t := &s.Turns[i]
		names[t.Session] = turnName{t.Name, t.Private}
		t.Seconds = max(now.Sub(t.StartedAt).Seconds(), 0)
		if t.State == StateQueued {
			continue
		}
		t.State = StateBusy
		if c := byTurn[t.ID]; c != nil {
			cc := *c
			t.Call = &cc
			if t.Stats.Model == "" {
				t.Stats.Provider, t.Stats.Model = c.Provider, c.Model
			}
			switch c.Stage {
			case activity.StageWaiting:
				t.State = StateWaiting
			case activity.StageReading:
				t.State = StateReading
			case activity.StageWriting:
				t.State = StateWriting
			}
			continue
		}
		if len(t.Stats.ToolsActive) > 0 {
			t.State, t.Tool = StateTool, t.Stats.ToolsActive[0].Name
		}
	}
	return names
}
