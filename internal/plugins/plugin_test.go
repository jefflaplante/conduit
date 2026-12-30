package plugins

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"conduit/internal/approval"
	"conduit/internal/config"
	"conduit/internal/principal"
	"conduit/internal/tools/types"
)

// The test binary doubles as the plugin: the runner always sets
// CONDUIT_PLUGIN, and FAKE_MODE picks a behaviour.
func TestMain(m *testing.M) {
	if os.Getenv("CONDUIT_PLUGIN") != "" {
		os.Exit(fakePlugin(os.Args[1:]))
	}
	os.Exit(m.Run())
}

func fakeManifest(name string) Manifest {
	return Manifest{
		Protocol: 1, Name: name, Version: "1.0.0", Description: "A fake plugin for tests.",
		Guide: "Use fake_echo to echo text.",
		Tools: []Tool{
			{Name: "echo", Description: "Echo the text back.", Effect: "read",
				InputSchema: map[string]any{"type": "object", "properties": map[string]any{"text": map[string]any{"type": "string"}}}},
			{Name: "store", Description: "Store a value.", Effect: "write", Changes: []string{"items"},
				InputSchema: map[string]any{"type": "object"}},
		},
		Views: []View{{Name: "items", Description: "The items."}},
	}
}

// rootMark is " root=<origin>", or nothing.
func rootMark(c CallContext) string {
	if c.RootOrigin == "" {
		return ""
	}
	return " root=" + c.RootOrigin
}

// attendedMark is " attended=<bool>", or " attended=unset" when the
// gateway sent none.
func attendedMark(cc CallContext) string {
	if cc.Attended == nil {
		return " attended=unset"
	}
	return fmt.Sprintf(" attended=%v", *cc.Attended)
}

func fakePlugin(args []string) int {
	mode := os.Getenv("FAKE_MODE")
	name := os.Getenv("CONDUIT_PLUGIN")
	if len(args) < 2 || args[0] != "conduit" {
		fmt.Fprintln(os.Stderr, "usage: conduit manifest|call|view")
		return 2
	}
	tool := ""
	if len(args) > 2 {
		tool = args[2]
	}
	if mode == "series" {
		return fakeSeriesRun(args[1])
	}
	if code, ok := fakePeerRun(mode, args[1], tool); ok {
		return code
	}
	out := json.NewEncoder(os.Stdout)
	switch args[1] {
	case "manifest":
		switch mode {
		case "badjson":
			fmt.Print("{not json")
			return 0
		case "exit":
			fmt.Fprintln(os.Stderr, "boom: token=abcdef")
			return 3
		case "sleep":
			time.Sleep(30 * time.Second)
		case "big":
			fmt.Print(strings.Repeat("x", MaxManifestBytes+10))
			return 0
		}
		m := fakeManifest(name)
		if mode == "wrongname" {
			m.Name = "other"
		}
		if mode == "origins" {
			m.Tools[0].DataInMessage = true
			m.Tools[1].Origins = []string{OriginTap, OriginCLI}
		}
		if mode == "owner" {
			m.Tools[0].Origins = []string{OriginCLI}
		}
		if mode == "badorigin" {
			m.Tools[1].Origins = []string{"taps"}
		}
		_ = out.Encode(m)
	case "call":
		var req CallRequest
		data, _ := io.ReadAll(os.Stdin)
		if err := json.Unmarshal(data, &req); err != nil || len(args) < 3 || req.Tool != args[2] {
			fmt.Fprintln(os.Stderr, "bad request")
			return 1
		}
		if mode == "slow" {
			if msg := slowCall(req.Tool); msg != "" {
				_ = out.Encode(CallResult{OK: false, Error: msg})
				return 0
			}
		}
		switch req.Tool {
		case "echo":
			text, _ := req.Args["text"].(string)
			if text == "" {
				_ = out.Encode(CallResult{OK: false, Error: "text is required"})
				return 0
			}
			env := ""
			if mode == "env" {
				env = " SECRET=" + os.Getenv("FAKE_SECRET_PARENT") + " PATH_SET=" + fmt.Sprint(os.Getenv("PATH") != "") +
					" SHELL=" + os.Getenv("CONDUIT_TOOL_SHELL")
			}
			_ = out.Encode(CallResult{OK: true, Content: "echo: " + text + " origin=" + req.Context.Origin +
				" principal=" + req.Context.Principal +
				" interactive=" + fmt.Sprint(req.Context.Interactive) + attendedMark(req.Context) + rootMark(req.Context) + env, Data: json.RawMessage(`{"n":1}`)})
		case "store":
			next, _ := req.Args["next"].(float64)
			_ = out.Encode(CallResult{OK: true, Changed: []string{"items", "undeclared"}, NextTickSeconds: next})
		}
	case "view":
		_ = out.Encode(ViewResult{OK: true, Title: "Items", Root: json.RawMessage(`{"type":"text","text":"hi"}`)})
	default:
		return 2
	}
	return 0
}

