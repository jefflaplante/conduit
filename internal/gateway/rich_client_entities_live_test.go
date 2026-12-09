package gateway

import (
	"encoding/json"
	"log/slog"
	"math"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"conduit/internal/entities"
	"conduit/internal/surface"
)

// Live values (home contract v1.3, section 6): `source` references are
// shown for state but never for commands; sparks bound to the state get
// history in snapshots only.

func sourceNode(typ, entity, attribute string) map[string]interface{} {
	src := map[string]interface{}{"entity": entity}
	if attribute != "" {
		src["attribute"] = attribute
	}
	n := map[string]interface{}{"type": typ, "source": src}
	if typ == "metric" {
		n["label"] = "x"
	}
	return n
}

func (eh *entityHarness) setScene(t *testing.T, key string, kids ...interface{}) {
	t.Helper()
	root := surface.Node{"type": "stack", "children": kids}
	if _, err := eh.gw.surface.Apply(key, &surface.Op{Op: surface.OpCanvasSet, Canvas: &surface.Canvas{Root: root}}); err != nil {
		t.Fatal(err)
	}
}

// A lock and an alarm referenced only through `source` get state (in the
// snapshot and as deltas) but a tap on them is not_shown, exactly as for
// an entity on no scene; the entity node beside them stays commandable.
func TestSourceOnlyEntitiesGetStateButNoCommands(t *testing.T) {
	eh := newEntityHarness(t, true)
	eh.setScene(t, eh.key,
		map[string]interface{}{"type": "entity", "entity": "light.kitchen_ceiling"},
		sourceNode("metric", "lock.front_door", ""),
		sourceNode("gauge", "alarm_control_panel.house", ""),
		sourceNode("spark", "cover.garage_door", "position"),
	)
	c := eh.client(t, "owner", eh.key)
	c.setHomeCapable(false)
	eh.gw.helloEntities(c, true)
	m := eh.entityFrame(t, c)
	want := []string{"alarm_control_panel.house", "cover.garage_door", "light.kitchen_ceiling", "lock.front_door"}
	if m["snapshot"] != true || !reflect.DeepEqual(frameIDs(m), want) {
		t.Fatalf("snapshot = %v", frameIDs(m))
	}
	for id, e := range frameEntities(m) {
		if _, has := e["history"]; has {
			t.Errorf("%s carries history without a state spark: %v", id, e)
		}
	}

	for _, tc := range []struct{ id, action, value string }{
		{"lock.front_door", "unlock", ""},
		{"lock.front_door", "lock", ""},
		{"alarm_control_panel.house", "disarm", ""},
		{"alarm_control_panel.house", "arm", `{"mode":"home"}`},
		{"cover.garage_door", "open", ""},
	} {
		r := eh.command(t, c, entityCmd("ec_"+tc.action, tc.id, tc.action, tc.value, "", ""))
		wantEntityResult(t, r, "ec_"+tc.action, tc.id, "not_shown")
	}
	if pubs := eh.mqtt.published(); len(pubs) != 0 {
		t.Fatalf("published %+v", pubs)
	}
	if eh.alarm.count() != 0 {
		t.Fatal("alarm disarmed")
	}
	r := eh.command(t, c, entityCmd("ec_light", "light.kitchen_ceiling", "turn_on", "", "", ""))
	wantEntityResult(t, r, "ec_light", "light.kitchen_ceiling", "ok")

	// State still flows for the source-only lock.
	eh.h.handleMessage("zigbee2mqtt/Front door", []byte(`{"state":"UNLOCK"}`), false)
	eh.waitPending(t, "lock.front_door", "unlocked")
	m = eh.entityFrame(t, c)
	if m["snapshot"] != nil || frameEntities(m)["lock.front_door"]["state"] != "unlocked" {
		t.Fatalf("delta = %v", m)
	}
}

