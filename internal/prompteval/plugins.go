package prompteval

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"conduit/internal/ai"
	"conduit/internal/config"
	"conduit/internal/plugins"

	"gopkg.in/yaml.v3"
)

// A capture without plugins has some thirty tools; an install in use has
// two hundred, most of them plugins'. Whether a model finds the right one
// depends on that, so a capture loads a synthetic set, or real manifests.

// Values of CaptureOptions.Plugins that are not a directory.
const (
	PluginsSynthetic = "synthetic"
	PluginsNone      = "none"
)

//go:embed plugins/synthetic.yaml
var syntheticPlugins []byte

type pluginSpec struct {
	Name        string         `yaml:"name"`
	Description string         `yaml:"description"`
	Guide       string         `yaml:"guide"`
	PhoneSync   bool           `yaml:"phone_sync"`
	Timer       bool           `yaml:"timer"`
	Tools       []toolSpec     `yaml:"tools"`
	Resources   []resourceSpec `yaml:"resources"`
}

type toolSpec struct {
	Name        string   `yaml:"name"`
	Effect      string   `yaml:"effect"`
	Origins     []string `yaml:"origins"`
	Share       bool     `yaml:"share"`
	Description string   `yaml:"description"`
	// Params are "type|description|enum,values"; a type ending in ! is
	// required.
	Params map[string]string `yaml:"params"`
}

type resourceSpec struct {
	Noun   string            `yaml:"noun"`
	Plural string            `yaml:"plural"`
	Put    string            `yaml:"put"`
	Fields map[string]string `yaml:"fields"`
}

// loadManifests returns the manifests a capture loads, by plugin name.
func loadManifests(from string) (map[string][]byte, error) {
	switch from {
	case PluginsNone:
		return nil, nil
	case "", PluginsSynthetic:
		return syntheticManifests()
	}
	files, err := filepath.Glob(filepath.Join(from, "*.json"))
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("no manifests (*.json) in %s", from)
	}
	out := map[string][]byte{}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		var m struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(raw, &m); err != nil {
			return nil, fmt.Errorf("%s: %w", f, err)
		}
		if !config.ValidPluginName(m.Name) || out[m.Name] != nil {
			return nil, fmt.Errorf("%s: %q does not name one plugin", f, m.Name)
		}
		out[m.Name] = raw
	}
	return out, nil
}

func syntheticManifests() (map[string][]byte, error) {
	var specs []pluginSpec
	if err := yaml.Unmarshal(syntheticPlugins, &specs); err != nil {
		return nil, err
	}
	out := map[string][]byte{}
	for _, s := range specs {
		ts := s.Tools
		for _, r := range s.Resources {
			ts = append(ts, r.tools(s.Name)...)
		}
		if s.PhoneSync {
			ts = append(ts, phoneTools...)
		}
		if s.PhoneSync || s.Timer {
			ts = append(ts, toolSpec{Name: "tick", Effect: "write", Origins: []string{"timer", "cli"},
				Description: "A round of housekeeping: refreshes what is stale and brings the tiles up to date. The gateway's timer calls it."})
		}
		m := plugins.Manifest{Protocol: 1, Name: s.Name, Version: "1", Description: s.Description, Guide: strings.TrimSpace(s.Guide)}
		for _, t := range ts {
			m.Tools = append(m.Tools, t.tool())
		}
		raw, err := json.Marshal(m)
		if err != nil {
			return nil, err
		}
		out[s.Name] = raw
	}
	return out, nil
}

func (t toolSpec) tool() plugins.Tool {
	props, required := map[string]any{}, []string{}
	for name, spec := range t.Params {
		part := strings.SplitN(spec, "|", 3)
		kind, must := strings.CutSuffix(part[0], "!")
		if must {
			required = append(required, name)
		}
		p := map[string]any{"type": kind, "description": part[1]}
		if len(part) == 3 {
			p["enum"] = strings.Split(part[2], ",")
		}
		if kind == "array" {
			p["items"] = map[string]any{}
		}
		props[name] = p
	}
	sort.Strings(required)
	schema := map[string]any{"type": "object", "additionalProperties": false, "properties": props}
	if len(required) > 0 {
		schema["required"] = required
	}
	return plugins.Tool{Name: t.Name, Description: t.Description, InputSchema: schema, Effect: t.Effect, Origins: t.Origins, Share: t.Share}
}

