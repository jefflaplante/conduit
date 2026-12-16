package entities

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

// Synthetic zigbee2mqtt bridge/devices payload. Every name and address is
// made up.
const devicesFixture = `[
 {"ieee_address":"0x0000000000000000","type":"Coordinator","friendly_name":"Coordinator","definition":null},
 {"ieee_address":"0x00000000000000a1","type":"Router","friendly_name":"Kitchen ceiling","disabled":false,
  "definition":{"exposes":[
   {"type":"light","features":[
     {"type":"binary","name":"state","property":"state","access":7,"value_on":"ON","value_off":"OFF","value_toggle":"TOGGLE"},
     {"type":"numeric","name":"brightness","property":"brightness","access":7,"value_min":0,"value_max":254},
     {"type":"numeric","name":"color_temp","property":"color_temp","access":7,"value_min":153,"value_max":454,"unit":"mired"}]},
   {"type":"numeric","name":"linkquality","property":"linkquality","access":1,"unit":"lqi"}]}},
 {"ieee_address":"0x00000000000000a2","type":"Router","friendly_name":"Desk lamp",
  "definition":{"exposes":[
   {"type":"switch","features":[{"type":"binary","name":"state","property":"state","access":7,"value_on":"ON","value_off":"OFF"}]}]}},
 {"ieee_address":"0x00000000000000a3","type":"Router","friendly_name":"Hall switch",
  "definition":{"exposes":[
   {"type":"switch","endpoint":"l1","features":[{"type":"binary","name":"state","property":"state_l1","access":7,"value_on":"ON","value_off":"OFF","endpoint":"l1"}]},
   {"type":"switch","endpoint":"l2","features":[{"type":"binary","name":"state","property":"state_l2","access":7,"value_on":"ON","value_off":"OFF","endpoint":"l2"}]}]}},
 {"ieee_address":"0x00000000000000a4","type":"Router","friendly_name":"Coffee plug",
  "definition":{"exposes":[
   {"type":"switch","features":[{"type":"binary","name":"state","property":"state","access":7,"value_on":"ON","value_off":"OFF"}]},
   {"type":"numeric","name":"power","property":"power","access":5,"unit":"W"},
   {"type":"numeric","name":"energy","property":"energy","access":5,"unit":"kWh"},
   {"type":"numeric","name":"voltage","property":"voltage","access":5,"unit":"V"}]}},
 {"ieee_address":"0x00000000000000a5","type":"EndDevice","friendly_name":"Back door",
  "definition":{"exposes":[
   {"type":"binary","name":"contact","property":"contact","access":1,"value_on":true,"value_off":false},
   {"type":"numeric","name":"battery","property":"battery","access":1,"unit":"%"}]}},
 {"ieee_address":"0x00000000000000a6","type":"EndDevice","friendly_name":"Hallway motion",
  "definition":{"exposes":[
   {"type":"binary","name":"occupancy","property":"occupancy","access":1,"value_on":true,"value_off":false},
   {"type":"numeric","name":"illuminance","property":"illuminance","access":1,"unit":"lx"},
   {"type":"numeric","name":"temperature","property":"temperature","access":1,"unit":"°C"},
   {"type":"numeric","name":"battery","property":"battery","access":1,"unit":"%"}]}},
 {"ieee_address":"0x00000000000000a7","type":"Router","friendly_name":"Garage door",
  "definition":{"exposes":[
   {"type":"cover","features":[
     {"type":"enum","name":"state","property":"state","access":3,"values":["OPEN","CLOSE","STOP"]},
     {"type":"numeric","name":"position","property":"position","access":7,"value_min":0,"value_max":100}]}]}},
 {"ieee_address":"0x00000000000000a8","type":"EndDevice","friendly_name":"Front door",
  "definition":{"exposes":[
   {"type":"lock","features":[
     {"type":"binary","name":"state","property":"state","access":7,"value_on":"LOCK","value_off":"UNLOCK"},
     {"type":"enum","name":"lock_state","property":"lock_state","access":1,"values":["not_fully_locked","locked","unlocked"]}]},
   {"type":"numeric","name":"battery","property":"battery","access":1,"unit":"%"}]}},
 {"ieee_address":"0x00000000000000a9","type":"Router","friendly_name":"Upstairs/Bedroom lamp",
  "definition":{"exposes":[
   {"type":"light","features":[{"type":"binary","name":"state","property":"state","access":7,"value_on":"ON","value_off":"OFF"}]}]}},
 {"ieee_address":"0x00000000000000aa","type":"Router","friendly_name":"Old lamp","disabled":true,
  "definition":{"exposes":[
   {"type":"light","features":[{"type":"binary","name":"state","property":"state","access":7}]}]}},
 {"ieee_address":"0x00000000000000ab","type":"EndDevice","friendly_name":"Unknown thing","definition":null}
]`

// fixtureIDs is every entity the fixture should produce.
var fixtureIDs = []string{
	"binary_sensor.back_door_contact",
	"binary_sensor.hallway_motion_occupancy",
	"cover.garage_door",
	"light.kitchen_ceiling",
	"light.upstairs_bedroom_lamp",
	"lock.front_door",
	"sensor.back_door_battery",
	"sensor.coffee_plug_energy",
	"sensor.coffee_plug_power",
	"sensor.hallway_motion_battery",
	"sensor.hallway_motion_illuminance",
	"sensor.hallway_motion_temperature",
	"switch.coffee_plug",
	"switch.desk_lamp",
	"switch.hall_switch_l1",
	"switch.hall_switch_l2",
}