// commandableEntities consults entity nodes only, on the home screen too.
func TestCommandableEntitiesIgnoreSources(t *testing.T) {
	eh := newEntityHarness(t, true)
	if _, err := eh.gw.surface.ApplyHome(&surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{ID: "door",
		Root: surface.Node{"type": "stack", "children": []interface{}{sourceNode("metric", "lock.front_door", "")}}}}); err != nil {
		t.Fatal(err)
	}
	eh.setScene(t, eh.other, sourceNode("spark", "cover.garage_door", ""))
	c := eh.client(t, "owner", eh.other)
	if set := eh.gw.commandableEntities(c); !reflect.DeepEqual(set.ids, map[string]struct{}{"switch.desk_lamp": {}}) {
		t.Fatalf("commandable = %v", set)
	}
	st := eh.gw.stateEntities(c)
	if !reflect.DeepEqual(st.ordered, []string{"lock.front_door", "switch.desk_lamp", "cover.garage_door"}) {
		t.Fatalf("state = %v", st.ordered)
	}
	if !reflect.DeepEqual(st.sparks, map[string]struct{}{"cover.garage_door": {}}) {
		t.Fatalf("sparks = %v", st.sparks)
	}
}

func historyOf(t *testing.T, e map[string]interface{}) []float64 {
	t.Helper()
	raw, has := e["history"]
	if !has {
		return nil
	}
	var out []float64
	for _, x := range raw.([]interface{}) {
		out = append(out, x.(float64))
	}
	return out
}

func (eh *entityHarness) flow(t *testing.T, v string) {
	t.Helper()
	eh.h.handleMessage("acme/water/state", []byte(`{"flow":`+v+`}`), false)
	eh.waitPending(t, "sensor.water_flow", v)
}

// A spark bound to the state: its first snapshot starts from the current
// reading, later snapshots carry every change (duplicates not recorded),
// and deltas never carry history.
func TestSparkHistoryInSnapshotsOnly(t *testing.T) {
	eh := newEntityHarness(t, true)
	eh.setScene(t, eh.key, sourceNode("spark", "sensor.water_flow", ""))
	c := eh.client(t, "owner", eh.key)
	m := eh.entityFrame(t, c)
	if got := historyOf(t, frameEntities(m)["sensor.water_flow"]); !reflect.DeepEqual(got, []float64{3}) {
		t.Fatalf("first snapshot history %v", got)
	}
	if _, has := frameEntities(m)["switch.desk_lamp"]["history"]; has {
		t.Fatal("history on an entity without a spark")
	}
	for _, v := range []string{"4", "5"} {
		eh.flow(t, v)
		d := eh.entityFrame(t, c)
		if d["snapshot"] != nil {
			t.Fatalf("expected a delta: %v", d)
		}
		if _, has := frameEntities(d)["sensor.water_flow"]["history"]; has {
			t.Fatalf("delta carries history: %v", d)
		}
	}
	eh.gw.resendEntitySnapshot(c)
	m = eh.entityFrame(t, c)
	if got := historyOf(t, frameEntities(m)["sensor.water_flow"]); !reflect.DeepEqual(got, []float64{3, 4, 5}) {
		t.Fatalf("history %v", got)
	}
}

// A spark bound to an attribute gets no history (v1.4): the client starts
// it from the current reading.
func TestSparkAttributeBindingHasNoHistory(t *testing.T) {
	eh := newEntityHarness(t, true)
	eh.setScene(t, eh.key, sourceNode("spark", "sensor.water_flow", "battery"))
	c := eh.client(t, "owner", eh.key)
	m := eh.entityFrame(t, c)
	e, ok := frameEntities(m)["sensor.water_flow"]
	if !ok {
		t.Fatalf("source entity not shown: %v", frameIDs(m))
	}
	if _, has := e["history"]; has {
		t.Fatalf("attribute spark has history: %v", e)
	}
}

