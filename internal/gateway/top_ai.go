package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"conduit/internal/ai"
	"conduit/internal/approval"
	"conduit/internal/config"
	toolstypes "conduit/internal/tools/types"
	"conduit/internal/top"
)

// The model providers and aliases in `conduit top` (docs/top.md, "Providers
// and aliases"). A change takes the way of the config editor
// (config_editor.go): validated like a start, a runtime key saved in the
// database and the rest in the config file, applied live where it can be.
// The person at the screen is the owner, so there is no approval. A
// credential is never shown and only taken as a ${VAR} reference.

var (
	errTopAIGone    = errors.New("it is not there any more")
	errTopAIChanged = errors.New("it has changed since you opened it; open it again")
)

// aiNameRe is what a new provider or alias may be called: both are looked
// up in lower case, and a slash ends a provider's name.
var aiNameRe = regexp.MustCompile(`^[a-z][a-z0-9._-]{0,63}$`)

var aiProviderTypes = []string{"openai", "anthropic", "ollama", "claude-code"}

// aiField is a config key of a provider in the form.
type aiField struct {
	key, label, hint string
	number           bool
}

var aiProviderFields = []aiField{
	{"base_url", "Address", "the server's API, such as http://127.0.0.1:8000/v1; empty = the type's own", false},
	{"api_key", "API key", "a reference such as ${MY_API_KEY}; the key itself belongs in the environment or the secrets file", false},
	{"model", "Model", "what is asked for when nobody names a model", false},
	{"fallback_model", "Fallback", "a model to use when the quota is spent or the sign-in fails; empty = the built-in choice", false},
	{"context_window", "Context", "tokens; empty = known from the model's name", true},
	{"max_concurrent", "At a time", "how many calls may run at once; empty = no limit", true},
	{"timeout_seconds", "Timeout", "seconds for one call; empty = 300", true},
}

const (
	aiYes = "yes"
	aiNo  = "no"
)

// aiParsed is the config as last read here. A screen asks every few seconds,
// and each parse logs the config's warnings anew.
type aiParsed struct {
	file []byte
	rev  int64 // of the runtime settings laid over it
	doc  *config.Document
	cfg  *config.Config
}

// aiConfigs is the config as the next start would load it: its text and
// what it parses to. Both are only read. editMu is held.
func (g *Gateway) aiConfigs(ctx context.Context) (*config.Document, *config.Config, error) {
	file, err := g.readConfigFile()
	if err != nil {
		return nil, nil, err
	}
	var rev int64
	if st := g.settingsStore(); st != nil {
		rev = st.Rev(ctx)
	}
	if c := &g.topSvc.aiSeen; c.doc != nil && c.rev == rev && bytes.Equal(c.file, file) {
		return c.doc, c.cfg, nil
	}
	data, err := g.effectiveFile(ctx)
	if err != nil {
		return nil, nil, err
	}
	doc, err := config.ParseDocument(data)
	if err != nil {
		return nil, nil, fmt.Errorf("the config file does not parse: %w", err)
	}
	cfg, err := config.Parse(data)
	if err != nil {
		return nil, nil, fmt.Errorf("the config file does not load: %w", err)
	}
	g.topSvc.aiSeen = aiParsed{file, rev, doc, cfg}
	return doc, cfg, nil
}

func aiRaw(doc *config.Document, name string) map[string]interface{} {
	v, _, _, _ := doc.Lookup([]string{"ai", "providers", name})
	m, _ := v.(map[string]interface{})
	return m
}

// aiText is a raw config value as the form shows it, a secret hidden.
func aiText(key string, v interface{}) string {
	switch v := v.(type) {
	case string:
		if config.IsEnvPlaceholder(v) {
			return v
		}
		red, err := config.Redacted(map[string]interface{}{key: v})
		if err != nil {
			return config.RedactedValue
		}
		s, _ := red.(map[string]interface{})[key].(string)
		return s
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	}
	return ""
}

