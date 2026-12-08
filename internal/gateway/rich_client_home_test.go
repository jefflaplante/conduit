package gateway

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"conduit/internal/database"
	"conduit/internal/protocol"
	"conduit/internal/scheduler"
	"conduit/internal/surface"
)

func openHomeDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "gateway.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := database.RunMigrations(db); err != nil {
		t.Fatalf("RunMigrations: %v", err)
	}
	return db
}

// The home screen must survive a restart: what one hub saves, a fresh hub
// over the same database shows.
func TestHomeScreenSurvivesRestart(t *testing.T) {
	db := openHomeDB(t)
	store := homeStore{db: func() *sql.DB { return db }}

	hub := surface.NewHub(surface.NewStore(surface.DefaultLimits(), 0))
	hub.SetHomePersister(store)
	hub.SetRefreshScheduler(nopRefresher{})
	put := func(id string, order int, hidden bool, refresh *surface.Refresh) {
		t.Helper()
		span := 0
		if id == "weather" {
			span = 3
		}
		res, err := hub.ApplyHome(&surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{
			ID: id, Title: "Tile " + id, Order: order, Hidden: hidden, Refresh: refresh, Span: span,
			Root: surface.Node{"type": "metric", "label": "Now", "value": "12"},
		}})
		if err != nil || len(res.Warnings) != 0 {
			t.Fatalf("put %s: %v %+v", id, err, res)
		}
	}
	put("weather", 2, false, &surface.Refresh{Every: "30m", Instructions: "Forecast for the user's town"})
	put("news", 0, true, nil)
	put("gone", 0, false, nil)
	if _, err := hub.ApplyHome(&surface.Op{Op: surface.OpWidgetRemove, WidgetID: "gone"}); err != nil {
		t.Fatal(err)
	}

	again := surface.NewHub(surface.NewStore(surface.DefaultLimits(), 0))
	again.SetHomePersister(store)
	snap, err := again.HomeSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Widgets) != 2 {
		t.Fatalf("restored %d tiles, want 2", len(snap.Widgets))
	}
	byID := map[string]*surface.Widget{}
	for _, w := range snap.Widgets {
		byID[w.ID] = w
	}
	w := byID["weather"]
	if w == nil || w.Title != "Tile weather" || w.Order != 2 || w.Span != 3 || w.Hidden || w.Slot != surface.HomeScope ||
		w.Refresh == nil || w.Refresh.Every != "30m" || w.Refresh.Instructions != "Forecast for the user's town" ||
		w.UpdatedAt == "" || w.Root["value"] != "12" {
		t.Fatalf("weather restored as %+v", w)
	}
	if n := byID["news"]; n == nil || !n.Hidden || n.Refresh != nil {
		t.Fatalf("news restored as %+v", n)
	}
}

type nopRefresher struct{}

func (nopRefresher) SetRefresh(*surface.Widget, string) error { return nil }
func (nopRefresher) ClearRefresh(string) error                { return nil }

func TestHomeStoreWithoutDatabase(t *testing.T) {
	store := homeStore{db: func() *sql.DB { return nil }}
	if _, err := store.LoadHome(); err == nil {
		t.Error("LoadHome with no database should fail, not report an empty home")
	}
	if err := store.SaveHome(nil); err == nil {
		t.Error("SaveHome with no database should fail")
	}
}

// fakeScheduler records the jobs the home refresher manages.
type fakeScheduler struct {
	scheduler.SchedulerInterface
	jobs map[string]*scheduler.Job
	adds int
}

func (f *fakeScheduler) AddJob(job *scheduler.Job) error {
	f.jobs[job.ID] = job
	f.adds++
	return nil
}
func (f *fakeScheduler) GetJob(id string) (*scheduler.Job, error) {
	if j, ok := f.jobs[id]; ok {
		return j, nil
	}
	return nil, fmt.Errorf("job %s not found", id)
}
func (f *fakeScheduler) RemoveJob(id string) error {
	if _, ok := f.jobs[id]; !ok {
		return fmt.Errorf("job %s not found", id)
	}
	delete(f.jobs, id)
	return nil
}