// tools are the four a kind of thing the owner keeps has.
func (r resourceSpec) tools(plugin string) []toolSpec {
	hand := []string{"agent", "tap", "cli", "device"}
	id := fmt.Sprintf("string!|Its id, as %s_%s_list gives it.", plugin, r.Noun)
	put := map[string]string{
		"id":   "string|The one to change. Left out: a new one.",
		"name": "string|Its name. Needed for a new one.",
	}
	for k, v := range r.Fields {
		put[k] = v
	}
	return []toolSpec{
		{Name: r.Noun + "_list", Effect: "read", Description: "List the owner's " + r.Plural + " with their ids.",
			Params: map[string]string{"q": "string|Only those whose name has these words.", "limit": "integer|How many, at most 200. Default 50.", "archived": "boolean|true: list the ones no longer used too."}},
		{Name: r.Noun + "_get", Effect: "read", Description: "Show one of the owner's " + r.Plural + " in full.",
			Params: map[string]string{"id": id}},
		{Name: r.Noun + "_put", Effect: "write", Origins: hand, Description: "Add one of the owner's " + r.Plural + ", or change one by its id: give only what changes. " + r.Put,
			Params: put},
		{Name: r.Noun + "_remove", Effect: "write", Origins: hand, Description: "Remove one of the owner's " + r.Plural + ". What was recorded with it stays.",
			Params: map[string]string{"id": id}},
	}
}

// phoneTools are what a plugin with a phone app has for that app. The
// agent has no use for them; a build may still send them.
var phoneTools = func() []toolSpec {
	merge := func(name, effect, text string, params map[string]string) toolSpec {
		return toolSpec{Name: name, Effect: effect, Origins: []string{"device", "cli"}, Description: text, Params: params}
	}
	plan := "string!|The merge, as the plan answered it."
	return []toolSpec{
		merge("sync", "write", "Upload a batch of records from the owner's phone and get the changes it has not seen. Records are stored by id; one the store cannot take is refused by itself, with a reason.",
			map[string]string{"device": "string!|The device's name.", "records": "array!|The records, each with its type and id.", "have": "object|The newest change the device has, as {seq}.", "tz": "string|The device's IANA timezone."}),
		merge("merge_state", "read", "Where a merge of this store with another copy stands: none, planned, applied or settled, and what blocks it.", nil),
		merge("merge_export", "read", "A page of this store's records for a merge, in the order they are applied.", map[string]string{"after": "string|The cursor of the page before.", "limit": "integer|Records on a page, at most 2000."}),
		merge("merge_stage", "write", "Take a page of the other copy's records to compare. Nothing in the store changes.", map[string]string{"stage": "string!|The upload these pages belong to.", "page": "integer!|The page's number, from 0.", "records": "array!|The page's records.", "last": "boolean|true: this was the last page."}),
		merge("merge_plan", "read", "Compare the two copies and say what a merge would add, change and leave.", map[string]string{"stage": "string!|The upload to compare with.", "after": "string|The cursor of the page before.", "choices": "object|The owner's choice for each conflict, by id."}),
		merge("merge_apply", "write", "Apply a plan the owner looked at. The store is copied first, so that it can be undone.", map[string]string{"plan": plan, "hash": "string!|The plan's hash, as it was shown."}),
		merge("merge_settle", "write", "Finish an applied merge: the copy made before it is no longer kept.", map[string]string{"plan": plan}),
		merge("merge_undo", "write", "Bring back the store as it was before the last merge, when nothing was added since.", map[string]string{"plan": plan}),
	}
}()

// writePlugins makes an executable for each manifest in dir and returns
// the config entries. The executable is a script that prints the manifest,
// so any build loads it; it does nothing else.
func writePlugins(dir string, manifests map[string][]byte, onDemand bool) ([]any, error) {
	if len(manifests) == 0 {
		return nil, nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(manifests))
	for name := range manifests {
		names = append(names, name)
	}
	sort.Strings(names)
	var entries []any
	for _, name := range names {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path+".json", manifests[name], 0o600); err != nil {
			return nil, err
		}
		script := "#!/bin/sh\n[ \"$2\" = manifest ] || exit 2\nexec cat \"$0.json\"\n"
		if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
			return nil, err
		}
		entry := map[string]any{"name": name, "path": path}
		if onDemand {
			entry["on_demand"] = true
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

// onDemandTools are the tools a capture's Plugin tool stands for.
func onDemandTools(manifests map[string][]byte) ([]ai.Tool, error) {
	var ps []*plugins.Plugin
	for name, raw := range manifests {
		m := &plugins.Manifest{}
		if err := json.Unmarshal(raw, m); err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		ps = append(ps, &plugins.Plugin{Entry: config.PluginEntry{Name: name, OnDemand: true}, Manifest: m})
	}
	sort.Slice(ps, func(i, j int) bool { return ps[i].Name() < ps[j].Name() })
	od, _ := plugins.NewOnDemand(ps)
	var out []ai.Tool
	for _, i := range od.Tools() {
		out = append(out, ai.Tool{Name: i.Name, Description: i.Description, Parameters: i.Parameters})
	}
	return out, nil
}

// onDemand is the capture's Plugin tool, nil when it has none.
func (c *Capture) onDemand() *plugins.OnDemandTool {
	if len(c.OnDemand) == 0 {
		return nil
	}
	infos := make([]plugins.ToolInfo, len(c.OnDemand))
	for i, t := range c.OnDemand {
		infos[i] = plugins.ToolInfo{Name: t.Name, Description: t.Description, Parameters: t.Parameters}
	}
	od, _ := plugins.NewOnDemandFrom(infos)
	return od
}