func aiRev(parts ...interface{}) string {
	b, _ := json.Marshal(parts)
	return fileRev(b)
}

func (g *Gateway) aiProviderEntry(raw map[string]interface{}, p config.ProviderConfig, cfg, running *config.Config) top.AIEntry {
	e := top.AIEntry{Kind: top.AIProvider, Name: p.Name, Type: p.Type, Model: p.Model, Limit: p.MaxConcurrent,
		Address: aiText("base_url", raw["base_url"]), Default: cfg.AI.DefaultProvider == p.Name, Off: !p.IsRoutable()}
	key, _ := raw["api_key"].(string)
	switch {
	case config.IsEnvPlaceholder(key):
		e.Key = key
		if p.APIKey == "" {
			e.Problem = strings.Trim(key, "${}") + " is not set in the gateway's environment"
		}
	case key != "":
		e.Key = "in the file"
	case p.Auth != nil:
		e.Key = "sign-in"
	}
	rp := findProvider(running.AI.Providers, p.Name)
	e.Pending = rp == nil || !reflect.DeepEqual(*rp, p) || e.Default != (running.AI.DefaultProvider == p.Name)
	e.Rev = aiRev(raw, e.Default)
	return e
}

func (g *Gateway) aiAliasEntry(name, model string, cfg, running *config.Config) top.AIEntry {
	e := top.AIEntry{Kind: top.AIAlias, Name: name, Model: model, Rev: aiRev(model)}
	e.BuiltIn = len(cfg.AI.ModelAliases) == 0
	e.Pending = running.AI.EffectiveModelAliases()[name] != model
	p := cfg.AI.ProviderForModel(model)
	switch {
	case config.DefaultModelAliases()[name] == model && (p == nil || !p.IsRoutable()):
		e.Off = true // Conduit's own, for a provider that is not set up
	case p == nil:
		e.Problem = "no provider takes this model; name one, as in provider/model"
	case !p.IsRoutable():
		e.Problem = "provider " + p.Name + " is switched off"
	}
	if p != nil {
		e.Type = p.Name
	}
	return e
}

// aiEntries lists everything, without the forms.
func (g *Gateway) aiEntries(doc *config.Document, cfg *config.Config) []top.AIEntry {
	running := g.currentConfig()
	var out []top.AIEntry
	for _, p := range cfg.AI.Providers {
		out = append(out, g.aiProviderEntry(aiRaw(doc, p.Name), p, cfg, running))
	}
	for _, p := range running.AI.Providers {
		if findProvider(cfg.AI.Providers, p.Name) == nil {
			out = append(out, top.AIEntry{Kind: top.AIProvider, Name: p.Name, Type: p.Type, Model: p.Model, Pending: true, Off: true,
				Note: "removed; works until the restart"})
		}
	}
	aliases := cfg.AI.EffectiveModelAliases()
	names := make([]string, 0, len(aliases))
	for n := range aliases {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		out = append(out, g.aiAliasEntry(n, aliases[n], cfg, running))
	}
	return out
}

