package gateway

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"conduit/internal/config"
	"conduit/internal/hoststat"
	"conduit/internal/plugins"
)

// A plugin with a tick tool, as a shell script: every call request is
// appended to $ACME_DIR/calls; `tick` fails while $ACME_DIR/fail exists,
// waits while $ACME_DIR/slow exists, and reports the view changed. The
// view shows how many calls there have been.
const tickPlugin = `#!/bin/sh
D="$ACME_DIR"
case "$2" in
manifest) cat <<'JSON'
{"protocol":1,"name":"acme","version":"0.1","description":"Acme.","guide":"",
 "tools":[{"name":"tick","description":"Do what is due.","input_schema":{"type":"object"},"effect":"write","changes":["today"]},
          {"name":"other","description":"Other.","input_schema":{"type":"object"},"effect":"write"}],
 "views":[{"name":"today","title":"Today","description":"Count."}]}
JSON
;;
view) n=$(wc -l < "$D/calls" | tr -d ' '); printf '{"ok":true,"title":"Acme","root":{"type":"text","value":"calls %s"}}\n' "$n";;
call)
  req=$(cat); echo "$req" >> "$D/calls"
  while [ -e "$D/slow" ]; do sleep 0.05; done
  if [ -e "$D/fail" ]; then echo '{"ok":false,"error":"nothing works"}'; exit 0; fi
  echo '{"ok":true,"content":"Done.","changed":["today"]}'
;;
*) exit 2;;
esac
`

type timerHarness struct {
	*listHarness
	dir string
	p   *plugins.Plugin
}

func newTimerHarness(t *testing.T, tick *config.PluginTick) *timerHarness {
	t.Helper()
	return newTimerHarnessWith(t, tickPlugin, tick)
}

// newTimerHarnessWith is newTimerHarness with script as the plugin.
func newTimerHarnessWith(t *testing.T, script string, tick *config.PluginTick) *timerHarness {
	t.Helper()
	h := &timerHarness{listHarness: newListHarness(t), dir: t.TempDir()}
	path := filepath.Join(h.dir, "acme")
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.dir, "calls"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	h.gw.plugins = plugins.Load(context.Background(), config.PluginsConfig{Entries: []config.PluginEntry{
		{Name: "acme", Path: path, Env: map[string]string{"ACME_DIR": h.dir}, Tiles: []string{"today"}, Tick: tick},
	}}, "", nil)
	h.p = h.gw.plugins[0]
	if !h.p.Loaded() {
		t.Fatalf("plugin not loaded: %v", h.p.Err)
	}
	h.gw.initPluginTiles()
	return h
}

