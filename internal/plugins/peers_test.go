package plugins

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"conduit/internal/config"
	"conduit/internal/principal"
)

// Two fake plugins for peer reads: "eat" (FAKE_MODE=reader) needs tools of
// "walk" (FAKE_MODE=peer). A reader's call answers with the peers it was
// given; walk notes each run in $FAKE_DIR/runs.

func readerManifest(name string) Manifest {
	need := func(as, tool string, args map[string]any) Need {
		return Need{As: as, Plugin: "walk", Tool: tool, Args: args}
	}
	schema := map[string]any{"type": "object"}
	return Manifest{Protocol: 1, Name: name, Version: "1", Description: "Reads walk.",
		Tools: []Tool{
			{Name: "join", Description: "Join.", Effect: "read", InputSchema: schema,
				Needs: []Need{need("steps", "steps", map[string]any{"day": "{{args.day}}", "n": 2}), need("slow", "slow", nil)}},
			{Name: "odd", Description: "Asks what it may not have.", Effect: "read", InputSchema: schema,
				Needs: []Need{need("private", "private", nil), need("missing", "missing", nil), need("big", "big", nil), need("bad", "bad", nil)}},
			{Name: "owners", Description: "The owner's.", Effect: "read", InputSchema: schema, Origins: []string{OriginCLI},
				Needs: []Need{need("steps", "steps", nil)}},
			{Name: "chain", Description: "Shared, with a need of its own.", Effect: "read", InputSchema: schema, Share: true,
				Needs: []Need{need("steps", "steps", nil)}},
		},
		Views: []View{{Name: "day", Description: "A day.", Needs: []Need{need("steps", "steps", nil)}}},
	}
}

func peerManifest(name string) Manifest {
	schema := map[string]any{"type": "object"}
	m := Manifest{Protocol: 1, Name: name, Version: "1", Description: "Walks.",
		Tools: []Tool{{Name: "private", Description: "Not shared.", Effect: "read", InputSchema: schema},
			{Name: "switch", Description: "Turn the agent's access on or off.", Effect: "write", InputSchema: schema},
			{Name: "back", Description: "Reads eat's chain tool.", Effect: "read", InputSchema: schema,
				Needs: []Need{{As: "chain", Plugin: "eat", Tool: "chain"}}}},
	}
	for _, n := range []string{"steps", "slow", "big", "bad"} {
		m.Tools = append(m.Tools, Tool{Name: n, Description: n, Effect: "read", InputSchema: schema, Share: true, Origins: []string{OriginAgent, OriginPlugin}})
	}
	return m
}