func (g *Gateway) aiForm(e *top.AIEntry, raw map[string]interface{}, cfg *config.Config, fresh bool) {
	if e.Kind == top.AIAlias {
		var models []string
		for _, p := range cfg.AI.Providers {
			if p.IsRoutable() && p.Model != "" {
				models = append(models, p.Name+"/"+p.Model)
			}
		}
		sort.Strings(models)
		e.Fields = []top.AIField{
			{Key: "name", Label: "Alias", Value: e.Name, Fixed: !fresh, Hint: "a short name in small letters, as in /model fast"},
			{Key: "model", Label: "Stands for", Value: e.Model, Choices: models, Hint: "provider/model; Ctrl+N goes through the providers' own models"},
		}
		return
	}
	e.Fields = []top.AIField{
		{Key: "name", Label: "Name", Value: e.Name, Fixed: !fresh, Hint: "small letters; model names start with it, as in name/model"},
		{Key: "type", Label: "Type", Value: e.Type, Choices: aiProviderTypes, Only: true, Fixed: !fresh,
			Hint: "← → choose. openai also fits any server that speaks OpenAI's API, such as oMLX"},
	}
	for _, f := range aiProviderFields {
		v := top.AIField{Key: f.key, Label: f.label, Hint: f.hint, Value: aiText(f.key, raw[f.key])}
		if f.key == "api_key" && strings.Contains(v.Value, config.RedactedValue) {
			v.Hint = "a key stands in the file itself and is not shown; type a reference such as ${MY_API_KEY} to replace it"
		}
		e.Fields = append(e.Fields, v)
	}
	in, def := aiYes, aiNo
	if e.Off {
		in = aiNo
	}
	if e.Default {
		def = aiYes
	}
	e.Fields = append(e.Fields,
		top.AIField{Key: "routable", Label: "In use", Value: in, Choices: []string{aiYes, aiNo}, Only: true, Hint: "← → choose. With no it stays configured and gets no calls"},
		top.AIField{Key: "default", Label: "Default", Value: def, Choices: []string{aiYes, aiNo}, Only: true, Fixed: e.Default && !fresh,
			Hint: "← → choose. The default takes what names no other provider"})
}

func (g *Gateway) aiEntry(doc *config.Document, cfg *config.Config, kind, name string) (top.AIEntry, error) {
	running := g.currentConfig()
	switch kind {
	case top.AIProvider:
		if p := findProvider(cfg.AI.Providers, name); p != nil {
			raw := aiRaw(doc, name)
			e := g.aiProviderEntry(raw, *p, cfg, running)
			g.aiForm(&e, raw, cfg, false)
			return e, nil
		}
	case top.AIAlias:
		if model, ok := cfg.AI.EffectiveModelAliases()[name]; ok {
			e := g.aiAliasEntry(name, model, cfg, running)
			g.aiForm(&e, nil, cfg, false)
			return e, nil
		}
	default:
		return top.AIEntry{}, errors.New("unknown kind")
	}
	return top.AIEntry{}, errTopAIGone
}

// aiValue turns what was typed into the config value; nil = no value.
func aiValue(f aiField, text string) (interface{}, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, nil
	}
	if f.key == "base_url" && !strings.Contains(text, "${") {
		if u, err := url.Parse(text); err != nil || u.Host == "" || u.Scheme != "http" && u.Scheme != "https" {
			return nil, errors.New("address: it starts with http:// or https:// and names a server")
		}
	}
	if f.key == "api_key" && !config.IsEnvPlaceholder(text) {
		return nil, errors.New("API key: only a reference such as ${MY_API_KEY} can stand here; the key itself goes into the environment or the secrets file")
	}
	if !f.number {
		return text, nil
	}
	n, err := strconv.Atoi(strings.NewReplacer(",", "", "_", "").Replace(text))
	if err != nil || n < 0 {
		return nil, fmt.Errorf("%s: %q is not a whole number", strings.ToLower(f.label), text)
	}
	return n, nil
}

func aiBool(label, v string) (bool, error) {
	switch v {
	case aiYes:
		return true, nil
	case aiNo:
		return false, nil
	}
	return false, fmt.Errorf("%s: say yes or no", label)
}