func TestHomeRefresherManagesOneJobPerTile(t *testing.T) {
	sched := &fakeScheduler{jobs: map[string]*scheduler.Job{}}
	r := homeRefresher{g: &Gateway{scheduler: sched}}
	w := &surface.Widget{
		ID: "weather", Title: "Weather\nnow",
		Refresh: &surface.Refresh{Every: "30m", Instructions: "Forecast for the user's town"},
	}
	if err := r.SetRefresh(w, "7,37 * * * *"); err != nil {
		t.Fatal(err)
	}
	job := sched.jobs["home-refresh-weather"]
	if job == nil || job.Type != scheduler.JobTypeGo || !job.Enabled || job.Schedule != "7,37 * * * *" || job.Target != "" {
		t.Fatalf("job = %+v", job)
	}
	if strings.ContainsAny(job.Name, "\r\n") {
		t.Errorf("job name carries a line break: %q", job.Name)
	}
	for _, want := range []string{`"weather"`, "Forecast for the user's town", `slot "home"`, "Do not message anyone"} {
		if !strings.Contains(job.Command, want) {
			t.Errorf("prompt is missing %q", want)
		}
	}

	// Restoring an identical job (startup reconcile) must not replace it,
	// even after the scheduler normalized the schedule to six fields.
	job.Schedule = "0 7,37 * * * *"
	if err := r.SetRefresh(w, "7,37 * * * *"); err != nil || sched.adds != 1 {
		t.Fatalf("identical job re-added: adds=%d err=%v", sched.adds, err)
	}
	// A changed schedule does replace it.
	if err := r.SetRefresh(w, "12 * * * *"); err != nil || sched.adds != 2 {
		t.Fatalf("changed schedule not applied: adds=%d err=%v", sched.adds, err)
	}

	if err := r.ClearRefresh("weather"); err != nil || len(sched.jobs) != 0 {
		t.Fatalf("clear: %v, jobs=%v", err, sched.jobs)
	}
	if err := r.ClearRefresh("weather"); err != nil {
		t.Errorf("clearing a job that is already gone should not fail: %v", err)
	}
	if err := (homeRefresher{g: &Gateway{}}).SetRefresh(w, "12 * * * *"); err == nil {
		t.Error("SetRefresh without a scheduler should fail")
	}
}

// The canvas and the pinned widgets of a session are kept in the gateway
// DB: a store made after a restart serves them again.
func TestSessionSurfaceSurvivesRestart(t *testing.T) {
	db := openHomeDB(t)
	disk := surfaceStore{db: func() *sql.DB { return db }}

	first := surface.NewStore(surface.DefaultLimits(), 0)
	first.SetPersister(disk)
	root := surface.Node{"type": "stack", "children": []interface{}{
		map[string]interface{}{"type": "text", "value": "Rollout report"},
		map[string]interface{}{"type": "image", "media": "0123456789abcdef0123456789abcdef", "media_type": "image/png"},
	}}
	if _, err := first.Apply("s1", &surface.Op{Op: surface.OpCanvasSet, Canvas: &surface.Canvas{Title: "Report", Root: root}}); err != nil {
		t.Fatal(err)
	}

	second := surface.NewStore(surface.DefaultLimits(), 0)
	second.SetPersister(disk)
	snap := second.Snapshot("s1")
	if snap.Canvas == nil || snap.Canvas.Title != "Report" || snap.Rev != 1 {
		t.Fatalf("restored canvas = %+v", snap)
	}
	// The image a saved canvas shows is not pruned from the media store.
	if ids := disk.mediaIDs(); len(ids) != 1 || ids[0] != "0123456789abcdef0123456789abcdef" {
		t.Fatalf("media ids of saved surfaces = %v", ids)
	}

	// A surface nobody has changed for a month is dropped; a fresh one stays.
	if _, err := db.Exec(`UPDATE surface_sessions SET updated_at = '2020-01-01 00:00:00.000000000' WHERE session_key = 's1'`); err != nil {
		t.Fatal(err)
	}
	if _, err := first.Apply("s2", &surface.Op{Op: surface.OpCanvasSet, Canvas: &surface.Canvas{Root: surface.Node{"type": "text", "value": "new"}}}); err != nil {
		t.Fatal(err)
	}
	if n, err := disk.prune(); err != nil || n != 1 {
		t.Fatalf("prune removed %d, err %v", n, err)
	}
	third := surface.NewStore(surface.DefaultLimits(), 0)
	third.SetPersister(disk)
	if third.Snapshot("s1").Canvas != nil || third.Snapshot("s2").Canvas == nil {
		t.Fatal("prune kept the stale surface or dropped the fresh one")
	}
}

type recordingRefresher struct{ cleared []string }