// slowCall is the "slow" mode's call, in $FAKE_DIR. A read waits until
// three reads have started, so it fails unless they run at the same time.
// A write logs when it starts and ends, around a short sleep, so the test
// can see whether two writes overlapped. Neither depends on how fast the
// machine starts processes.
func slowCall(tool string) string {
	dir := os.Getenv("FAKE_DIR")
	switch tool {
	case "echo":
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("read-%d", os.Getpid())), nil, 0o600); err != nil {
			return err.Error()
		}
		for deadline := time.Now().Add(4 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if m, _ := filepath.Glob(filepath.Join(dir, "read-*")); len(m) >= 3 {
				return ""
			}
		}
		return "the other read calls never started: reads do not run in parallel"
	case "store":
		f, err := os.OpenFile(filepath.Join(dir, "writes"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return err.Error()
		}
		defer f.Close()
		fmt.Fprintf(f, "%d start\n", time.Now().UnixNano())
		time.Sleep(100 * time.Millisecond)
		fmt.Fprintf(f, "%d end\n", time.Now().UnixNano())
	}
	return ""
}

// fakeEntry is an entry that runs this test binary as the plugin.
func fakeEntry(t *testing.T, mode string) config.PluginEntry {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// Copy it to a private 0700 path: the build cache's mode is not ours
	// to rely on.
	dir := t.TempDir()
	path := filepath.Join(dir, "fake")
	src, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, src, 0o700); err != nil {
		t.Fatal(err)
	}
	return config.PluginEntry{Name: "fake", Path: path, Env: map[string]string{"FAKE_MODE": mode}, TimeoutSeconds: 5}
}

func loaded(t *testing.T, e config.PluginEntry) *Plugin {
	t.Helper()
	p := New(e, "")
	if err := p.LoadManifest(context.Background()); err != nil {
		t.Fatalf("load: %v", err)
	}
	return p
}

func TestLoadAndCall(t *testing.T) {
	p := loaded(t, fakeEntry(t, ""))
	ts := p.Tools()
	if len(ts) != 2 || ts[0].Name() != "fake_echo" || ts[1].Name() != "fake_store" {
		t.Fatalf("tools = %v", ts)
	}
	ctx := principal.With(context.Background(), principal.Owner)
	res, err := ts[0].Execute(ctx, map[string]any{"text": "hello"})
	if err != nil || !res.Success {
		t.Fatalf("execute: %v %+v", err, res)
	}
	if res.Content != "echo: hello origin=agent principal=owner interactive=false attended=false" {
		t.Errorf("content = %q", res.Content)
	}
	data := res.Data
	if data["plugin"] != "fake" || data["result"].(map[string]any)["n"] != float64(1) {
		t.Errorf("data = %v", data)
	}

	// A tool failure is an unsuccessful result, not an error.
	res, err = ts[0].Execute(ctx, map[string]any{})
	if err != nil || res.Success || res.Error != "text is required" {
		t.Fatalf("failure: %v %+v", err, res)
	}

	// A write reports its changed views and a policy class.
	res, _ = ts[1].Execute(ctx, nil)
	if !res.Success || res.Content != "Done." || fmt.Sprint(res.Data["changed"]) != "[items]" {
		t.Errorf("store = %+v", res)
	}
	pt := ts[1].(*PluginTool)
	if acts := pt.ClassifyActions(ctx, nil); len(acts) != 1 || acts[0].Class != "plugin.fake.store" {
		t.Errorf("actions = %v", acts)
	}
	if acts := ts[0].(*PluginTool).ClassifyActions(ctx, nil); acts != nil {
		t.Errorf("read tool has actions %v", acts)
	}
	if !ts[0].(*PluginTool).ReadOnly() || pt.ReadOnly() || !pt.UntrustedOutput() {
		t.Error("traits wrong")
	}
	if st := pt.SelfTest(ctx, nil); st.Status != types.SelfTestStatusOK {
		t.Errorf("selftest = %+v", st)
	}
}

