package gateway

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"conduit/internal/config"
)

// replace puts a program at path the way an install does: a new file
// renamed over the old one.
func replaceProgram(t *testing.T, path, script string) {
	t.Helper()
	tmp := path + ".new"
	if err := os.WriteFile(tmp, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

// betaV2 is beta with one more tool, which its tile calls from a row: what
// the gateway refuses to draw until it has read the new manifest.
var betaV2 = strings.NewReplacer(
	`"effect":"read"}]`, `"effect":"read"},{"name":"refresh","description":"Refresh.","input_schema":{"type":"object"},"effect":"write"}]`,
	`{"type":"text","id":"t","value":"Hello"}`,
	`{"type":"list","id":"l","items":[{"id":"a","title":"A"}],"actions":[{"id":"r","label":"Refresh","effect":"keep","plugin":{"tool":"refresh"}}]}`,
).Replace(betaPlugin)

func newWatchHarness(t *testing.T) *reloadHarness {
	t.Helper()
	h := newReloadHarness(t)
	h.writeConfig(h.acme, h.beta)
	h.approve()
	if _, err := h.gw.ReloadPlugins(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !h.reg.IsToolEnabled("beta_show") || h.reg.IsToolEnabled("beta_refresh") {
		t.Fatal("beta is not loaded as it was written")
	}
	return h
}

// A program replaced under a running gateway: its new tool is registered
// and its tile, which calls it, drawn, with nobody asking for a reload.
func TestReplacedPluginProgramIsTakenUp(t *testing.T) {
	h := newWatchHarness(t)
	h.gw.startPluginTiles(context.Background())
	h.gw.pluginWatch.every = 10 * time.Millisecond
	h.gw.startPluginWatch(context.Background())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		h.gw.stopPluginWatch(ctx)
		h.gw.stopPluginTiles(ctx)
	})
	h.waitTiles(map[string]bool{acmeToday: true, betaBoard: true})

	replaceProgram(t, h.beta.Path, betaV2)
	waitFor(t, 10*time.Second, "the new tool and the tile that calls it", func() bool {
		w, ok := h.hub.HomeWidget(betaBoard)
		return ok && w.Root["type"] == "list" && h.reg.IsToolEnabled("beta_refresh")
	})
	if !h.reg.IsToolEnabled("acme_complete") || !h.reg.IsToolEnabled("beta_show") {
		t.Fatal("a tool that was there is gone")
	}
}

// Only the replaced program runs: the other plugins keep their manifests,
// and an unchanged file is never run.
func TestOnlyTheReplacedProgramIsRead(t *testing.T) {
	h := newWatchHarness(t)
	now := time.Now()
	before := h.gw.pluginList()
	h.gw.renewReplacedPlugins(context.Background(), now)
	if after := h.gw.pluginList(); after[0] != before[0] || after[1] != before[1] {
		t.Fatal("plugins were swapped with no program replaced")
	}
	replaceProgram(t, h.beta.Path, betaV2)
	h.gw.renewReplacedPlugins(context.Background(), now)
	after := h.gw.pluginList()
	if after[0].Manifest != before[0].Manifest {
		t.Error("the plugin whose program is the same was read again")
	}
	if after[1].Manifest == before[1].Manifest || len(after[1].Manifest.Tools) != 2 || len(before[1].Manifest.Tools) != 1 {
		t.Errorf("beta: %d tools, had %d", len(after[1].Manifest.Tools), len(before[1].Manifest.Tools))
	}
	if len(h.gw.replacedPlugins(now)) != 0 {
		t.Error("still taken for replaced")
	}
}

// A program whose manifest does not load leaves the plugin as it was, is
// said so in the status check, and is not run again at every look.
func TestBrokenReplacementKeepsThePlugin(t *testing.T) {
	h := newWatchHarness(t)
	now := time.Now()
	runs := filepath.Join(h.dir, "runs")
	replaceProgram(t, h.beta.Path, "#!/bin/sh\necho x >> "+runs+"\nexit 3\n")
	for i := 0; i < 3; i++ {
		h.gw.renewReplacedPlugins(context.Background(), now)
	}
	count := func() int { b, _ := os.ReadFile(runs); return strings.Count(string(b), "x") }
	if count() != 1 {
		t.Fatalf("run %d times", count())
	}
	if !h.reg.IsToolEnabled("beta_show") || !h.gw.pluginList()[1].Loaded() {
		t.Fatal("the plugin is gone")
	}
	if c, _ := h.gw.pluginsCheck(); !strings.Contains(c.Detail, "tools as before: beta") {
		t.Fatalf("check: %+v", c)
	}
	h.gw.renewReplacedPlugins(context.Background(), now.Add(pluginWatchRetry+time.Second))
	if count() != 2 {
		t.Fatalf("not tried again: %d", count())
	}
	// Missing for a moment, then a good one: no wait for the retry.
	if err := os.Remove(h.beta.Path); err != nil {
		t.Fatal(err)
	}
	h.gw.renewReplacedPlugins(context.Background(), now)
	replaceProgram(t, h.beta.Path, betaV2)
	h.gw.renewReplacedPlugins(context.Background(), now)
	if !h.reg.IsToolEnabled("beta_refresh") {
		t.Fatal("the good program was not taken up")
	}
	if c, _ := h.gw.pluginsCheck(); strings.Contains(c.Detail, "tools as before") {
		t.Fatalf("check: %+v", c)
	}
}

// A replaced program brings in nothing of a config that was edited and not
// approved, and a disabled entry's program is not looked at.
func TestReplacedProgramDoesNotReadTheConfig(t *testing.T) {
	h := newWatchHarness(t)
	gamma := config.PluginEntry{Name: "gamma", Path: h.beta.Path}
	h.writeConfig(h.acme, h.beta, gamma)
	replaceProgram(t, h.beta.Path, betaV2)
	h.gw.renewReplacedPlugins(context.Background(), time.Now())
	if n := len(h.gw.pluginList()); n != 2 || !h.reg.IsToolEnabled("beta_refresh") {
		t.Fatalf("%d plugins", n)
	}

	h.beta.Disabled = true
	h.writeConfig(h.acme, h.beta)
	h.approve()
	if _, err := h.gw.ReloadPlugins(context.Background()); err != nil {
		t.Fatal(err)
	}
	replaceProgram(t, h.beta.Path, betaPlugin)
	if ps := h.gw.replacedPlugins(time.Now()); len(ps) != 0 {
		t.Fatal("a disabled plugin's program is watched")
	}
}

// A reload asked for while the gateway takes up a program waits for it
// instead of answering busy.
func TestReloadWaitsForTheWatch(t *testing.T) {
	h := newWatchHarness(t)
	h.gw.pluginReload.mu.Lock()
	h.gw.pluginReload.own.Store(true)
	done := make(chan error, 1)
	go func() { _, err := h.gw.ReloadPlugins(context.Background()); done <- err }()
	select {
	case err := <-done:
		t.Fatalf("did not wait: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	h.gw.pluginReload.own.Store(false)
	h.gw.pluginReload.mu.Unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