func (r *recordingRefresher) SetRefresh(*surface.Widget, string) error { return nil }
func (r *recordingRefresher) ClearRefresh(id string) error {
	r.cleared = append(r.cleared, id)
	return nil
}

// Closing a tile in the client takes no agent turn. A tile with a refresh
// schedule keeps it and is hidden until its next change; a tile without
// one is removed. Owner connections that are shown the home screen only.
func TestUserDismissesHomeTile(t *testing.T) {
	gw, _, _ := newTestGatewayWithRouter(t)
	db := openHomeDB(t)
	store := homeStore{db: func() *sql.DB { return db }}
	hub := surface.NewHub(surface.NewStore(surface.DefaultLimits(), 0))
	hub.SetHomePersister(store)
	refresher := &recordingRefresher{}
	hub.SetRefreshScheduler(refresher)
	gw.surface = hub
	put := func(id string, refresh *surface.Refresh) {
		t.Helper()
		if _, err := hub.ApplyHome(&surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{
			ID: id, Title: "Tile " + id, Refresh: refresh, Dismissed: true, // a tool cannot set the flag
			Root: surface.Node{"type": "metric", "id": "now", "label": "Now", "value": "12"},
		}}); err != nil {
			t.Fatal(err)
		}
	}
	put("briefing", &surface.Refresh{Every: "1d", Instructions: "The day's briefing"})
	put("note", nil)
	// "id" or "id(dismissed)" for every tile, in id order.
	state := func(h *surface.Hub) string {
		snap, err := h.HomeSnapshot()
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, w := range snap.Widgets {
			name := w.ID
			if w.Dismissed {
				name += "(dismissed)"
			}
			if w.Refresh != nil {
				name += "+" + w.Refresh.Every
			}
			out = append(out, name)
		}
		return strings.Join(out, ",")
	}
	dismiss := func(c *Client, scope, id string) {
		gw.handleSurfaceDismiss(c, &protocol.SurfaceDismiss{Scope: scope, WidgetID: id})
	}
	if got := state(hub); got != "briefing+1d,note" {
		t.Fatalf("start: %q", got)
	}

	// A connection that is not shown the home screen cannot change it.
	stranger := newTestWSClient("stranger")
	dismiss(stranger, "home", "briefing")
	if msg := drainClientMessage(t, stranger); msg["type"] != "error_response" {
		t.Fatalf("a non-home client got %v, want an error", msg)
	}
	if got := state(hub); got != "briefing+1d,note" {
		t.Fatalf("after a refused dismiss: %q", got)
	}

	owner := newTestWSClient("owner")
	owner.setSurfaceCapable(true)
	owner.setHomeCapable(true)

	// Another scope, or a malformed id, is refused.
	dismiss(owner, "session", "briefing")
	dismiss(owner, "home", "not a valid id!")
	for i := 0; i < 2; i++ {
		if msg := drainClientMessage(t, owner); msg["type"] != "error_response" {
			t.Fatalf("got %v, want an error", msg)
		}
	}

	// A scheduled tile: hidden, schedule and job untouched, and saved.
	dismiss(owner, "home", "briefing")
	if got := state(hub); got != "briefing(dismissed)+1d,note" {
		t.Fatalf("after closing a scheduled tile: %q", got)
	}
	if len(refresher.cleared) != 0 {
		t.Fatalf("the refresh job was removed: %v", refresher.cleared)
	}
	again := surface.NewHub(surface.NewStore(surface.DefaultLimits(), 0))
	again.SetHomePersister(store)
	if got := state(again); got != "briefing(dismissed)+1d,note" {
		t.Fatalf("after a restart: %q", got)
	}

	// Its next refresh (a put that names no schedule) brings it back.
	if _, err := hub.ApplyHome(&surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{
		ID: "briefing", Title: "Tile briefing",
		Root: surface.Node{"type": "metric", "id": "now", "label": "Now", "value": "13"},
	}}); err != nil {
		t.Fatal(err)
	}
	if got := state(hub); got != "briefing+1d,note" {
		t.Fatalf("after the next refresh: %q", got)
	}
	// So does a patch.
	dismiss(owner, "home", "briefing")
	if _, err := hub.ApplyHome(&surface.Op{Op: surface.OpWidgetPatch, WidgetID: "briefing", NodeID: "now",
		Node: surface.Node{"type": "metric", "id": "now", "label": "Now", "value": "14"}}); err != nil {
		t.Fatal(err)
	}
	if got := state(hub); got != "briefing+1d,note" {
		t.Fatalf("after a patch: %q", got)
	}

	// A tile without a schedule is removed.
	dismiss(owner, "home", "note")
	if got := state(hub); got != "briefing+1d" {
		t.Fatalf("after closing an unscheduled tile: %q", got)
	}

	// A tile that is already gone: the client is brought up to date.
	dismiss(owner, "", "note")
	msg := nextOfType(t, owner, "surface_op")
	if msg["op"] != "snapshot" || msg["scope"] != "home" {
		t.Fatalf("stale dismiss answered with %v, want a home snapshot", msg)
	}
	if len(refresher.cleared) != 0 {
		t.Fatalf("refresh jobs cleared = %v, want none", refresher.cleared)
	}
}

