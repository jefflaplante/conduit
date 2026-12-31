package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"conduit/internal/hoststat"
	"conduit/internal/top"
)

// newHealthHarness is the plugin reload harness with a control socket.
func newHealthHarness(t *testing.T) (*reloadHarness, func(top.FixRequest) (int, top.FixResult, string)) {
	t.Helper()
	h := newReloadHarness(t)
	path := filepath.Join(controlDir(t), "conduit.pid"+ControlSocketSuffix)
	h.gw.SetControlSocket(path)
	h.gw.startControlSocket()
	t.Cleanup(func() { h.gw.stopControlSocket(context.Background()) })
	return h, func(r top.FixRequest) (int, top.FixResult, string) {
		raw, _ := json.Marshal(ControlRequest{Op: ControlOpTopFix, Fix: &r})
		a := controlAsk(t, path, string(raw))
		var f top.FixResult
		_ = json.Unmarshal(a.Body, &f)
		return a.Status, f, string(a.Body)
	}
}

func (h *reloadHarness) topPlugin(name string) top.Plugin {
	h.t.Helper()
	for _, p := range h.gw.topPlugins() {
		if p.Name == name {
			return p
		}
	}
	h.t.Fatalf("no plugin %s", name)
	return top.Plugin{}
}

func fixIDs(h top.Health) string {
	var ids []string
	for _, f := range h.Fixes {
		ids = append(ids, f.ID)
	}
	return strings.Join(ids, " ")
}

// Switching a plugin off and on writes the approved config, only that
// switch, and loads the plugins again.
func TestTopPluginSwitch(t *testing.T) {
	h, fix := newHealthHarness(t)
	before := string(h.readConfig())
	if got := fixIDs(h.topPlugin("acme").Health); got != "redraw reload disable" {
		t.Fatalf("offered %q", got)
	}
	status, r, body := fix(top.FixRequest{Kind: top.KindPlugin, Name: "acme", Fix: "disable"})
	if status != http.StatusOK || r.State != top.FixDone {
		t.Fatalf("%d %s", status, body)
	}
	p := h.topPlugin("acme")
	if p.State != "disabled" || fixIDs(p.Health) != "enable" || len(p.Changes) != 1 || p.Changes[0].State != hoststat.OK || p.Last == nil {
		t.Fatalf("%+v", p)
	}
	if !strings.Contains(string(h.readConfig()), `"disabled": true`) {
		t.Fatalf("config:\n%s", h.readConfig())
	}
	// What was offered before is not done any more.
	if status, _, body := fix(top.FixRequest{Kind: top.KindPlugin, Name: "acme", Fix: "disable"}); status != http.StatusConflict {
		t.Fatalf("%d %s", status, body)
	}
	if status, _, body := fix(top.FixRequest{Kind: top.KindPlugin, Name: "acme", Fix: "enable"}); status != http.StatusOK {
		t.Fatalf("%d %s", status, body)
	}
	if h.topPlugin("acme").State != hoststat.OK {
		t.Fatal("not on")
	}
	if after := string(h.readConfig()); after != before {
		t.Fatalf("off and on left the file changed:\n%s\n%s", before, after)
	}
}

// A config the owner has not approved is neither changed nor approved, and
// the gateway does not offer the restart it would not survive.
func TestTopFixUnapprovedConfig(t *testing.T) {
	h, fix := newHealthHarness(t)
	h.writeConfig(h.acme, h.beta)
	was := string(h.readConfig())
	_, r, body := fix(top.FixRequest{Kind: top.KindPlugin, Name: "acme", Fix: "disable"})
	if r.State != top.FixFailed || !strings.Contains(body, "conduit config accept") || strings.Contains(r.Text, "\n") {
		t.Fatal(body)
	}
	if string(h.readConfig()) != was {
		t.Fatal("the file was changed")
	}
	g := h.gw.gatewayParts(time.Now())[0]
	if g.v.State != hoststat.Warn || len(g.fixes) != 0 || !strings.Contains(g.v.Problems[0].Do, "config accept") {
		t.Fatalf("%+v", g.v)
	}
}

// A plugin that does not load says why and what to do, and names no value
// of its environment.
func TestTopPluginBroken(t *testing.T) {
	h, fix := newHealthHarness(t)
	h.beta.Env = map[string]string{"ACME_KEY": "not-for-the-screen"}
	h.beta.Args = []string{"--token", "not-for-the-screen", "conduit"}
	h.writeConfig(h.acme, h.beta)
	h.approve()
	if err := os.Chmod(h.beta.Path, 0o722); err != nil {
		t.Fatal(err)
	}
	_, r, _ := fix(top.FixRequest{Kind: top.KindPlugin, Name: "acme", Fix: "reload"})
	if r.State != top.FixFailed || !strings.Contains(r.Text, "beta") {
		t.Fatalf("%+v", r)
	}
	p := h.topPlugin("beta")
	raw, _ := json.Marshal(p)
	if p.State != "error" || len(p.Problems) != 1 || !strings.Contains(p.Problems[0].Do, "chmod") || strings.Contains(string(raw), "not-for-the-screen") || !strings.Contains(string(raw), "ACME_KEY") {
		t.Fatalf("%s", raw)
	}
	var plug *servicePart
	for _, s := range h.gw.readTopServices() {
		if s.v.Name == "plugins" {
			plug = &s
		}
	}
	if plug == nil || plug.v.State != hoststat.Warn || len(plug.v.Problems) == 0 {
		t.Fatalf("%+v", plug)
	}
}

// One fix at a time for a row; one that takes long is answered while it
// runs, and its end shows on the row. A fault in one does not end the
// gateway.
func TestTopFixRuns(t *testing.T) {
	h, _ := newHealthHarness(t)
	started, end := make(chan struct{}), make(chan struct{})
	h.gw.shutdownMgr = NewShutdownManager(h.gw.logger, h.gw)
	h.gw.topSvc.restart = func() error { close(started); <-end; return errors.New("no luck") }
	req := top.FixRequest{Kind: top.KindService, Name: "gateway", Fix: "restart"}
	got := make(chan top.FixResult, 1)
	go func() { r, _ := h.gw.TopFix(req, "test"); got <- r }()
	<-started
	if _, err := h.gw.TopFix(req, "test"); !errors.Is(err, errTopFixBusy) {
		t.Fatalf("a second one: %v", err)
	}
	close(end)
	if r := <-got; r.State != top.FixFailed || r.Text != "no luck" {
		t.Fatalf("%+v", r)
	}
	if _, err := runTopFix(context.Background(), &topFix{run: func(context.Context) (string, error) { panic("oh") }}); err == nil {
		t.Fatal("a fault was not reported")
	}
}

// The state's history keeps changes only.
func TestTopHealthHistory(t *testing.T) {
	gw, _, _ := newTurnTestGateway(t)
	var h top.Health
	for _, s := range []string{"ok", "ok", "warn", "warn", "ok"} {
		gw.noteHealth(top.KindService, "x", s, "detail "+s, &h)
	}
	if len(h.Changes) != 2 || h.Changes[0].State != "warn" || h.Changes[1].State != "ok" || h.Since == nil {
		t.Fatalf("%+v", h)
	}
	for range 20 {
		gw.noteHealth(top.KindService, "x", "warn", "", &h)
		gw.noteHealth(top.KindService, "x", "ok", "", &h)
	}
	if len(h.Changes) != topHealthKept {
		t.Fatalf("%d kept", len(h.Changes))
	}
}