func TestCallContextTap(t *testing.T) {
	p := loaded(t, fakeEntry(t, ""))
	ctx := approval.WithNonInteractive(context.Background(), "tap")
	res, _ := p.Tools()[0].Execute(ctx, map[string]any{"text": "x"})
	if !strings.Contains(res.Content, "origin=tap principal=system") {
		t.Errorf("content = %q", res.Content)
	}
}

// Only an agent turn a person is in is interactive: not a scheduled turn,
// a wake, a turn resumed after a restart, or a tap.
func TestCallContextInteractive(t *testing.T) {
	p := loaded(t, fakeEntry(t, ""))
	live := approval.WithInteractiveOrigin(context.Background(), approval.Origin{Source: "websocket"})
	for name, tc := range map[string]struct {
		ctx  context.Context
		want string
	}{
		"live turn":      {live, "origin=agent principal=system interactive=true attended=true"},
		"no origin":      {context.Background(), "origin=agent principal=system interactive=false attended=false"},
		"cron":           {approval.WithNonInteractive(context.Background(), "cron"), "origin=agent principal=system interactive=false attended=false"},
		"wake":           {types.WithWakeSource(live, "subagent"), "origin=agent principal=system interactive=false attended=false"},
		"restart resume": {approval.WithInteractiveOrigin(context.Background(), approval.Origin{Source: types.WakeSourceRestartResume}), "origin=agent principal=system interactive=false attended=false"},
		"tap":            {approval.WithNonInteractive(context.Background(), "tap"), "origin=tap principal=system interactive=false attended=true"},
	} {
		res, _ := p.Tools()[0].Execute(tc.ctx, map[string]any{"text": "x"})
		if !strings.Contains(res.Content, tc.want) {
			t.Errorf("%s: content = %q, want %q", name, res.Content, tc.want)
		}
	}
}

func TestEnvironmentIsScrubbed(t *testing.T) {
	t.Setenv("FAKE_SECRET_PARENT", "leak")
	p := loaded(t, fakeEntry(t, "env"))
	res, _ := p.Tools()[0].Execute(context.Background(), map[string]any{"text": "x"})
	if !strings.Contains(res.Content, "SECRET= PATH_SET=true SHELL=1") {
		t.Errorf("content = %q", res.Content)
	}
}

func TestLoadFailures(t *testing.T) {
	for mode, want := range map[string]string{
		"badjson":   "not valid JSON",
		"exit":      "exited with status 3",
		"wrongname": `names the plugin "other"`,
		"big":       "printed more than",
	} {
		t.Run(mode, func(t *testing.T) {
			err := New(fakeEntry(t, mode), "").LoadManifest(context.Background())
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("err = %v, want %q", err, want)
			}
			if mode == "exit" && !strings.Contains(err.Error(), "boom") {
				t.Errorf("stderr missing: %v", err)
			}
		})
	}
}

func TestManifestTimeout(t *testing.T) {
	e := fakeEntry(t, "sleep")
	e.TimeoutSeconds = 1
	start := time.Now()
	err := New(e, "").LoadManifest(context.Background())
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("err = %v", err)
	}
	if time.Since(start) > 10*time.Second {
		t.Errorf("took %s", time.Since(start))
	}
}

func TestExecutableChecks(t *testing.T) {
	e := fakeEntry(t, "")
	if err := os.Chmod(e.Path, 0o722); err != nil {
		t.Fatal(err)
	}
	if err := New(e, "").LoadManifest(context.Background()); err == nil || !strings.Contains(err.Error(), "group or others") {
		t.Errorf("writable: %v", err)
	}
	e.Path = filepath.Dir(e.Path)
	if err := New(e, "").LoadManifest(context.Background()); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Errorf("dir: %v", err)
	}
}