// Ticking a checklist item on a home tile takes no agent turn, keeps the
// tile's schedule, and is for owner connections only.
func TestUserTicksChecklistItem(t *testing.T) {
	gw, _, _ := newTestGatewayWithRouter(t)
	hub := surface.NewHub(surface.NewStore(surface.DefaultLimits(), 0))
	refresher := &recordingRefresher{}
	hub.SetRefreshScheduler(refresher)
	gw.surface = hub
	if _, err := hub.ApplyHome(&surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{
		ID: "todo", Title: "To do", Span: 2,
		Refresh: &surface.Refresh{Every: "1d", Instructions: "Bring the list up to date"},
		Root: surface.Node{"type": "stack", "children": []interface{}{
			map[string]interface{}{"type": "checklist", "items": []interface{}{
				map[string]interface{}{"id": "milk", "label": "Buy milk"},
				map[string]interface{}{"id": "call", "label": "Call the plumber", "done": true},
			}},
		}},
	}}); err != nil {
		t.Fatal(err)
	}
	// "id=done" for every item, in order.
	state := func() string {
		w, ok := hub.HomeWidget("todo")
		if !ok {
			t.Fatal("the tile is gone")
		}
		if w.Span != 2 || w.Refresh == nil || w.Refresh.Every != "1d" {
			t.Fatalf("the tile lost its width or schedule: %+v", w)
		}
		list := w.Root["children"].([]interface{})[0].(map[string]interface{})
		var out []string
		for _, entry := range list["items"].([]interface{}) {
			item := entry.(map[string]interface{})
			done, _ := item["done"].(bool)
			out = append(out, fmt.Sprintf("%s=%v", item["id"], done))
		}
		return strings.Join(out, ",")
	}
	check := func(c *Client, widget, item string, done bool) {
		gw.handleSurfaceCheck(c, &protocol.SurfaceCheck{Scope: "home", WidgetID: widget, ItemID: item, Done: done})
	}

	stranger := newTestWSClient("stranger")
	check(stranger, "todo", "milk", true)
	if msg := drainClientMessage(t, stranger); msg["type"] != "error_response" {
		t.Fatalf("a non-home client got %v, want an error", msg)
	}
	if got := state(); got != "milk=false,call=true" {
		t.Fatalf("after a refused tick: %q", got)
	}

	owner := newTestWSClient("owner")
	owner.setSurfaceCapable(true)
	owner.setHomeCapable(true)
	check(owner, "todo", "milk", true)
	check(owner, "todo", "call", false)
	if got := state(); got != "milk=true,call=false" {
		t.Fatalf("after two ticks: %q", got)
	}
	// The same state again changes nothing and sends nothing.
	check(owner, "todo", "milk", true)
	if got := state(); got != "milk=true,call=false" {
		t.Fatalf("after a repeated tick: %q", got)
	}
	select {
	case data := <-owner.Send:
		t.Fatalf("unexpected frame: %s", data)
	default:
	}
	// An item or tile that is not there: the client is brought up to date.
	check(owner, "todo", "gone", true)
	check(owner, "nothing", "milk", true)
	for i := 0; i < 2; i++ {
		if msg := nextOfType(t, owner, "surface_op"); msg["op"] != "snapshot" {
			t.Fatalf("got %v, want a home snapshot", msg)
		}
	}
	if len(refresher.cleared) != 0 {
		t.Fatalf("a tick removed the refresh job: %v", refresher.cleared)
	}
}

