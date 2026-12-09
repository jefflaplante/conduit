package ha

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"conduit/internal/entities"
)

// fakeCaller records service calls. err, when set, decides each call's
// result.
type fakeCaller struct {
	mu    sync.Mutex
	calls []recorded
	err   func(domain, service string) error
}

type recorded struct {
	Domain, Service string
	Data            map[string]any
}

func (f *fakeCaller) CallService(_ context.Context, domain, service string, data map[string]any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := make(map[string]any, len(data))
	for k, v := range data {
		cp[k] = v
	}
	f.calls = append(f.calls, recorded{domain, service, cp})
	if f.err != nil {
		return f.err(domain, service)
	}
	return nil
}

func (f *fakeCaller) recorded() []recorded {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recorded(nil), f.calls...)
}

func newRegistry(t *testing.T) *entities.Registry {
	t.Helper()
	reg := entities.NewRegistry(entities.RegistryOptions{
		MaxEntities: 10000,
		Now:         func() time.Time { return time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC) },
	})
	t.Cleanup(reg.Close)
	return reg
}

// newSource returns a source with a fake caller. A nil cfg means the
// defaults.
func newSource(t *testing.T, cfg *Config) (*Source, *entities.Registry, *fakeCaller) {
	t.Helper()
	reg := newRegistry(t)
	fc := &fakeCaller{}
	c := Config{}
	if cfg != nil {
		c = *cfg
	}
	s, err := New(c, reg, fc)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	must(t, s.SetConnected(true)) // the WebSocket is up unless a test says otherwise
	return s, reg, fc
}

func st(id, state string, attrs map[string]any) StateEvent {
	return StateEvent{EntityID: id, State: state, Attributes: attrs}
}

// attrs decodes a JSON object the way a transport does, so fixtures carry
// float64 numbers, []any lists and nulls.
func attrs(t *testing.T, js string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(js), &m); err != nil {
		t.Fatalf("bad fixture %s: %v", js, err)
	}
	return m
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func get(t *testing.T, reg *entities.Registry, id string) entities.Entity {
	t.Helper()
	e, ok := reg.Get(id)
	if !ok {
		t.Fatalf("%s not in registry", id)
	}
	return e
}

func ctxBG() context.Context { return context.Background() }

// setRegs applies registries fetched now (clearing pending marks).
func setRegs(s *Source, e []RegistryEntry, d []Device, a []Area) error {
	return s.SetRegistries(Registries{Entries: e, Devices: d, Areas: a, Generation: s.RegistryGeneration()})
}