func TestToolFilterAndLoad(t *testing.T) {
	e := fakeEntry(t, "")
	e.Tools = []string{"echo"}
	bad := fakeEntry(t, "exit")
	bad.Name = "bad"
	off := fakeEntry(t, "")
	off.Name, off.Disabled = "off", true
	ps := Load(context.Background(), config.PluginsConfig{Entries: []config.PluginEntry{e, bad, off}}, "", nil)
	if len(ps) != 3 || !ps[0].Loaded() || ps[1].Loaded() || ps[1].Err == nil || ps[2].Loaded() || ps[2].Err != nil {
		t.Fatalf("load = %+v", ps)
	}
	if ts := ps[0].Tools(); len(ts) != 1 || ts[0].Name() != "fake_echo" {
		t.Errorf("filtered tools = %v", ts)
	}
	g := Guides(ps)
	if !strings.HasPrefix(g, "### fake (tools fake_*)") || !strings.Contains(g, "Use fake_echo") || strings.Contains(g, "bad") {
		t.Errorf("guides = %q", g)
	}
	// The description stands in for a guide, and is not repeated beside one.
	desc := ps[0].Manifest.Description
	if desc == "" || strings.Contains(g, desc) {
		t.Errorf("guides repeat the description %q: %q", desc, g)
	}
	ps[0].Manifest.Guide = ""
	if g := Guides(ps); !strings.Contains(g, desc) {
		t.Errorf("guides without a guide = %q", g)
	}

	e.Tools = []string{"missing"}
	if err := New(e, "").LoadManifest(context.Background()); err == nil || !strings.Contains(err.Error(), "does not declare") {
		t.Errorf("filter: %v", err)
	}
}

func TestView(t *testing.T) {
	p := loaded(t, fakeEntry(t, ""))
	v, err := p.View(context.Background(), "items", nil)
	if err != nil || !v.OK || v.Title != "Items" || string(v.Root) != `{"type":"text","text":"hi"}` {
		t.Fatalf("view = %+v %v", v, err)
	}
}