// A script pushes a home tile over the WebSocket without an agent turn: the
// scene is validated, saved, scheduled and delivered exactly as the Widget
// tool's put would be. Owner connections that are shown the home screen only.
func TestClientPutsHomeTileWithoutAgentTurn(t *testing.T) {
	gw, _, _ := newTestGatewayWithRouter(t)
	db := openHomeDB(t)
	store := homeStore{db: func() *sql.DB { return db }}
	hub := surface.NewHub(surface.NewStore(surface.DefaultLimits(), 0))
	hub.SetHomePersister(store)
	refresher := &recordingRefresher{}
	hub.SetRefreshScheduler(refresher)
	// Delivery goes through the gateway, as initSurfaceHome wires it, so
	// this test exercises what other devices actually receive.
	hub.SetHomeDeliverer(gw.deliverHomeOp)
	gw.surface = hub
	// homeClient registers a connection that is shown the home screen, the
	// way handleClientHello would have set it up.
	homeClient := func(id string) *Client {
		c := newTestWSClient(id)
		c.setSurfaceCapable(true)
		c.setHomeCapable(true)
		gw.ws.ClientMu.Lock()
		gw.ws.Clients[c.ID] = c
		gw.ws.ClientMu.Unlock()
		t.Cleanup(func() {
			gw.ws.ClientMu.Lock()
			delete(gw.ws.Clients, c.ID)
			gw.ws.ClientMu.Unlock()
		})
		return c
	}

	tile := func() surface.Op {
		return surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{
			ID: "pods", Title: "Pods", Span: 2,
			Root: surface.Node{"type": "metric", "id": "up", "label": "Up", "value": "3"},
		}}
	}

	// A connection that is not shown the home screen cannot change it.
	stranger := newTestWSClient("stranger")
	gw.handleSurfaceWidget(stranger, &protocol.SurfaceWidget{Scope: "home", Op: tile()})
	if msg := drainClientMessage(t, stranger); msg["type"] != "error_response" || msg["code"] != "forbidden" {
		t.Fatalf("a non-home client got %v, want a forbidden error", msg)
	}
	if _, ok := hub.HomeWidget("pods"); ok {
		t.Fatal("a non-home connection changed the home screen")
	}

	// A surface-capable owner that did not declare surface.home.v1 is refused
	// too: the home screen is only for connections that are shown it.
	docked := newTestWSClient("docked")
	docked.setSurfaceCapable(true)
	gw.handleSurfaceWidget(docked, &protocol.SurfaceWidget{Scope: "home", Op: tile()})
	if msg := drainClientMessage(t, docked); msg["type"] != "error_response" || msg["code"] != "forbidden" {
		t.Fatalf("a dock-only client got %v, want a forbidden error", msg)
	}

	owner := homeClient("owner")
	// The same owner on another device, also showing the home screen.
	phone := homeClient("phone")

	// refused sends op on the owner's connection and checks that it is
	// answered with exactly one error, and that nothing reaches any other
	// device: a refused op must not change what anyone sees.
	refused := func(code string, op surface.Op) {
		t.Helper()
		gw.handleSurfaceWidget(owner, &protocol.SurfaceWidget{Scope: "home", Op: op})
		if msg := drainClientMessage(t, owner); msg["type"] != "error_response" || msg["code"] != code {
			t.Fatalf("owner got %v, want a single %s error", msg, code)
		}
		if len(owner.Send) != 0 {
			t.Fatalf("the sender got %d extra frame(s) for a refused op", len(owner.Send))
		}
		if len(phone.Send) != 0 {
			t.Fatalf("another device got %d frame(s) for a refused op", len(phone.Send))
		}
	}

	// Another scope is refused: session widgets are the agent's, not a script's.
	sessionScoped := tile()
	gw.handleSurfaceWidget(owner, &protocol.SurfaceWidget{Scope: "session", Op: sessionScoped})
	if msg := drainClientMessage(t, owner); msg["type"] != "error_response" || msg["code"] != "invalid_request" {
		t.Fatalf("a session-scoped widget got %v, want an invalid_request error", msg)
	}
	if len(owner.Send) != 0 || len(phone.Send) != 0 {
		t.Fatalf("a session-scoped widget reached a device: owner=%d phone=%d", len(owner.Send), len(phone.Send))
	}
	// A canvas op has no business on the home screen.
	refused("invalid_request", surface.Op{Op: surface.OpCanvasSet, Canvas: &surface.Canvas{Root: surface.Node{"type": "text", "value": "x"}}})
	// A put without a usable tile id never reaches the validator.
	refused("invalid_request", surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{Root: surface.Node{"type": "text", "value": "x"}}})
	refused("invalid_request", surface.Op{Op: surface.OpWidgetPut})

	// An invalid scene is refused with the validator's own path, and nothing
	// is stored: the same validation the Widget tool gets.
	gw.handleSurfaceWidget(owner, &protocol.SurfaceWidget{Scope: "home", Op: surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{
		ID: "pods", Root: surface.Node{"type": "metric", "label": "Up", "value": "3", "bogus": "x"},
	}}})
	msg := drainClientMessage(t, owner)
	if msg["code"] != "invalid_scene" || !strings.Contains(msg["message"].(string), "bogus") {
		t.Fatalf("an invalid scene got %v, want invalid_scene naming the bad property", msg)
	}
	if len(owner.Send) != 0 || len(phone.Send) != 0 {
		t.Fatalf("an invalid scene reached a device: owner=%d phone=%d", len(owner.Send), len(phone.Send))
	}
	if _, ok := hub.HomeWidget("pods"); ok {
		t.Fatal("an invalid scene was stored")
	}

	// applied sends op from the owner's connection and returns what the
	// owner and the other device were sent, after checking that each got
	// exactly the frames a stored op produces: the op on every home screen,
	// and a receipt for the sender only.
	applied := func(op surface.Op) (sender, other map[string]interface{}) {
		t.Helper()
		gw.handleSurfaceWidget(owner, &protocol.SurfaceWidget{BaseMessage: protocol.BaseMessage{ID: "req"}, Scope: "home", Op: op})
		sender, other = drainClientMessage(t, owner), drainClientMessage(t, phone)
		if receipt := drainClientMessage(t, owner); receipt["type"] != "surface_result" || receipt["id"] != "req" {
			t.Fatalf("sender's receipt = %v", receipt)
		} else if n, want := receipt["rev"], sender["rev"]; n != want {
			t.Fatalf("receipt rev = %v, op rev = %v", n, want)
		}
		if len(owner.Send) != 0 {
			t.Fatalf("the sender got %d extra frame(s)", len(owner.Send))
		}
		if len(phone.Send) != 0 {
			t.Fatalf("the other device got %d frame(s) beyond the op: %s", len(phone.Send), <-phone.Send)
		}
		return sender, other
	}

	// The good put: stored with its width, delivered to every home screen and
	// saved, and no agent turn was started.
	msg, elsewhere := applied(tile())
	if msg["op"] != "widget.put" || msg["scope"] != "home" || msg["rev"] != float64(1) || msg["widget"].(map[string]interface{})["id"] != "pods" {
		t.Fatalf("owner got %v, want the home widget.put at rev 1", msg)
	}
	if elsewhere["op"] != "widget.put" || elsewhere["rev"] != float64(1) {
		t.Fatalf("the other device got %v, want the same widget.put", elsewhere)
	}
	w, ok := hub.HomeWidget("pods")
	if !ok || w.Title != "Pods" || w.Span != 2 || w.Slot != surface.HomeScope || w.UpdatedAt == "" || w.Root["value"] != "3" {
		t.Fatalf("stored tile = %+v", w)
	}
	again := surface.NewHub(surface.NewStore(surface.DefaultLimits(), 0))
	again.SetHomePersister(store)
	if restored, ok := again.HomeWidget("pods"); !ok || restored.Title != "Pods" {
		t.Fatalf("after a restart: %+v", restored)
	}

	// A patch and a remove go through the same way.
	if msg, _ = applied(surface.Op{
		Op: surface.OpWidgetPatch, WidgetID: "pods", NodeID: "up", Node: surface.Node{"type": "metric", "id": "up", "label": "Up", "value": "9"},
	}); msg["op"] != "widget.patch" || msg["rev"] != float64(2) {
		t.Fatalf("patch: owner got %v", msg)
	}
	if w, _ = hub.HomeWidget("pods"); w.Root["value"] != "9" || w.Span != 2 {
		t.Fatalf("patched tile = %+v", w)
	}
	if msg, _ = applied(surface.Op{Op: surface.OpWidgetRemove, WidgetID: "pods"}); msg["op"] != "widget.remove" || msg["rev"] != float64(3) {
		t.Fatalf("remove: owner got %v", msg)
	}
	if _, ok := hub.HomeWidget("pods"); ok {
		t.Fatal("the tile was not removed")
	}
	// clear is accepted on an empty home screen and reports the new revision.
	if msg, _ = applied(surface.Op{Op: surface.OpWidgetClear}); msg["op"] != "widget.clear" || msg["rev"] != float64(4) {
		t.Fatalf("clear: owner got %v", msg)
	}

	// An op on a tile that is not there is refused, not silently ignored.
	refused("invalid_scene", surface.Op{Op: surface.OpWidgetRemove, WidgetID: "pods"})
	refused("invalid_scene", surface.Op{Op: surface.OpWidgetPatch, WidgetID: "pods", NodeID: "up", Node: surface.Node{"type": "text", "value": "x"}})
	if len(refresher.cleared) != 0 {
		t.Fatalf("refresh jobs cleared = %v, want none", refresher.cleared)
	}
}

