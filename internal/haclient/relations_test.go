package haclient

import (
	"strings"
	"sync"
	"testing"

	"conduit/internal/entities/ha"
)

// relSink is a sink that takes relations.
type relSink struct {
	recSink
	rmu  sync.Mutex
	ids  []string
	sets []map[string]ha.AutomationRefs
}

func (s *relSink) Automations() []string {
	s.rmu.Lock()
	defer s.rmu.Unlock()
	return s.ids
}

func (s *relSink) SetRelations(refs map[string]ha.AutomationRefs) {
	s.rmu.Lock()
	defer s.rmu.Unlock()
	s.sets = append(s.sets, refs)
}

func (s *relSink) last() (int, map[string]ha.AutomationRefs) {
	s.rmu.Lock()
	defer s.rmu.Unlock()
	if len(s.sets) == 0 {
		return 0, nil
	}
	return len(s.sets), s.sets[len(s.sets)-1]
}

func TestRelationsReadAndReread(t *testing.T) {
	f := newFakeHA(t)
	f.automations = map[string]string{
		"automation.porch": `{"alias":"Secret words","triggers":[{"trigger":"state","entity_id":"binary_sensor.porch"}],"actions":[{"action":"light.turn_on","target":{"entity_id":"light.porch"}}]}`,
	}
	sink := &relSink{ids: []string{"automation.gone", "automation.porch"}}
	logs := &syncBuffer{}
	c := newTestClient(t, f, logs)
	start(t, c, sink)
	waitFor(t, "relations", func() bool { n, _ := sink.last(); return n == 1 })
	_, got := sink.last()
	if len(got) != 1 || len(got["automation.porch"].Triggers) != 1 || got["automation.porch"].Targets[0].Entity != "light.porch" {
		t.Fatalf("relations %+v", got)
	}
	// An edited automation is read again.
	f.push(map[string]any{"event_type": "automation_reloaded", "data": map[string]any{}})
	waitFor(t, "a second round", func() bool { n, _ := sink.last(); return n == 2 })
	if strings.Contains(logs.String(), "Secret words") {
		t.Error("a configuration reached the log")
	}
}

func TestRelationsRefused(t *testing.T) {
	f := newFakeHA(t)
	f.automationsRefused = "unauthorized"
	sink := &relSink{ids: []string{"automation.a", "automation.b"}}
	logs := &syncBuffer{}
	c := newTestClient(t, f, logs)
	start(t, c, sink)
	waitFor(t, "the refusal", func() bool { n, _ := sink.last(); return n == 1 })
	if _, got := sink.last(); len(got) != 0 {
		t.Errorf("relations %+v", got)
	}
	asked := 0
	for _, m := range f.messages(0) {
		if m == "automation/config" {
			asked++
		}
	}
	if asked != 1 {
		t.Errorf("asked %d times after a refusal", asked)
	}
	if strings.Count(logs.String(), "automations are shown without") != 1 {
		t.Errorf("log %s", logs.String())
	}
	if h := c.Health(); !h.Connected {
		t.Error("a refusal cost the connection")
	}
}