func TestManifestValidate(t *testing.T) {
	mut := func(f func(*Manifest)) error {
		m := fakeManifest("fake")
		f(&m)
		return m.Validate("fake")
	}
	cases := map[string]func(*Manifest){
		"protocol":       func(m *Manifest) { m.Protocol = 2 },
		"no tools":       func(m *Manifest) { m.Tools = nil },
		"dup tool":       func(m *Manifest) { m.Tools = append(m.Tools, m.Tools[0]) },
		"bad tool name":  func(m *Manifest) { m.Tools[0].Name = "Echo" },
		"effect":         func(m *Manifest) { m.Tools[0].Effect = "delete" },
		"schema type":    func(m *Manifest) { m.Tools[0].InputSchema = map[string]any{"type": "string"} },
		"no schema":      func(m *Manifest) { m.Tools[0].InputSchema = nil },
		"unknown view":   func(m *Manifest) { m.Tools[1].Changes = []string{"nope"} },
		"control chars":  func(m *Manifest) { m.Guide = "hi\x1b[31m" },
		"no description": func(m *Manifest) { m.Description = " " },
		"long guide":     func(m *Manifest) { m.Guide = strings.Repeat("a", MaxGuideChars+1) },
	}
	if err := mut(func(*Manifest) {}); err != nil {
		t.Fatalf("valid manifest refused: %v", err)
	}
	for name, f := range cases {
		if err := mut(f); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// A model's parallel tool calls: write calls to one plugin run one at a
// time, read calls together.
func TestWriteCallsSerialized(t *testing.T) {
	e := fakeEntry(t, "slow")
	dir := t.TempDir()
	e.Env["FAKE_DIR"] = dir
	p := loaded(t, e)
	ctx := context.Background()
	run := func(tool string) {
		errs := make(chan error, 3)
		for i := 0; i < 3; i++ {
			go func() {
				res, err := p.Call(ctx, tool, map[string]any{"text": "x"}, CallContext{Origin: "agent"})
				if err == nil && !res.OK {
					err = fmt.Errorf("%s", res.Error)
				}
				errs <- err
			}()
		}
		for i := 0; i < 3; i++ {
			if err := <-errs; err != nil {
				t.Fatalf("%s: %v", tool, err)
			}
		}
	}
	run("echo") // fails unless the three reads run together
	run("store")
	log, err := os.ReadFile(filepath.Join(dir, "writes"))
	if err != nil {
		t.Fatal(err)
	}
	// Ordered by time, the log must alternate start, end, start, end...
	lines := strings.Fields(strings.ReplaceAll(string(log), "\n", " "))
	type event struct {
		at   int64
		kind string
	}
	var evs []event
	for i := 0; i+1 < len(lines); i += 2 {
		var at int64
		fmt.Sscan(lines[i], &at)
		evs = append(evs, event{at, lines[i+1]})
	}
	sort.Slice(evs, func(a, b int) bool { return evs[a].at < evs[b].at })
	if len(evs) != 6 {
		t.Fatalf("write log = %q", log)
	}
	for i, ev := range evs {
		if want := map[bool]string{true: "start", false: "end"}[i%2 == 0]; ev.kind != want {
			t.Fatalf("write calls overlapped: %q", log)
		}
	}

	// A call waiting for the write slot gives up with its context.
	p.gate.writing <- struct{}{}
	defer func() { <-p.gate.writing }()
	wctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if _, err := p.Call(wctx, "store", nil, CallContext{}); err == nil || !strings.Contains(err.Error(), "waiting for another write call") {
		t.Fatalf("blocked write: err = %v", err)
	}
}

// A successful call's declared changed views reach the OnChanged hook;
// views the manifest does not declare are dropped.
func TestOnChanged(t *testing.T) {
	p := loaded(t, fakeEntry(t, ""))
	var got []string
	p.OnChanged(func(plugin string, views []string) { got = append(got, plugin+":"+strings.Join(views, ",")) })
	if _, err := p.Call(context.Background(), "store", nil, CallContext{}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Call(context.Background(), "echo", map[string]any{"text": "x"}, CallContext{}); err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ";") != "fake:items" {
		t.Fatalf("OnChanged calls = %v", got)
	}
	if !p.HasView("items") || p.HasView("undeclared") {
		t.Error("HasView")
	}
	if _, ok := p.EnabledTool("store"); !ok {
		t.Error("EnabledTool(store)")
	}
}

// A successful call that asks for the next timer round reaches the
// OnNextTick hook; one that asks for nothing, or not above 0, does not.
func TestOnNextTick(t *testing.T) {
	p := loaded(t, fakeEntry(t, ""))
	var got []float64
	p.OnNextTick(func(plugin string, seconds float64) {
		if plugin != "fake" {
			t.Errorf("plugin = %q", plugin)
		}
		got = append(got, seconds)
	})
	for _, args := range []map[string]any{nil, {"next": 12.5}, {"next": 0}, {"next": -3}, {"next": 2}} {
		res, err := p.Call(context.Background(), "store", args, CallContext{Origin: OriginTap})
		if err != nil || !res.OK {
			t.Fatalf("store %v: %v %+v", args, err, res)
		}
	}
	if fmt.Sprint(got) != "[12.5 2]" {
		t.Fatalf("OnNextTick calls = %v", got)
	}
}

func TestPrivateDataDir(t *testing.T) {
	e := fakeEntry(t, "ok")
	e.PrivateData = true
	// Without a data directory the plugin does not load.
	if err := New(e, "").LoadManifest(context.Background()); err == nil || !strings.Contains(err.Error(), "private_data") {
		t.Fatalf("no data root: %v", err)
	}
	root := filepath.Join(t.TempDir(), "data")
	p := New(e, root)
	if err := p.LoadManifest(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(root, "plugin-data", e.Name)
	if p.PrivateDir() != want {
		t.Fatalf("PrivateDir = %q, want %q", p.PrivateDir(), want)
	}
	if !contains(p.r.env(), EnvDataDir+"="+want) {
		t.Fatalf("env = %v", p.r.env())
	}
	// A directory someone loosened is tightened at the next load.
	if err := os.Chmod(want, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := New(e, root).LoadManifest(context.Background()); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(want); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("mode = %v %v", fi.Mode().Perm(), err)
	}
	// A plain entry gets no directory and no variable.
	e.PrivateData = false
	plain := New(e, root)
	if plain.PrivateDir() != "" {
		t.Fatal("a plain entry has a private directory")
	}
	for _, kv := range plain.r.env() {
		if strings.HasPrefix(kv, EnvDataDir+"=") {
			t.Fatalf("a plain entry got %s", kv)
		}
	}
}

func TestIngestTool(t *testing.T) {
	e := fakeEntry(t, "ok")
	p := New(e, "")
	if err := p.LoadManifest(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, ok := p.IngestTool(); ok {
		t.Fatal("an entry without ingest has an ingest tool")
	}
	name := p.Manifest.Tools[0].Name
	e.Ingest = &config.PluginIngest{Tool: name}
	p = New(e, "")
	if err := p.LoadManifest(context.Background()); err != nil {
		t.Fatal(err)
	}
	if tool, ok := p.IngestTool(); !ok || tool.Name != name {
		t.Fatalf("IngestTool = %v %v", tool, ok)
	}
	e.Ingest = &config.PluginIngest{Tool: "nosuch"}
	if err := New(e, "").LoadManifest(context.Background()); err == nil || !strings.Contains(err.Error(), "ingest names the tool") {
		t.Fatalf("an unknown ingest tool loaded: %v", err)
	}
}

func TestDeviceTool(t *testing.T) {
	e := fakeEntry(t, "ok")
	if _, ok := loaded(t, e).DeviceTool("store"); ok {
		t.Fatal("a tool the entry does not list is a device tool")
	}
	e.DeviceTools = []string{"store"}
	p := loaded(t, e)
	if tool, ok := p.DeviceTool("store"); !ok || tool.Name != "store" {
		t.Fatalf("DeviceTool = %v %v", tool, ok)
	}
	if _, ok := p.DeviceTool("echo"); ok {
		t.Fatal("echo is not listed")
	}
	e.DeviceTools = []string{"nosuch"}
	if err := New(e, "").LoadManifest(context.Background()); err == nil || !strings.Contains(err.Error(), "device_tools names the tool") {
		t.Fatalf("an unknown device tool loaded: %v", err)
	}
	m := &Manifest{Tools: []Tool{{Name: "wipe", Origins: []string{OriginTap}}}}
	e.DeviceTools = []string{"wipe"}
	if err := New(e, "").checkDeviceTools(m); err == nil || !strings.Contains(err.Error(), "origins do not include") {
		t.Fatalf("a tool closed to devices loaded: %v", err)
	}
}

func TestQueryTool(t *testing.T) {
	e := fakeEntry(t, "ok")
	if _, ok := loaded(t, e).QueryTool(); ok {
		t.Fatal("an entry without query has a query tool")
	}
	// echo is declared a read, store a write.
	e.Query = &config.PluginQuery{Tool: "echo"}
	if tool, ok := loaded(t, e).QueryTool(); !ok || tool.Name != "echo" {
		t.Fatalf("QueryTool = %v %v", tool, ok)
	}
	e.Query = &config.PluginQuery{Tool: "store"}
	p := New(e, "")
	if err := p.LoadManifest(context.Background()); err == nil || !strings.Contains(err.Error(), "must be a read tool") || p.Loaded() {
		t.Fatalf("a write tool loaded as the query tool: %v", err)
	}
	e.Query = &config.PluginQuery{Tool: "nosuch"}
	p = New(e, "")
	if err := p.LoadManifest(context.Background()); err == nil || !strings.Contains(err.Error(), "query names the tool") || p.Loaded() {
		t.Fatalf("an unknown query tool loaded: %v", err)
	}
}

// Reload builds new plugins and reads their manifests again, but a plugin
// that keeps its name shares the write gate with the one it replaces: a
// write call still running on the old one holds off writes on the new one.
func TestReloadSharesCallGate(t *testing.T) {
	e := fakeEntry(t, "")
	prev := Load(context.Background(), config.PluginsConfig{Entries: []config.PluginEntry{e}}, "", nil)
	if !prev[0].Loaded() {
		t.Fatalf("load: %v", prev[0].Err)
	}
	other := e
	other.Name = "other"
	next := Reload(context.Background(), config.PluginsConfig{Entries: []config.PluginEntry{e, other}}, "", nil, prev)
	if len(next) != 2 || next[0] == prev[0] || !next[0].Loaded() || !next[1].Loaded() {
		t.Fatalf("reload = %+v", next)
	}
	if next[0].gate != prev[0].gate {
		t.Fatal("the reloaded plugin has its own gate")
	}
	if next[1].gate == prev[0].gate {
		t.Fatal("a new plugin shares another's gate")
	}
	// The old plugin holds the write slot: the new one waits for it.
	prev[0].gate.writing <- struct{}{}
	defer func() { <-prev[0].gate.writing }()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := next[0].Call(ctx, "store", nil, CallContext{}); err == nil || !strings.Contains(err.Error(), "waiting for another write call") {
		t.Fatalf("write on the reloaded plugin: err = %v", err)
	}
	// The other plugin is not held.
	if _, err := next[1].Call(context.Background(), "store", nil, CallContext{}); err != nil {
		t.Fatalf("write on the new plugin: %v", err)
	}
}

// The manifest's origins are enforced in Plugin.Call for every caller,
// before the plugin runs, and every call carries the attended mark.
func TestOriginsAndAttended(t *testing.T) {
	p := loaded(t, fakeEntry(t, "origins"))
	for origin, ok := range map[string]bool{OriginAgent: false, OriginTimer: false, OriginDevice: false, OriginTap: true, OriginCLI: true} {
		res, err := p.Call(context.Background(), "store", nil, CallContext{Origin: origin})
		if err != nil || res.OK != ok {
			t.Errorf("%s: %+v %v", origin, res, err)
		}
		if !ok && res.Error != OriginRefusal("store", origin) {
			t.Errorf("%s: refusal %q", origin, res.Error)
		}
	}
	// The agent's call to an owner's tool asks for approval; with no
	// approver it is refused and nothing runs.
	echo, store := p.Tools()[0].(*PluginTool), p.Tools()[1].(*PluginTool)
	res, err := store.Execute(context.Background(), nil)
	if err != nil || res.Success || res.Data["approval_status"] != "refused_no_approver" {
		t.Fatalf("agent on an owner's tool: %+v %v", res, err)
	}
	for origin, want := range map[string]string{OriginTap: "attended=true", OriginCLI: "attended=true", OriginDevice: "attended=true", OriginTimer: "attended=false", OriginAgent: "attended=false"} {
		res, err := p.Call(context.Background(), "echo", map[string]any{"text": "x"}, CallContext{Origin: origin})
		if err != nil || !strings.Contains(res.Content, want) {
			t.Errorf("%s: %+v %v, want %s", origin, res, err, want)
		}
	}
	no := false
	if res, _ := p.Call(context.Background(), "echo", map[string]any{"text": "x"}, CallContext{Origin: OriginTap, Attended: &no}); !strings.Contains(res.Content, "attended=false") {
		t.Errorf("a caller's own mark is kept: %q", res.Content)
	}
	if !echo.IncludeDataInModelOutput() || store.IncludeDataInModelOutput() {
		t.Error("data_in_message is per tool")
	}
}

func TestUnknownOriginRefused(t *testing.T) {
	err := New(fakeEntry(t, "badorigin"), "").LoadManifest(context.Background())
	if err == nil || !strings.Contains(err.Error(), `unknown origin "taps"`) {
		t.Fatalf("a misspelt origin loaded: %v", err)
	}
}

func TestIngestAndQueryNeedDeviceOrigin(t *testing.T) {
	e := fakeEntry(t, "origins")
	e.Ingest = &config.PluginIngest{Tool: "store"}
	if err := New(e, "").LoadManifest(context.Background()); err == nil || !strings.Contains(err.Error(), "origins do not include") {
		t.Fatalf("ingest on a tool devices may not call: %v", err)
	}
}