// A put with a refresh schedule creates the tile's job, exactly as the Widget
// tool's put does, so a script can install a refreshing tile in one call.
func TestClientPutHomeTileSchedulesRefresh(t *testing.T) {
	gw, _, _ := newTestGatewayWithRouter(t)
	hub := surface.NewHub(surface.NewStore(surface.DefaultLimits(), 0))
	set := &recordingRefresher{}
	hub.SetRefreshScheduler(set)
	gw.surface = hub
	owner := newTestWSClient("owner")
	owner.setSurfaceCapable(true)
	owner.setHomeCapable(true)

	msg := &protocol.SurfaceWidget{BaseMessage: protocol.BaseMessage{ID: "sw_req"}, Scope: "home", Op: surface.Op{
		Op: surface.OpWidgetPut,
		Widget: &surface.Widget{
			ID: "pods", Title: "Pods", Refresh: &surface.Refresh{Every: "30m", Instructions: "Count the pods"},
			Root: surface.Node{"type": "metric", "label": "Up", "value": "3"},
		},
	}}
	gw.handleSurfaceWidget(owner, msg)
	w, ok := hub.HomeWidget("pods")
	if !ok || w.Refresh == nil || w.Refresh.Every != "30m" {
		t.Fatalf("tile = %+v", w)
	}
	// The received frame is left as it was: the hub stamps the revision and
	// the stored tile onto its own copy, never onto what the client sent.
	if msg.Rev != 0 || msg.Widget.UpdatedAt != "" || msg.Widget.Slot != "" {
		t.Fatalf("the handler changed the frame it was given: rev=%d widget=%+v", msg.Rev, msg.Widget)
	}
	// No device is showing the home screen here, so the only frame is the
	// receipt: it answers the request by id, reports the new revision and
	// says that nothing was delivered.
	if receipt := drainClientMessage(t, owner); receipt["type"] != "surface_result" || receipt["id"] != "sw_req" || receipt["rev"] != float64(1) {
		t.Fatalf("receipt = %v", receipt)
	} else if _, has := receipt["delivered"]; has {
		t.Fatalf("a stored-only op must not report deliveries: %v", receipt)
	} else if _, has := receipt["warnings"]; has {
		t.Fatalf("a clean op must not carry warnings: %v", receipt)
	}
	if len(owner.Send) != 0 {
		t.Fatalf("the sender got %d extra frame(s)", len(owner.Send))
	}
	// Removing the tile removes the job with it.
	gw.handleSurfaceWidget(owner, &protocol.SurfaceWidget{Scope: "home", Op: surface.Op{Op: surface.OpWidgetRemove, WidgetID: "pods"}})
	drainClientMessage(t, owner) // the receipt
	if len(set.cleared) != 1 || set.cleared[0] != "pods" {
		t.Fatalf("refresh jobs cleared = %v, want [pods]", set.cleared)
	}
}

// With the surface off there is nothing to draw on; the handler says so
// rather than panicking on a nil hub.
func TestClientPutHomeTileWithoutSurface(t *testing.T) {
	gw, _, _ := newTestGatewayWithRouter(t)
	owner := newTestWSClient("owner")
	owner.setSurfaceCapable(true)
	owner.setHomeCapable(true)
	gw.handleSurfaceWidget(owner, &protocol.SurfaceWidget{Scope: "home", Op: surface.Op{
		Op: surface.OpWidgetPut, Widget: &surface.Widget{ID: "pods", Root: surface.Node{"type": "text", "value": "x"}},
	}})
	if msg := drainClientMessage(t, owner); msg["type"] != "error_response" {
		t.Fatalf("got %v, want an error", msg)
	}
}