// A home tile's spark is recorded with no client connected, so the trend
// is there when the client comes.
func TestHomeSparkRecordsWithoutClients(t *testing.T) {
	eh := newEntityHarness(t, true)
	if _, err := eh.gw.surface.ApplyHome(&surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{ID: "flow",
		Root: surface.Node{"type": "stack", "children": []interface{}{sourceNode("spark", "sensor.water_flow", "")}}}}); err != nil {
		t.Fatal(err)
	}
	eh.h.push.tick() // no clients: references the home spark and records 3
	eh.h.handleMessage("acme/water/state", []byte(`{"flow":6}`), false)
	deadline := time.Now().Add(3 * time.Second)
	for !reflect.DeepEqual(eh.h.push.hist.Points("sensor.water_flow"), []float64{3, 6}) {
		if time.Now().After(deadline) {
			t.Fatalf("points %v", eh.h.push.hist.Points("sensor.water_flow"))
		}
		time.Sleep(5 * time.Millisecond)
	}
	c := eh.client(t, "kiosk", "")
	m := eh.entityFrame(t, c)
	if got := historyOf(t, frameEntities(m)["sensor.water_flow"]); !reflect.DeepEqual(got, []float64{3, 6}) {
		t.Fatalf("history %v", got)
	}
}

// An entry whose history does not fit the frame is sent without it,
// never dropped; others keep theirs.
func TestFitDropsHistoryNotTheEntity(t *testing.T) {
	hist := make([]float64, entities.DefaultHistoryPoints)
	for i := range hist {
		hist[i] = 1234.5678 + float64(i)
	}
	small := entities.Entity{ID: "sensor.a", Domain: "sensor", State: "1", History: []float64{1}}
	big := entities.Entity{ID: "sensor.desk_plug_power", Domain: "sensor", State: "2", History: hist}
	smallSize, _ := entrySize(small)
	bare := big
	bare.History = nil
	bareSize, _ := entrySize(bare)

	p := &entityPusher{maxBytes: frameOverhead + smallSize + bareSize + 4}
	in, rest := p.fit([]entities.Entity{small, big}, 0)
	if len(in) != 2 || rest != nil {
		t.Fatalf("fit %d (rest %d), want both entities", len(in), len(rest))
	}
	if in[0].History == nil || in[1].History != nil {
		t.Fatalf("histories: %v / %v", in[0].History, in[1].History)
	}
	// With room, the history stays.
	p.maxBytes = maxEntitySnapshotBytes
	in, _ = p.fit([]entities.Entity{small, big}, 0)
	if len(in) != 2 || len(in[1].History) != len(hist) {
		t.Fatalf("fit %d history %d", len(in), len(in[1].History))
	}
}

// An entry that cannot be encoded is skipped with one warning, even as the
// first entry, so the sequence (and a snapshot's remainder) always
// advances.
func TestFitSkipsUnencodableEntries(t *testing.T) {
	logs := &syncBuffer{}
	p := &entityPusher{g: &Gateway{logger: slog.New(slog.NewTextHandler(logs, nil))}, maxBytes: maxEntitySnapshotBytes}
	bad := entities.Entity{ID: "sensor.broken\a\u202e", Attributes: map[string]any{"x": math.NaN()}}
	ok1 := entities.Entity{ID: "sensor.a", State: "1"}
	ok2 := entities.Entity{ID: "sensor.b", State: "2"}
	in, rest := p.fit([]entities.Entity{bad, ok1, bad, ok2}, 0)
	if len(in) != 2 || in[0].ID != "sensor.a" || in[1].ID != "sensor.b" || rest != nil {
		t.Fatalf("in %v rest %v", entityIDs(in), entityIDs(rest))
	}
	// Only bad entries: nothing in, nothing left, no stall.
	if in, rest := p.fit([]entities.Entity{bad}, 0); in != nil || rest != nil {
		t.Fatalf("in %v rest %v", in, rest)
	}
	out := logs.String()
	if strings.Count(out, "could not be encoded") != 1 || !strings.Contains(out, "entity=sensor.broken ") && !strings.Contains(out, "entity=sensor.broken\n") ||
		strings.ContainsAny(out, "\a\u202e") {
		t.Fatalf("log: %s", out)
	}
	// The data in a frame built from what fit accepted encodes.
	if _, err := json.Marshal(in); err != nil {
		t.Fatal(err)
	}
}

