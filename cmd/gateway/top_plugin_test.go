package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"conduit/internal/plugins"
	"conduit/internal/top"
	"conduit/internal/topui"
)

func fakeTop(s top.Snapshot, stopped *[]string) topPlugin {
	return topPlugin{name: "conduit",
		ask: func(context.Context) (top.Snapshot, error) { return s, nil },
		stop: func(_ context.Context, session, turn string) (int, error) {
			*stopped = append(*stopped, session+"/"+turn)
			return 1, nil
		}}
}

func pluginCall(t *testing.T, p topPlugin, tool, origin string, args map[string]any) plugins.CallResult {
	t.Helper()
	raw, _ := json.Marshal(plugins.CallRequest{Protocol: 1, Tool: tool, Args: args, Context: plugins.CallContext{Origin: origin}})
	out, err := p.run(context.Background(), []string{"call", tool}, strings.NewReader(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	return out.(plugins.CallResult)
}

func TestTopPluginManifest(t *testing.T) {
	out, err := fakeTop(top.Snapshot{}, nil).run(context.Background(), []string{"manifest"}, strings.NewReader(""))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(out)
	m, err := plugins.ParseManifest("conduit", raw)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range m.Tools {
		if tool.Name == topui.StopTool && (tool.Effect != "write" || slices.Contains(tool.Origins, plugins.OriginAgent) || len(tool.Origins) == 0) {
			t.Errorf("the agent may stop turns: %+v", tool)
		}
	}
}

func TestTopPluginStop(t *testing.T) {
	var stopped []string
	p := fakeTop(top.Snapshot{Turns: []top.Turn{{ID: "t1", Session: "s1", Name: "Main", StartedAt: time.Unix(7, 0)}}}, &stopped)
	if r := pluginCall(t, p, topui.StopTool, "agent", map[string]any{"turn": "t1-7"}); r.OK {
		t.Error("the agent stopped a turn")
	}
	for _, id := range []string{"", "t1", "t2-7", "t1-8"} {
		if r := pluginCall(t, p, topui.StopTool, "tap", map[string]any{"turn": id}); r.OK || r.Error == "" {
			t.Errorf("turn %q: %+v", id, r)
		}
	}
	if len(stopped) != 0 {
		t.Fatalf("stopped %v", stopped)
	}
	r := pluginCall(t, p, topui.StopTool, "tap", map[string]any{"turn": "t1-7"})
	if !r.OK || !slices.Contains(r.Changed, "running") || !slices.Equal(stopped, []string{"s1/t1"}) {
		t.Errorf("%+v, stopped %v", r, stopped)
	}
}

func TestTopPluginRefresh(t *testing.T) {
	at := func(sec int, clients, turns int) top.Snapshot {
		s := top.Snapshot{Time: time.Unix(int64(60_000+sec), 0), Turns: make([]top.Turn, turns)}
		s.Gateway.Clients = clients
		return s
	}
	for _, c := range []struct {
		name    string
		snap    top.Snapshot
		origin  string
		changed int
		next    float64
	}{
		{"nobody connected", at(0, 0, 1), "timer", 0, topPluginIdleTick},
		{"asked by hand", at(12, 0, 0), "cli", len(topui.TileViews), topPluginIdleTick},
		{"idle, full round", at(3, 1, 0), "timer", len(topui.TileViews), topPluginIdleTick},
		{"idle, between", at(12, 1, 0), "timer", 1, topPluginIdleTick},
		{"busy, full round", at(33, 1, 2), "timer", len(topui.TileViews), topPluginBusyTick},
		{"busy, between", at(12, 1, 2), "timer", 3, topPluginBusyTick},
	} {
		r := pluginCall(t, fakeTop(c.snap, nil), "refresh", c.origin, nil)
		if !r.OK || len(r.Changed) != c.changed || r.NextTickSeconds != c.next {
			t.Errorf("%s: %+v", c.name, r)
		}
	}
}

func TestTopPluginView(t *testing.T) {
	s := top.Snapshot{Procs: []top.Proc{{PID: 1, Command: "conduit"}, {PID: 2, Depth: 1, Owner: "plugin conduit", Command: "conduit top plugin"}}}
	p := fakeTop(s, nil)
	view := func(name string) plugins.ViewResult {
		out, err := p.run(context.Background(), []string{"view", name}, strings.NewReader(""))
		if err != nil {
			t.Fatal(err)
		}
		return out.(plugins.ViewResult)
	}
	if r := view("processes"); !r.OK || r.Detail != "1 process" {
		t.Errorf("the plugin shows itself: %+v", r)
	}
	if r := view("nonsense"); r.OK {
		t.Error("an unknown view was drawn")
	}
	p.ask = func(context.Context) (top.Snapshot, error) { return top.Snapshot{}, errors.New("no gateway") }
	if r := view("speed"); r.OK || r.Error != "no gateway" {
		t.Errorf("%+v", r)
	}
}