// aiOps are the config assignments a save stands for.
func aiOps(req top.AIRequest, cur top.AIEntry, cfg *config.Config) ([]config.PatchOp, error) {
	name := req.Name
	if req.New {
		name = strings.TrimSpace(req.Values["name"])
		if !aiNameRe.MatchString(name) {
			return nil, errors.New("name: small letters, digits, dot, dash and underscore, a letter first")
		}
	}
	if req.Kind == top.AIAlias {
		if _, there := cfg.AI.EffectiveModelAliases()[name]; there && req.New {
			return nil, fmt.Errorf("there is an alias %s already", name)
		}
		model, given := req.Values["model"]
		if !given && !req.New {
			return nil, nil
		}
		if model = strings.TrimSpace(model); model == "" {
			return nil, errors.New("say what the alias stands for")
		}
		set := func(n, m string) config.PatchOp {
			return config.PatchOp{Path: []string{"ai", "model_aliases", n}, Value: m}
		}
		ops := []config.PatchOp{set(name, model)}
		if len(cfg.AI.ModelAliases) == 0 {
			// The first alias of the config's own takes the place of all
			// of Conduit's: write those down too, so that none is lost.
			own := config.DefaultModelAliases()
			names := make([]string, 0, len(own))
			for n := range own {
				if n != name {
					names = append(names, n)
				}
			}
			sort.Strings(names)
			for _, n := range names {
				ops = append(ops, set(n, own[n]))
			}
		}
		return ops, nil
	}

	at := func(key string) []string { return []string{"ai", "providers", name, key} }
	var ops []config.PatchOp
	entry := map[string]interface{}{"name": name}
	if req.New {
		if findProvider(cfg.AI.Providers, name) != nil {
			return nil, fmt.Errorf("there is a provider %s already", name)
		}
		typ := req.Values["type"]
		known := false
		for _, t := range aiProviderTypes {
			known = known || t == typ
		}
		if !known {
			return nil, errors.New("type: choose one of the list")
		}
		if strings.TrimSpace(req.Values["model"]) == "" {
			return nil, errors.New("model: name the model that is asked for when nobody names one")
		}
		entry["type"] = typ
	}
	for _, f := range aiProviderFields {
		text, given := req.Values[f.key]
		if !given {
			continue
		}
		v, err := aiValue(f, text)
		if err != nil {
			return nil, err
		}
		switch {
		case req.New && v != nil:
			entry[f.key] = v
		case !req.New:
			ops = append(ops, config.PatchOp{Path: at(f.key), Value: v, Delete: v == nil})
		}
	}
	if text, given := req.Values["routable"]; given {
		on, err := aiBool("in use", text)
		if err != nil {
			return nil, err
		}
		switch {
		case req.New && !on:
			entry["routable"] = false
		case !req.New && on == cur.Off:
			ops = append(ops, config.PatchOp{Path: at("routable"), Value: on})
		}
	}
	if req.New {
		ops = append(ops, config.PatchOp{Path: []string{"ai", "providers", name}, Value: entry, Append: true})
	}
	if text, given := req.Values["default"]; given {
		on, err := aiBool("default", text)
		if err != nil {
			return nil, err
		}
		if !on && cur.Default {
			return nil, errors.New("default: make another provider the default instead")
		}
		if on && !cur.Default {
			ops = append(ops, config.PatchOp{Path: []string{"ai", "default_provider"}, Value: name})
		}
	}
	return ops, nil
}