// Adding a spark bound to the state of an entity the client is already
// shown (or switching a spark from an attribute to the state) changes no
// id, but sends a snapshot so the history arrives; removing it does not.
func TestSparkGainedOnShownEntitySendsSnapshot(t *testing.T) {
	eh := newEntityHarness(t, true)
	eh.setScene(t, eh.key, sourceNode("spark", "sensor.water_flow", "battery"))
	c := eh.client(t, "owner", eh.key)
	if m := eh.entityFrame(t, c); m["snapshot"] != true {
		t.Fatalf("first frame %v", m)
	}
	eh.setScene(t, eh.key, sourceNode("spark", "sensor.water_flow", ""))
	m := eh.entityFrame(t, c)
	if m["snapshot"] != true {
		t.Fatalf("no snapshot after the spark moved to the state: %v", m)
	}
	if got := historyOf(t, frameEntities(m)["sensor.water_flow"]); !reflect.DeepEqual(got, []float64{3}) {
		t.Fatalf("history %v", got)
	}
	// Back to the attribute: same ids, a spark lost, no frame.
	eh.setScene(t, eh.key, sourceNode("spark", "sensor.water_flow", "battery"))
	eh.noEntityFrame(t, c)
	// An entity node beside a new state spark on it: still a snapshot.
	eh.setScene(t, eh.key, map[string]interface{}{"type": "entity", "entity": "sensor.water_flow"},
		sourceNode("spark", "sensor.water_flow", ""))
	if m := eh.entityFrame(t, c); m["snapshot"] != true {
		t.Fatalf("no snapshot after a spark was added: %v", m)
	}
}

// With no source in any scene and no area, an entity_state frame is
// exactly what it was before live values.
func TestEntityFrameUnchangedWithoutSources(t *testing.T) {
	eh := newEntityHarness(t, true)
	c := eh.client(t, "owner", eh.key)
	m := eh.entityFrame(t, c)
	b, err := json.Marshal(m["entities"])
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), `"history"`) || strings.Contains(string(b), `"area"`) {
		t.Fatalf("new keys in an old-style frame: %s", b)
	}
}

// loadCounter is a surface persister that holds one saved session and
// counts loads.
type loadCounter struct {
	mu    sync.Mutex
	key   string
	saved *surface.Op
	loads int
}

func (l *loadCounter) SaveSurface(string, *surface.Op) error { return nil }
func (l *loadCounter) DeleteSurface(string) error            { return nil }
func (l *loadCounter) LoadSurface(key string) (*surface.Op, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.loads++
	if key == l.key {
		return l.saved, nil
	}
	return nil, nil
}

func (l *loadCounter) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.loads
}

// The once-a-second spark reference pass reads only sessions in memory: a
// client whose active session is only on disk makes it neither load nor
// evict anything; the snapshot path still loads it.
func TestReferenceSparksNeverLoadsSessions(t *testing.T) {
	eh := newEntityHarness(t, true)
	disk := &loadCounter{key: "cold_session", saved: &surface.Op{Op: surface.OpSnapshot, Rev: 3, Canvas: &surface.Canvas{
		Root: surface.Node{"type": "spark", "source": map[string]interface{}{"entity": "sensor.water_flow"}}}}}
	eh.gw.surface.Store().SetPersister(disk)
	c := eh.client(t, "owner", "cold_session")
	work := []entityWork{{ec: &entityClient{client: c}}}
	eh.h.push.referenceSparks(work)
	if disk.count() != 0 {
		t.Fatalf("the periodic pass loaded %d times", disk.count())
	}
	if eh.h.push.hist.Tracked() != 0 {
		t.Fatalf("tracked %d from a session not in memory", eh.h.push.hist.Tracked())
	}
	// The snapshot path loads it, and from then on the pass sees it.
	m := eh.entityFrame(t, c)
	if _, ok := frameEntities(m)["sensor.water_flow"]; !ok || disk.count() == 0 {
		t.Fatalf("snapshot %v loads %d", frameIDs(m), disk.count())
	}
	eh.h.push.refAt = time.Time{}
	eh.h.push.referenceSparks(work)
	if eh.h.push.hist.Points("sensor.water_flow") == nil {
		t.Fatal("in-memory session not referenced")
	}
}
