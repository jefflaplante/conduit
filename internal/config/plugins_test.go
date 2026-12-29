package config

import (
	"strings"
	"testing"

	"conduit/internal/surface"
)

func TestPluginsValidate(t *testing.T) {
	ok := PluginEntry{Name: "acme", Path: "/opt/acme/bin/acme"}
	if err := (&PluginsConfig{Entries: []PluginEntry{ok}}).Validate(); err != nil {
		t.Fatalf("valid entry refused: %v", err)
	}
	for name, e := range map[string]PluginEntry{
		"upper name":         {Name: "Acme", Path: "/x"},
		"underscore":         {Name: "ac_me", Path: "/x"},
		"empty name":         {Name: "", Path: "/x"},
		"relative path":      {Name: "acme", Path: "bin/acme"},
		"relative dir":       {Name: "acme", Path: "/x", Dir: "work"},
		"timeout":            {Name: "acme", Path: "/x", TimeoutSeconds: PluginMaxTimeoutSeconds + 1},
		"tool name":          {Name: "acme", Path: "/x", Tools: []string{"Add"}},
		"env name":           {Name: "acme", Path: "/x", Env: map[string]string{"A-B": "1"}},
		"tile name":          {Name: "acme", Path: "/x", Tiles: []string{"To-day"}},
		"tile twice":         {Name: "acme", Path: "/x", Tiles: []string{"today", "today"}},
		"too many tiles":     {Name: "acme", Path: "/x", Tiles: []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k", "l", "m", "n", "o", "p", "q"}},
		"ingest tool name":   {Name: "acme", Path: "/x", Ingest: &PluginIngest{Tool: "In-gest"}},
		"ingest no tool":     {Name: "acme", Path: "/x", Ingest: &PluginIngest{}},
		"ingest not in list": {Name: "acme", Path: "/x", Tools: []string{"list"}, Ingest: &PluginIngest{Tool: "ingest"}},
		"ingest too big":     {Name: "acme", Path: "/x", Ingest: &PluginIngest{Tool: "ingest", MaxBytes: PluginIngestMaxBytes + 1}},
		"ingest negative":    {Name: "acme", Path: "/x", Ingest: &PluginIngest{Tool: "ingest", MaxBytes: -1}},
		"query tool name":    {Name: "acme", Path: "/x", Query: &PluginQuery{Tool: "Sea-rch"}},
		"query no tool":      {Name: "acme", Path: "/x", Query: &PluginQuery{}},
		"query not in list":  {Name: "acme", Path: "/x", Tools: []string{"list"}, Query: &PluginQuery{Tool: "search"}},
		"query too big":      {Name: "acme", Path: "/x", Query: &PluginQuery{Tool: "search", MaxBytes: PluginIngestMaxBytes + 1}},
		"device tool name":   {Name: "acme", Path: "/x", DeviceTools: []string{"Mer-ge"}},
		"device not in list": {Name: "acme", Path: "/x", Tools: []string{"list"}, DeviceTools: []string{"merge"}},
		"device twice":       {Name: "acme", Path: "/x", DeviceTools: []string{"merge", "merge"}},
		"device too many":    {Name: "acme", Path: "/x", DeviceTools: make([]string, PluginMaxDeviceTools+1)},
		"query negative":     {Name: "acme", Path: "/x", Query: &PluginQuery{Tool: "search", MaxBytes: -1}},
		"data dir in env":    {Name: "acme", Path: "/x", Env: map[string]string{"CONDUIT_PLUGIN_DATA": "/tmp/x"}},
		"page, no tiles":     {Name: "acme", Path: "/x", Page: "Journal"},
		"backup, no data":    {Name: "acme", Path: "/x", Backup: true},
		"page a number":      {Name: "acme", Path: "/x", Tiles: []string{"today"}, Page: "2"},
		"page padded":        {Name: "acme", Path: "/x", Tiles: []string{"today"}, Page: " Journal"},
		"page too long":      {Name: "acme", Path: "/x", Tiles: []string{"today"}, Page: strings.Repeat("x", PluginMaxPageName+1)},
		"page control":       {Name: "acme", Path: "/x", Tiles: []string{"today"}, Page: "Jour\tnal"},
		"home tile, no page": {Name: "acme", Path: "/x", Tiles: []string{"today"}, HomeTiles: []string{"today"}},
		"home tile unlisted": {Name: "acme", Path: "/x", Tiles: []string{"today"}, Page: "Journal", HomeTiles: []string{"week"}},
		"home tile twice":    {Name: "acme", Path: "/x", Tiles: []string{"today"}, Page: "Journal", HomeTiles: []string{"today", "today"}},
		"household unlisted": {Name: "acme", Path: "/x", Tiles: []string{"today"}, HouseholdViews: []string{"week"}},
		"household twice":    {Name: "acme", Path: "/x", Tiles: []string{"today"}, HouseholdViews: []string{"today", "today"}},
		"household long":     {Name: strings.Repeat("a", 24), Path: "/x", Tiles: []string{strings.Repeat("b", 32)}, HouseholdViews: []string{strings.Repeat("b", 32)}},
		"layout, no page":    {Name: "acme", Path: "/x", Tiles: []string{"today"}, PageLayout: &surface.PageLayout{Kind: "master"}},
		"layout bad":         {Name: "acme", Path: "/x", Tiles: []string{"today"}, Page: "Journal", PageLayout: &surface.PageLayout{Kind: "columns", Widths: []float64{1}}},
		"members word":       {Name: "acme", Path: "/x", Members: "all"},
		"shared, no tools":   {Name: "acme", Path: "/x", Members: "shared"},
		"shared, paths":      {Name: "acme", Path: "/x", Members: "shared", MemberTools: []string{"paths"}},
		"shared, not listed": {Name: "acme", Path: "/x", Tools: []string{"a"}, Members: "shared", MemberTools: []string{"b"}},
		"shared, twice":      {Name: "acme", Path: "/x", Members: "shared", MemberTools: []string{"a", "a"}},
		"shared, env":        {Name: "acme", Path: "/x", Members: "shared", MemberTools: []string{"a"}, MemberEnv: map[string]string{"A": "b"}},
		"shared, args":       {Name: "acme", Path: "/x", Members: "shared", MemberTools: []string{"a"}, MemberArgs: []string{"a"}},
		"shared, consent":    {Name: "acme", Path: "/x", Members: "shared", MemberTools: []string{"a"}, MemberConsent: true},
		"off, tools":         {Name: "acme", Path: "/x", MemberTools: []string{"a"}},
		"off, consent":       {Name: "acme", Path: "/x", Members: "off", MemberConsent: true},
		"own, no data":       {Name: "acme", Path: "/x", Members: "own"},
		"own, owner's args":  {Name: "acme", Path: "/x", PrivateData: true, Members: "own", Args: []string{"--dir", "/mine", "conduit"}},
		"own, home":          {Name: "acme", Path: "/x", PrivateData: true, Members: "own", MemberEnv: map[string]string{"HOME": "/x"}},
		"own, reserved env":  {Name: "acme", Path: "/x", PrivateData: true, Members: "own", MemberEnv: map[string]string{"CONDUIT_PLUGIN_MEMBER": "x"}},
		"own, bad env":       {Name: "acme", Path: "/x", PrivateData: true, Members: "own", MemberEnv: map[string]string{"A=B": "x"}},
		"tick tool":          {Name: "acme", Path: "/x", Tick: &PluginTick{Tool: "Tick", EverySeconds: 60}},
		"tick no tool":       {Name: "acme", Path: "/x", Tick: &PluginTick{EverySeconds: 60}},
		"tick too fast":      {Name: "acme", Path: "/x", Tick: &PluginTick{Tool: "tick", EverySeconds: PluginMinTickSeconds - 1}},
		"tick too slow":      {Name: "acme", Path: "/x", Tick: &PluginTick{Tool: "tick", EverySeconds: PluginMaxTickSeconds + 1}},
	} {
		if err := (&PluginsConfig{Entries: []PluginEntry{e}}).Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	paged := PluginEntry{Name: "acme", Path: "/x", Tiles: []string{"today", "glance"}, HouseholdViews: []string{"glance"}, Page: "My journal", HomeTiles: []string{"glance"},
		PageLayout: &surface.PageLayout{Kind: "columns", Widths: []float64{0.6, 0.4}}}
	if err := (&PluginsConfig{Entries: []PluginEntry{paged}}).Validate(); err != nil {
		t.Errorf("an entry with a page refused: %v", err)
	}
	for name, e := range map[string]PluginEntry{
		"off":    {Name: "acme", Path: "/x", Members: "off"},
		"shared": {Name: "acme", Path: "/x", Members: "shared", MemberTools: []string{"now"}},
		"own": {Name: "acme", Path: "/x", PrivateData: true, Members: "own", MemberConsent: true, Args: []string{"--dir", "/mine", "conduit"},
			MemberArgs: []string{"conduit"}, MemberEnv: map[string]string{"UNITS": "metric"}, MemberTools: []string{"add"}},
	} {
		if err := (&PluginsConfig{Entries: []PluginEntry{e}}).Validate(); err != nil {
			t.Errorf("members %s refused: %v", name, err)
		}
	}
	twelve := PluginEntry{Name: "acme", Path: "/x", Tiles: []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k", "l"}}
	if err := (&PluginsConfig{Entries: []PluginEntry{twelve}}).Validate(); err != nil {
		t.Errorf("twelve tiles refused: %v", err)
	}
	ingest := PluginEntry{Name: "acme", Path: "/x", Tools: []string{"ingest", "list"}, PrivateData: true,
		Ingest: &PluginIngest{Tool: "ingest", MaxBytes: PluginIngestMaxBytes}}
	if err := (&PluginsConfig{Entries: []PluginEntry{ingest}}).Validate(); err != nil {
		t.Errorf("an entry with ingest refused: %v", err)
	}
	if (*PluginIngest)(nil).Limit() != PluginIngestDefaultBytes || (&PluginIngest{}).Limit() != PluginIngestDefaultBytes ||
		(&PluginIngest{MaxBytes: 2048}).Limit() != 2048 {
		t.Error("ingest limit defaults are wrong")
	}
	query := PluginEntry{Name: "acme", Path: "/x", Tools: []string{"ingest", "search"},
		Ingest: &PluginIngest{Tool: "ingest"}, Query: &PluginQuery{Tool: "search", MaxBytes: PluginIngestMaxBytes}}
	if err := (&PluginsConfig{Entries: []PluginEntry{query}}).Validate(); err != nil {
		t.Errorf("an entry with query refused: %v", err)
	}
	if (*PluginQuery)(nil).Limit() != PluginIngestDefaultBytes || (&PluginQuery{}).Limit() != PluginIngestDefaultBytes ||
		(&PluginQuery{MaxBytes: 2048}).Limit() != 2048 {
		t.Error("query limit defaults are wrong")
	}
	for _, every := range []int{PluginMinTickSeconds, 60, PluginMaxTickSeconds} {
		ticked := PluginEntry{Name: "acme", Path: "/x", Tick: &PluginTick{Tool: "tick", EverySeconds: every}}
		if err := (&PluginsConfig{Entries: []PluginEntry{ticked}}).Validate(); err != nil {
			t.Errorf("a tick every %d s refused: %v", every, err)
		}
	}
	kept := PluginsConfig{Entries: []PluginEntry{
		{Name: "acme", Path: "/x", PrivateData: true, Backup: true},
		{Name: "other", Path: "/x", PrivateData: true},
		{Name: "off", Path: "/x", PrivateData: true, Backup: true, Disabled: true},
		{Name: "plain", Path: "/x"},
	}}
	if err := kept.Validate(); err != nil {
		t.Errorf("entries with backup refused: %v", err)
	}
	if got := strings.Join(kept.BackupDataNames(), ","); got != "acme,off" {
		t.Errorf("BackupDataNames = %q, want acme,off", got)
	}
	dup := PluginsConfig{Entries: []PluginEntry{ok, ok}}
	if err := dup.Validate(); err == nil || !strings.Contains(err.Error(), "twice") {
		t.Errorf("duplicate: %v", err)
	}
}

func TestPluginEntryDefaults(t *testing.T) {
	e := PluginEntry{}
	if e.Timeout() != PluginDefaultTimeoutSeconds || strings.Join(e.CommandArgs(), " ") != "conduit" {
		t.Errorf("defaults = %d %v", e.Timeout(), e.CommandArgs())
	}
	e.Args = []string{}
	if len(e.CommandArgs()) != 0 {
		t.Errorf("explicit empty args = %v", e.CommandArgs())
	}
}

func TestPluginsKeyAndChanged(t *testing.T) {
	for path, want := range map[string]bool{
		"plugins": true, "Plugins.entries": true, "plugins.entries.0.path": true,
		"plugin": false, "tools.enabled_tools": false,
	} {
		if got := IsPluginsKey(strings.Split(path, ".")); got != want {
			t.Errorf("IsPluginsKey(%s) = %v", path, got)
		}
	}
	a := &Config{Plugins: PluginsConfig{Entries: []PluginEntry{{Name: "acme", Path: "/x"}}}}
	b := &Config{Plugins: PluginsConfig{Entries: []PluginEntry{{Name: "acme", Path: "/x"}}}}
	if PluginsChanged(a, b) {
		t.Error("equal sections reported changed")
	}
	b.Plugins.Entries[0].Env = map[string]string{"K": "v"}
	if !PluginsChanged(a, b) {
		t.Error("env change missed")
	}
	if KeyRisk([]string{"plugins", "entries"}) == "" {
		t.Error("KeyRisk does not flag plugins")
	}
}

func TestPluginsParse(t *testing.T) {
	t.Setenv("TEST_PLUGIN_TOKEN", "abc")
	cfg, err := Parse([]byte(`{"ai":{},"port":19999,"tools":{"max_tool_chains":25,"enabled_tools":["Read"]},
		"plugins":{"entries":[{"name":"acme","path":"/opt/acme","env":{"ACME_TOKEN":"${TEST_PLUGIN_TOKEN}"}}]}}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Plugins.Entries[0].Env["ACME_TOKEN"]; got != "abc" {
		t.Errorf("env = %q", got)
	}
	if _, err := Parse([]byte(`{"ai":{},"port":19999,"tools":{"max_tool_chains":25,"enabled_tools":["Read"]},
		"plugins":{"entries":[{"name":"Bad","path":"/opt/acme"}]}}`)); err == nil {
		t.Error("invalid plugin name accepted")
	}
}