// TopAI does one thing about the providers and aliases. by says who asked.
func (g *Gateway) TopAI(req top.AIRequest, by string) ([]top.AIEntry, error) {
	ctx, cancel := context.WithTimeout(context.Background(), topAITimeout)
	defer cancel()
	g.topSvc.editMu.Lock()
	defer g.topSvc.editMu.Unlock()
	doc, cfg, err := g.aiConfigs(ctx)
	if err != nil {
		return nil, err
	}
	if req.Action == top.EditList {
		return g.aiEntries(doc, cfg), nil
	}
	if req.Kind != top.AIProvider && req.Kind != top.AIAlias {
		return nil, errors.New("unknown kind")
	}
	if req.Action == top.EditNew {
		e := top.AIEntry{Kind: req.Kind}
		if e.Kind == top.AIProvider {
			e.Type = aiProviderTypes[0]
			e.Note = "The gateway takes a new provider in at its next restart."
		}
		g.aiForm(&e, nil, cfg, true)
		return []top.AIEntry{e}, nil
	}
	var cur top.AIEntry
	if !req.New {
		if cur, err = g.aiEntry(doc, cfg, req.Kind, req.Name); err != nil {
			return nil, err
		}
	}
	var ops []config.PatchOp
	switch req.Action {
	case top.EditGet:
		return []top.AIEntry{cur}, nil
	case top.EditSave:
		if !req.New && cur.Rev != req.Rev {
			return nil, errTopAIChanged
		}
		if ops, err = aiOps(req, cur, cfg); err != nil {
			return nil, err
		}
	case top.EditRemove:
		switch {
		case cur.Rev != req.Rev:
			return nil, errTopAIChanged
		case cur.BuiltIn:
			return nil, errors.New("this alias is built into Conduit; change what it stands for instead")
		case cur.Default:
			return nil, errors.New("it is the default provider; make another one the default first")
		}
		path := []string{"ai", "model_aliases", req.Name}
		if req.Kind == top.AIProvider {
			path[1] = "providers"
		}
		ops = []config.PatchOp{{Path: path, Delete: true}}
	default:
		return nil, errors.New("unknown action")
	}
	name := req.Name
	if req.New {
		name = strings.TrimSpace(req.Values["name"])
	}

	ctx = withOwnerSettings(approval.WithInteractiveOrigin(ctx, approval.Origin{Source: "conduit-top"}))
	// A provider that cannot be built would keep the gateway from starting:
	// try it before anything is saved, also when it waits for a restart.
	if req.Kind == top.AIProvider && req.Action == top.EditSave {
		g.reload.mu.Lock()
		plan, err := g.planConfigOps(ctx, ops)
		g.reload.mu.Unlock()
		if err != nil {
			return nil, err
		}
		if plan.candidate != nil {
			if err := ai.CheckProvider(plan.candidate.AI, name); err != nil {
				return nil, err
			}
		}
	}
	res, err := g.applyConfigOps(ctx, ops)
	if err != nil {
		return nil, err
	}
	g.logger.Info("AI config changed from conduit top", "component", "top", "action", req.Action, "kind", req.Kind, "name", name,
		"keys", len(res.Changes), "by", by)
	if doc, cfg, err = g.aiConfigs(ctx); err != nil {
		return nil, err
	}
	note := aiNote(res)
	if req.Action == top.EditRemove {
		back := top.AIEntry{Kind: req.Kind, Name: name, Note: note}
		switch {
		case req.Kind == top.AIProvider:
			back.Note = "It works until the restart (conduit restart)."
		case len(cfg.AI.ModelAliases) == 0:
			back.Note = "It was the last one, so Conduit's own aliases are back."
		default:
			back.Note = "It is gone at once."
		}
		return []top.AIEntry{back}, nil
	}
	e, err := g.aiEntry(doc, cfg, req.Kind, name)
	e.Note = note
	return []top.AIEntry{e}, err
}

// aiNote says when the changes count.
func aiNote(res *toolstypes.ConfigUpdateResult) string {
	wait := res.RestartKeys()
	switch {
	case len(res.Changes) == 0:
		return "Nothing was different."
	case len(wait) == 0:
		return "In use from now on."
	case len(wait) == len(res.Changes):
		return "In use after a restart (conduit restart)."
	}
	return "In use from now on, except " + strings.Join(wait, ", ") + ": after a restart (conduit restart)."
}

func (g *Gateway) answerTopAI(req top.AIRequest, by string) (int, any) {
	es, err := g.TopAI(req, by)
	switch {
	case errors.Is(err, errTopAIGone), errors.Is(err, errTopAIChanged):
		return http.StatusConflict, topRefusal{err.Error(), "changed"}
	case errors.Is(err, os.ErrPermission):
		return http.StatusBadRequest, topRefusal{"the config file is read-only here", "refused"}
	case err != nil:
		return http.StatusBadRequest, topRefusal{err.Error(), "refused"}
	}
	return http.StatusOK, es
}