type published struct {
	topic   string
	payload string
}

// fakePublisher records publishes; err, when set, is returned instead.
// The source's own asks for state (<base>/<name>/get, z2m_ask.go) leave on
// a goroutine of their own, so they are kept apart in gets: msgs, last and
// count are the commands.
type fakePublisher struct {
	mu   sync.Mutex
	msgs []published
	gets []published
	err  error
}

func (p *fakePublisher) Publish(_ context.Context, topic string, payload []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return p.err
	}
	if strings.HasSuffix(topic, "/get") {
		p.gets = append(p.gets, published{topic, string(payload)})
		return nil
	}
	p.msgs = append(p.msgs, published{topic, string(payload)})
	return nil
}

// fail makes every later publish return err (nil: publish again).
func (p *fakePublisher) fail(err error) {
	p.mu.Lock()
	p.err = err
	p.mu.Unlock()
}

// asks waits until want asks for state have been published and nothing
// more follows, and returns them by topic.
func (p *fakePublisher) asks(t *testing.T, want int) map[string]string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		p.mu.Lock()
		n := len(p.gets)
		p.mu.Unlock()
		if n >= want || time.Now().After(deadline) {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	time.Sleep(30 * time.Millisecond) // anything more would have left by now
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.gets) != want {
		t.Fatalf("%d asks for state, want %d: %v", len(p.gets), want, p.gets)
	}
	out := map[string]string{}
	for _, g := range p.gets {
		if _, dup := out[g.topic]; dup {
			t.Fatalf("%s was asked twice", g.topic)
		}
		out[g.topic] = g.payload
	}
	return out
}

func (p *fakePublisher) last(t *testing.T) published {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.msgs) == 0 {
		t.Fatal("nothing was published")
	}
	return p.msgs[len(p.msgs)-1]
}

func (p *fakePublisher) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.msgs)
}

// fakeClock is a settable clock.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *fakeClock {
	return &fakeClock{t: time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// newZ2MFixture returns a registry and a zigbee2mqtt source fed with the
// device fixture.
func newZ2MFixture(t *testing.T, policy *Policy) (*Registry, *Z2M, *fakePublisher, *fakeClock) {
	t.Helper()
	clock := newClock()
	reg := newReg(t, RegistryOptions{Policy: policy, Now: clock.Now})
	pub := &fakePublisher{}
	z, err := NewZ2M(Z2MConfig{}, reg, pub)
	if err != nil {
		t.Fatal(err)
	}
	if err := z.HandleMessage("zigbee2mqtt/bridge/devices", []byte(devicesFixture), true); err != nil {
		t.Fatal(err)
	}
	return reg, z, pub, clock
}

func mustGet(t *testing.T, reg *Registry, id string) Entity {
	t.Helper()
	e, ok := reg.Get(id)
	if !ok {
		t.Fatalf("%s not in registry", id)
	}
	return e
}

func send(t *testing.T, z *Z2M, topic, payload string) {
	t.Helper()
	if err := z.HandleMessage(topic, []byte(payload), false); err != nil {
		t.Fatalf("HandleMessage(%s): %v", topic, err)
	}
}

// fakeSource is a source for entities of any domain, for commander tests.
type fakeSource struct {
	name string
	mu   sync.Mutex
	got  []Command
	code string // last code seen in the context
	err  error
	// exec, when set, decides the outcome from the code and command
	// instead of err.
	exec func(code string, c Command) error
}

func (f *fakeSource) Name() string { return f.name }

func (f *fakeSource) Execute(ctx context.Context, _ Entity, c Command) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.got = append(f.got, c)
	code, _ := CodeFromContext(ctx)
	f.code = code.Reveal()
	if f.exec != nil {
		return f.exec(f.code, c)
	}
	return f.err
}

func (f *fakeSource) setErr(err error) {
	f.mu.Lock()
	f.err = err
	f.mu.Unlock()
}

func (f *fakeSource) lastCode() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.code
}

func (f *fakeSource) calls() []Command {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Command(nil), f.got...)
}

var errBroker = errors.New("broker unreachable")

func jsonOf(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// newReg returns a registry that is closed when the test ends.
func newReg(t *testing.T, opts RegistryOptions) *Registry {
	t.Helper()
	r := NewRegistry(opts)
	t.Cleanup(func() { r.Close(); <-r.Done() })
	return r
}

// batchRec records subscriber batches; all() waits for delivery first.
type batchRec struct {
	mu  sync.Mutex
	b   [][]Entity
	reg *Registry
}

func recordBatches(t *testing.T, reg *Registry) *batchRec {
	t.Helper()
	reg.disp.flush() // only changes from now on
	r := &batchRec{reg: reg}
	cancel := reg.Subscribe(func(c Change) {
		if c.Resync {
			t.Errorf("unexpected resync")
		}
		r.mu.Lock()
		r.b = append(r.b, c.Entities)
		r.mu.Unlock()
	})
	t.Cleanup(cancel)
	return r
}

func (r *batchRec) all() [][]Entity {
	r.reg.disp.flush()
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([][]Entity(nil), r.b...)
}

// compile runs Compile for the entity the registry holds under id (or a
// bare Entity for an unknown id).
func compile(t *testing.T, reg *Registry, z *Z2M, id string, c Command) (MQTTPublish, error) {
	t.Helper()
	e, ok := reg.Get(id)
	if !ok {
		e = Entity{ID: id}
	}
	c.Entity = id
	return z.Compile(e, c)
}