func (h *timerHarness) calls() []string {
	h.t.Helper()
	data, err := os.ReadFile(filepath.Join(h.dir, "calls"))
	if err != nil {
		h.t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

func (h *timerHarness) touch(name string) {
	h.t.Helper()
	if err := os.WriteFile(filepath.Join(h.dir, name), nil, 0o600); err != nil {
		h.t.Fatal(err)
	}
}

func (h *timerHarness) check() hoststat.Check {
	c, _ := h.gw.pluginsCheck()
	return c
}

// A round calls the tool as the timer for the system, its change marks
// the tile for drawing, and a failure warns in the plugins check until a
// round works again.
func TestPluginTimerRound(t *testing.T) {
	h := newTimerHarness(t, &config.PluginTick{Tool: "tick", EverySeconds: 60})
	ctx := context.Background()
	h.gw.pluginTimers.failed = map[string]string{}

	h.gw.pluginTimerRound(ctx, h.p, "tick")
	calls := h.calls()
	if len(calls) != 1 || !strings.Contains(calls[0], `"tool":"tick"`) ||
		!strings.Contains(calls[0], `"context":{"origin":"timer","principal":"system","attended":false}`) {
		t.Fatalf("calls = %q", calls)
	}
	h.gw.pluginTiles.mu.Lock()
	dirty := h.gw.pluginTiles.dirty["plugin.acme.today"]
	h.gw.pluginTiles.mu.Unlock()
	if !dirty {
		t.Error("the changed view's tile was not marked for drawing")
	}
	h.gw.drawDirtyPluginTiles(ctx)
	if w, ok := h.hub.HomeWidget("plugin.acme.today"); !ok || w.Root["value"] != "calls 1" {
		t.Errorf("tile = %+v, %v", w, ok)
	}
	if c := h.check(); c.State != hoststat.OK {
		t.Errorf("check after a good round = %+v", c)
	}

	h.touch("fail")
	h.gw.pluginTimerRound(ctx, h.p, "tick")
	if c := h.check(); c.State != hoststat.Warn || !strings.Contains(c.Detail, "timer failing: acme") {
		t.Errorf("check after a failed round = %+v", c)
	}
	if strings.Contains(h.check().Detail, "nothing works") {
		t.Error("the check repeats the plugin's words")
	}
	_ = os.Remove(filepath.Join(h.dir, "fail"))
	h.gw.pluginTimerRound(ctx, h.p, "tick")
	if c := h.check(); c.State != hoststat.OK {
		t.Errorf("check after recovery = %+v", c)
	}
	if n := len(h.calls()); n != 3 {
		t.Errorf("%d calls, want 3", n)
	}
}

// A round is skipped while another call of the plugin runs, and while
// the gateway is draining.
func TestPluginTimerSkips(t *testing.T) {
	h := newTimerHarness(t, &config.PluginTick{Tool: "tick", EverySeconds: 60})
	ctx := context.Background()
	h.gw.pluginTimers.failed = map[string]string{}

	h.touch("slow")
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = h.p.Call(ctx, "other", nil, plugins.CallContext{Origin: plugins.OriginCLI, Principal: "owner"})
	}()
	deadline := time.Now().Add(5 * time.Second)
	for !h.p.Busy() {
		if time.Now().After(deadline) {
			t.Fatal("the slow call never started")
		}
		time.Sleep(5 * time.Millisecond)
	}
	h.gw.pluginTimerRound(ctx, h.p, "tick")
	_ = os.Remove(filepath.Join(h.dir, "slow"))
	<-done
	if calls := h.calls(); len(calls) != 1 || !strings.Contains(calls[0], `"tool":"other"`) {
		t.Fatalf("a round ran beside another call: %q", calls)
	}
	if h.p.Busy() {
		t.Error("still busy after the call ended")
	}

	h.gw.shutdownMgr = &ShutdownManager{}
	h.gw.shutdownMgr.state.Store(int32(StateDraining))
	h.gw.pluginTimerRound(ctx, h.p, "tick")
	if n := len(h.calls()); n != 1 {
		t.Errorf("a round ran while draining: %d calls", n)
	}
}

// The loop calls on its interval and stops; a tick naming a tool the
// plugin does not offer starts nothing and warns.
func TestPluginTimerLoop(t *testing.T) {
	h := newTimerHarness(t, &config.PluginTick{Tool: "tick", EverySeconds: 60})
	h.gw.pluginTimers.every = 20 * time.Millisecond
	h.gw.startPluginTimers(context.Background())
	deadline := time.Now().Add(10 * time.Second)
	for {
		data, _ := os.ReadFile(filepath.Join(h.dir, "calls"))
		if strings.Count(string(data), "\n") >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the timer did not call twice")
		}
		time.Sleep(10 * time.Millisecond)
	}
	stop, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	h.gw.stopPluginTimers(stop)
	n := len(h.calls())
	time.Sleep(80 * time.Millisecond)
	if after := len(h.calls()); after != n {
		t.Errorf("calls went from %d to %d after the stop", n, after)
	}

	bad := newTimerHarness(t, &config.PluginTick{Tool: "missing", EverySeconds: 60})
	bad.gw.pluginTimers.every = 20 * time.Millisecond
	bad.gw.startPluginTimers(context.Background())
	defer bad.gw.stopPluginTimers(stop)
	if c := bad.check(); c.State != hoststat.Warn || !strings.Contains(c.Detail, "timer failing: acme") {
		t.Errorf("check = %+v", c)
	}
	time.Sleep(60 * time.Millisecond)
	if data, _ := os.ReadFile(filepath.Join(bad.dir, "calls")); len(data) != 0 {
		t.Errorf("a missing tool was called: %q", data)
	}
}