// fakePeerCall is a call or a view of the two; handled is false for the
// other fakes.
func fakePeerRun(mode, verb, name string) (code int, handled bool) {
	if mode != "reader" && mode != "peer" {
		return 0, false
	}
	out := json.NewEncoder(os.Stdout)
	switch verb {
	case "manifest":
		if mode == "reader" {
			_ = out.Encode(readerManifest(os.Getenv("CONDUIT_PLUGIN")))
		} else {
			_ = out.Encode(peerManifest(os.Getenv("CONDUIT_PLUGIN")))
		}
	case "view":
		var req ViewRequest
		_ = json.NewDecoder(os.Stdin).Decode(&req)
		raw, _ := json.Marshal(map[string]any{"type": "text", "peers": req.Peers})
		_ = out.Encode(ViewResult{OK: true, Root: raw})
	case "call":
		data, _ := io.ReadAll(os.Stdin)
		var req CallRequest
		_ = json.Unmarshal(data, &req)
		if mode == "reader" || name == "back" {
			raw, _ := json.Marshal(map[string]any{"peers": req.Peers, "none": req.Peers == nil})
			_ = out.Encode(CallResult{OK: true, Data: raw})
			return 0, true
		}
		dir := os.Getenv("FAKE_DIR")
		if f, err := os.OpenFile(filepath.Join(dir, "runs"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
			fmt.Fprintln(f, name)
			_ = f.Close()
		}
		off := filepath.Join(dir, "off")
		switch name {
		case "switch":
			if req.Args["off"] == true {
				_ = os.WriteFile(off, nil, 0o600)
			} else {
				_ = os.Remove(off)
			}
			_ = out.Encode(CallResult{OK: true})
		case "slow":
			time.Sleep(30 * time.Second)
		case "big":
			fmt.Printf(`{"ok":true,"data":"%s"}`, strings.Repeat("x", MaxPeerBytes+1))
		case "bad":
			return 3, true
		default:
			if _, err := os.Stat(off); err == nil && (req.Context.Origin == OriginAgent || req.Context.RootOrigin == OriginAgent) {
				_ = out.Encode(CallResult{OK: false, Error: "the owner keeps this from the agent"})
				return 0, true
			}
			raw, _ := json.Marshal(map[string]any{"args": req.Args, "context": req.Context})
			_ = out.Encode(CallResult{OK: true, Data: raw})
		}
	}
	return 0, true
}

// peerPair loads eat and walk, eat with the given consents.
func peerPair(t *testing.T, reads ...string) (eat, walk *Plugin, runs func(string) int) {
	t.Helper()
	dir := t.TempDir()
	e := fakeEntry(t, "reader")
	e.Name, e.Reads = "eat", reads
	w := fakeEntry(t, "peer")
	w.Name, w.Reads = "walk", []string{"eat.chain"}
	w.Env["FAKE_DIR"] = dir
	// Starting the test binary under -race on a busy machine can take seconds.
	e.TimeoutSeconds, w.TimeoutSeconds = 60, 60
	cfg := config.PluginsConfig{Entries: []config.PluginEntry{e, w}}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	ps := Load(context.Background(), cfg, "", nil)
	for _, p := range ps {
		if !p.Loaded() {
			t.Fatal(p.Err)
		}
	}
	return ps[0], ps[1], func(tool string) int {
		f, err := os.Open(filepath.Join(dir, "runs"))
		if err != nil {
			return 0
		}
		defer f.Close()
		n := 0
		for sc := bufio.NewScanner(f); sc.Scan(); {
			if sc.Text() == tool {
				n++
			}
		}
		return n
	}
}

func peersOf(t *testing.T, raw json.RawMessage) map[string]Peer {
	t.Helper()
	var v struct {
		Peers map[string]Peer `json:"peers"`
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("%v: %s", err, raw)
	}
	return v.Peers
}

func callPeers(t *testing.T, p *Plugin, tool string, args map[string]any, cc CallContext) map[string]Peer {
	t.Helper()
	res, err := p.Call(context.Background(), tool, args, cc)
	if err != nil || !res.OK {
		t.Fatalf("%s: %v %+v", tool, err, res)
	}
	return peersOf(t, res.Data)
}

func owner(origin string) CallContext {
	return CallContext{Origin: origin, Principal: principal.Owner.String()}
}

// A read reaches the call with the caller's argument in it and the marks
// of the call it is for; one that times out leaves the other alone.
func TestPeerReads(t *testing.T) {
	t.Parallel()
	eat, _, _ := peerPair(t, "walk.steps", "walk.slow")
	start := time.Now()
	cc := owner(OriginAgent)
	cc.Interactive = true
	peers := callPeers(t, eat, "join", map[string]any{"day": "2026-03-01"}, cc)
	if d := time.Since(start); d > 2*peerTimeout {
		t.Errorf("the reads did not run side by side within their bound: %s", d)
	}
	if p := peers["slow"]; p.OK || p.Code != PeerTimeout {
		t.Errorf("slow: %+v", p)
	}
	var got struct {
		Args    map[string]any `json:"args"`
		Context CallContext    `json:"context"`
	}
	if p := peers["steps"]; !p.OK || json.Unmarshal(p.Data, &got) != nil {
		t.Fatalf("steps: %+v", p)
	}
	if got.Args["day"] != "2026-03-01" || got.Args["n"] != 2.0 {
		t.Errorf("args: %v", got.Args)
	}
	c := got.Context
	if c.Origin != OriginPlugin || c.Via != "eat" || c.RootOrigin != OriginAgent || c.Principal != "owner" ||
		!c.Interactive || c.Attended == nil || !*c.Attended {
		t.Errorf("context: %+v", c)
	}
}

func TestPeerNeedsConsent(t *testing.T) {
	t.Parallel()
	eat, _, runs := peerPair(t)
	peers := callPeers(t, eat, "join", nil, owner(OriginTap))
	for _, as := range []string{"steps", "slow"} {
		if p := peers[as]; p.OK || p.Code != PeerNotAllowed {
			t.Errorf("%s: %+v", as, p)
		}
	}
	if runs("steps")+runs("slow") != 0 {
		t.Error("a read without consent ran the peer")
	}
	if got := strings.Join(eat.UnreadNeeds(), " "); got != "walk.bad walk.big walk.missing walk.private walk.slow walk.steps" {
		t.Errorf("UnreadNeeds = %s", got)
	}
}

func TestPeerCodes(t *testing.T) {
	t.Parallel()
	eat, _, runs := peerPair(t, "walk.private", "walk.missing", "walk.big", "walk.bad")
	peers := callPeers(t, eat, "odd", nil, owner(OriginCLI))
	for as, want := range map[string]string{"private": PeerNotAllowed, "missing": PeerNotFound, "big": PeerTooLarge, "bad": PeerFailed} {
		if p := peers[as]; p.OK || p.Code != want || len(p.Data) != 0 {
			t.Errorf("%s: %v %s, want %s", as, p.OK, p.Code, want)
		}
	}
	if runs("private") != 0 {
		t.Error("a tool that is not shared ran")
	}
	// Loaded alone, a plugin has nobody to read.
	alone := loaded(t, eat.Entry)
	if p := callPeers(t, alone, "odd", nil, owner(OriginCLI))["big"]; p.Code != PeerNotFound {
		t.Errorf("alone: %+v", p)
	}
}

// What the owner keeps from the agent stays kept when another plugin asks
// for a call of the agent's, whatever a tile read before.
func TestPeerAgentLevelOff(t *testing.T) {
	t.Parallel()
	eat, walk, runs := peerPair(t, "walk.steps")
	view := func() Peer {
		t.Helper()
		res, err := eat.View(context.Background(), "day", nil)
		if err != nil {
			t.Fatal(err)
		}
		return peersOf(t, res.Root)["steps"]
	}
	if p := view(); !p.OK || !strings.Contains(string(p.Data), `"root_origin":"view"`) {
		t.Fatalf("view: %+v", p)
	}
	if _, err := walk.Call(context.Background(), "switch", map[string]any{"off": true}, owner(OriginTap)); err != nil {
		t.Fatal(err)
	}
	if p := view(); !p.OK {
		t.Errorf("the owner's tile lost its figure: %+v", p)
	}
	if p := callPeers(t, eat, "join", nil, owner(OriginAgent))["steps"]; p.OK || p.Code != PeerNotAllowed {
		t.Errorf("the agent got it through another plugin: %+v", p)
	}
	// An owner's tool the owner approved for the agent answers the agent.
	cc := owner(OriginCLI)
	cc.forAgent = true
	if p := callPeers(t, eat, "owners", nil, cc)["steps"]; p.OK || p.Code != PeerNotAllowed {
		t.Errorf("an approved call got it for the agent: %+v", p)
	}
	if p := callPeers(t, eat, "owners", nil, owner(OriginCLI))["steps"]; !p.OK {
		t.Errorf("the owner's own call: %+v", p)
	}
	if n := runs("steps"); n != 5 {
		t.Errorf("walk.steps ran %d times, want 5", n)
	}
}

func TestPeerCache(t *testing.T) {
	t.Parallel()
	eat, walk, runs := peerPair(t, "walk.steps")
	now := time.Now()
	eat.peers.now = func() time.Time { return now }
	draw := func() {
		t.Helper()
		if _, err := eat.View(context.Background(), "day", nil); err != nil {
			t.Fatal(err)
		}
	}
	want := func(n int, when string) {
		t.Helper()
		if got := runs("steps"); got != n {
			t.Errorf("%s: walk.steps ran %d times, want %d", when, got, n)
		}
	}
	draw()
	draw()
	want(1, "two draws")
	now = now.Add(peerCacheTTL)
	draw()
	want(2, "after the cache's time")
	if _, err := walk.Call(context.Background(), "switch", nil, owner(OriginTap)); err != nil {
		t.Fatal(err)
	}
	draw()
	want(3, "after a write on the peer")
	callPeers(t, eat, "owners", nil, owner(OriginCLI))
	want(4, "another kind of caller")
}

func TestPeersAreNotChained(t *testing.T) {
	t.Parallel()
	_, walk, runs := peerPair(t, "walk.steps")
	p := callPeers(t, walk, "back", nil, owner(OriginCLI))["chain"]
	if !p.OK || !strings.Contains(string(p.Data), `"none":true`) || runs("steps") != 0 {
		t.Errorf("chain: %s, walk.steps ran %d times", p.Data, runs("steps"))
	}
}

func TestManifestPeerRules(t *testing.T) {
	for want, change := range map[string]func(*Manifest){
		"only a read tool":     func(m *Manifest) { m.Tools[1].Share = true },
		"origins must include": func(m *Manifest) { m.Tools[0].Share, m.Tools[0].Origins = true, []string{OriginAgent} },
		"needs more than 4":    func(m *Manifest) { m.Tools[0].Needs = make([]Need, 5) },
		"invalid or repeated":  func(m *Manifest) { m.Views[0].Needs = []Need{{As: "A", Plugin: "walk", Tool: "steps"}} },
		"reads the plugin":     func(m *Manifest) { m.Views[0].Needs = []Need{{As: "a", Plugin: "fake", Tool: "echo"}} },
		"whole value of an arg": func(m *Manifest) {
			m.Views[0].Needs = []Need{{As: "a", Plugin: "walk", Tool: "steps", Args: map[string]any{"x": "y {{args.z}}"}}}
		},
	} {
		m := fakeManifest("fake")
		change(&m)
		if err := m.Validate("fake"); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want %q, got %v", want, err)
		}
	}
}

func TestReadsConfig(t *testing.T) {
	for reads, want := range map[string]string{
		"vitals":                   "is not a plugin's tool",
		"eat.series":               "own tool",
		"walk.steps walk.steps":    "listed twice",
		"walk.steps vitals.series": "",
	} {
		c := config.PluginsConfig{Entries: []config.PluginEntry{{Name: "eat", Path: "/x", Reads: strings.Fields(reads)}}}
		err := c.Validate()
		if (want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), want)) {
			t.Errorf("%s: %v, want %q", reads, err, want)
		}
	}
}
