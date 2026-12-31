package gateway

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"

	"conduit/internal/activity"
	"conduit/internal/config"
	"conduit/internal/hoststat"
	"conduit/internal/plugins"
	"conduit/internal/tools/approvalgate"
	"conduit/internal/top"
)

// The Plugins view of `conduit top` (docs/top.md, "Plugins"): each entry of
// the config with what it offers, what failed last and what can be done.

type pluginPart struct{ topPart[top.Plugin] }

func (p *pluginPart) fact(name, format string, args ...any) {
	if t := fmt.Sprintf(format, args...); t != "" {
		p.v.Facts = append(p.v.Facts, top.Fact{Name: name, Text: t})
	}
}

func (p *pluginPart) warn(short, text, do string) {
	if p.v.State == hoststat.OK {
		p.v.State, p.v.Detail = hoststat.Warn, short
	}
	p.v.Problems = append(p.v.Problems, top.Problem{State: hoststat.Warn, Text: text, Do: do})
}

func (p *pluginPart) fix(helps bool, id, label, ask string, run func(context.Context) (string, error)) {
	p.fixes = append(p.fixes, topFix{Fix: top.Fix{ID: id, Label: label, Ask: ask, Helps: helps}, run: run})
}

func (g *Gateway) topPlugins() []top.Plugin {
	var out []top.Plugin
	for _, p := range g.readTopPlugins() {
		v := p.v
		v.Fixes = offered(p.fixes)
		g.noteHealth(top.KindPlugin, v.Name, v.State, v.Detail, &v.Health)
		out = append(out, v)
	}
	return out
}

// shownTile is what the detail says of one of the owner's plugin tiles.
type shownTile struct {
	view, page, err, drawn string
}

func (g *Gateway) topPluginTiles() map[string][]shownTile {
	ts := &g.pluginTiles
	ts.mu.Lock()
	defer ts.mu.Unlock()
	out := map[string][]shownTile{}
	for _, t := range ts.tiles {
		st := ts.state[t.id]
		s := shownTile{view: t.view, page: t.page, err: st.err}
		if !st.at.IsZero() {
			s.drawn = st.at.Local().Format("15:04:05")
		}
		out[t.plugin] = append(out[t.plugin], s)
	}
	return out
}

func (g *Gateway) readTopPlugins() []pluginPart {
	runs, tiles, timers := activity.Default().Runs(), g.topPluginTiles(), g.pluginTimerFailures()
	rejected := map[string][]string{}
	if g.tools != nil {
		for _, t := range g.tools.PluginToolRejections() {
			for _, p := range g.pluginList() {
				if strings.HasPrefix(t, p.Name()+"_") {
					rejected[p.Name()] = append(rejected[p.Name()], t)
				}
			}
		}
	}
	var out []pluginPart
	for _, p := range g.pluginList() {
		out = append(out, *g.topPluginOf(p, runs["plugin "+p.Name()], tiles[p.Name()], timers[p.Name()], rejected[p.Name()]))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].v.Name < out[j].v.Name })
	return out
}

func (g *Gateway) topPluginOf(p *plugins.Plugin, runs activity.RunStats, tiles []shownTile, timer string, rejected []string) *pluginPart {
	e, name := p.Entry, p.Name()
	v := &pluginPart{}
	v.v = top.Plugin{Name: name, State: hoststat.OK, Tiles: len(e.Tiles), Running: p.Busy(), Runs: runs}
	if e.Tick != nil {
		v.v.Every = e.Tick.EverySeconds
	}
	if m := p.Manifest; m != nil {
		v.v.Version, v.v.Tools = m.Version, len(m.Tools)
		v.fact("What it is", "%s", m.Description)
	}
	v.fact("Program", "%s", approvalgate.RedactCommand(strings.Join(append([]string{e.Path}, e.CommandArgs()...), " ")))
	v.fact("Time limit", "%d s for one call", e.Timeout())
	if len(e.Env) > 0 {
		names := make([]string, 0, len(e.Env))
		for k := range e.Env {
			names = append(names, k)
		}
		sort.Strings(names)
		v.fact("Env", "%s (names only)", strings.Join(names, ", "))
	}

	switch {
	case e.Disabled:
		v.v.State = "disabled"
	case !p.Loaded():
		v.v.State = "error"
		if p.Err != nil {
			v.v.Detail = p.Err.Error()
		}
		v.v.Problems = append(v.v.Problems, top.Problem{State: hoststat.Crit, Text: "It did not load: " + orText(v.v.Detail, "no reason known"), Do: loadAdvice(name, v.v.Detail)})
		v.fix(true, "reload", "Load the plugins again", "", g.reloadPluginsFix)
	default:
		g.loadedPlugin(p, v, tiles, timer, rejected)
	}
	g.offerPluginSwitch(v, name, e.Disabled)
	return v
}

func (g *Gateway) loadedPlugin(p *plugins.Plugin, v *pluginPart, tiles []shownTile, timer string, rejected []string) {
	e, name := p.Entry, p.Name()
	var read, write []string
	for _, t := range p.EnabledTools() {
		if t.Effect == "read" {
			read = append(read, t.Name)
		} else {
			write = append(write, t.Name)
		}
	}
	v.fact("Reads", "%s", strings.Join(read, ", "))
	v.fact("Changes", "%s", strings.Join(write, ", "))
	bad := false
	var shown []string
	for _, t := range tiles {
		s := t.view
		if t.drawn != "" {
			s += " (drawn " + t.drawn + ")"
		}
		if t.err != "" {
			bad = true
			v.warn("a tile shows an error", "Tile "+t.view+": "+t.err, "")
		}
		shown = append(shown, s)
	}
	if len(shown) > 0 {
		v.fact("Tiles", "%s", strings.Join(shown, ", "))
	}
	v.fact("Page", "%s", e.Page)
	if e.Tick != nil {
		v.fact("Timer", "%s every %d s", e.Tick.Tool, e.Tick.EverySeconds)
		if timer != "" {
			v.warn("its timer fails", "The timer's call of "+e.Tick.Tool+" fails: "+timer, "It is tried again at the next round.")
		}
	}
	var http []string
	if e.Ingest != nil {
		http = append(http, "ingest "+e.Ingest.Tool)
	}
	if e.Query != nil {
		http = append(http, "query "+e.Query.Tool)
	}
	http = append(http, e.DeviceTools...)
	v.fact("Devices", "%s", strings.Join(http, ", "))
	if m := e.MemberMode(); m != config.PluginMembersOff {
		v.fact("Members", "%s", m)
	}
	v.fact("Own data", "%s", p.PrivateDir())
	v.fact("Is given", "%s", strings.Join(e.Reads, ", "))
	for _, n := range p.UnreadNeeds() {
		v.fact("Not given", "%s: add it to the entry's reads to allow it", n)
	}
	for _, t := range rejected {
		v.warn("a tool was refused", "The tool "+t+" was refused: another tool has the name.", "Rename it in the plugin.")
	}
	if f, ok := p.LastFailure(); ok {
		v.fact("Last failure", "%s, %s: %s", f.At.Local().Format("Jan 2 15:04:05"), f.What, f.Err)
	}

	if len(tiles) > 0 && g.surface != nil {
		v.fix(bad, "redraw", "Draw its tiles again", "", func(ctx context.Context) (string, error) {
			r := g.redrawPluginTiles(ctx, pluginRedrawScope{plugin: name})
			if why := g.firstTileError(name); why != "" {
				return "", errors.New(why)
			}
			return fmt.Sprintf("%d drawn.", r.Drawn+r.Fresh), nil
		})
	}
	if e.Tick != nil {
		tool := e.Tick.Tool
		v.fix(timer != "", "tick", "Run its timer now", "", func(ctx context.Context) (string, error) {
			if !g.pluginTimerRound(ctx, p, tool) {
				return "", errors.New("the plugin is at work now; try again in a moment")
			}
			if why := g.pluginTimerFailures()[name]; why != "" {
				return "", errors.New(why)
			}
			return tool + " ran.", nil
		})
	}
	v.fix(false, "reload", "Load the plugins again", "", g.reloadPluginsFix)
}

func (g *Gateway) firstTileError(plugin string) string {
	for _, t := range g.topPluginTiles()[plugin] {
		if t.err != "" {
			return t.view + ": " + t.err
		}
	}
	return ""
}

func loadAdvice(name, why string) string {
	has := func(s string) bool { return strings.Contains(why, s) }
	switch {
	case has("no such file"):
		return "Is the program built and at that path? Then load the plugins again."
	case has("written by group"):
		return "`chmod go-w` on the program, then load the plugins again."
	case has("permission denied"):
		return "The program must be executable for the gateway's user."
	case has("protocol"):
		return "Build the plugin again with a version that fits this gateway."
	}
	return "`conduit plugins describe " + name + "` runs the same check in a shell."
}

// plainConfigError is one line for a screen about a config file that is not
// the approved one; the whole text is for a shell.
func plainConfigError(err error) error {
	var refused *pluginReloadRefused
	if errors.As(err, &refused) {
		return errors.New(firstLine(err.Error()) + " Look at it with `conduit config lint` and approve it with `conduit config accept`; nothing was changed.")
	}
	return err
}

func (g *Gateway) reloadPluginsFix(ctx context.Context) (string, error) {
	r, err := g.ReloadPlugins(ctx)
	if err != nil {
		return "", plainConfigError(err)
	}
	if len(r.Failed) > 0 {
		var f []string
		for _, x := range r.Failed {
			f = append(f, x.Plugin+": "+x.Error)
		}
		return "", fmt.Errorf("%d loaded, %d not: %s", len(r.Loaded), len(r.Failed), strings.Join(f, "; "))
	}
	return fmt.Sprintf("%d loaded, %d tools.", len(r.Loaded), r.Tools), nil
}

// offerPluginSwitch offers to switch the entry off or on.
func (g *Gateway) offerPluginSwitch(v *pluginPart, name string, off bool) {
	id, label := "disable", "Switch it off"
	ask := "Its tools, tiles and timer stop until you switch it on again. This writes the config file."
	if off {
		id, label, ask = "enable", "Switch it on", "This writes the config file and starts the plugin."
	}
	v.fix(false, id, label, ask, func(ctx context.Context) (string, error) {
		if err := g.setPluginDisabled(ctx, name, !off); err != nil {
			return "", err
		}
		r, err := g.ReloadPlugins(ctx)
		if err != nil {
			return "", fmt.Errorf("the config is written, but the plugins were not loaded again: %w", err)
		}
		for _, f := range r.Failed {
			if f.Plugin == name {
				return "", errors.New("it is on, and did not load: " + f.Error)
			}
		}
		if off {
			return "It is on.", nil
		}
		return "It is off.", nil
	})
}

// setPluginDisabled writes one switch of the approved config file and
// approves the result: the owner asked for exactly this change.
func (g *Gateway) setPluginDisabled(ctx context.Context, name string, off bool) error {
	if _, err := g.approvedConfigForReload(ctx); err != nil {
		return plainConfigError(err)
	}
	g.reload.mu.Lock()
	defer g.reload.mu.Unlock()
	path := g.reload.path
	old, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read config: %w", err)
	}
	// Once more with the lock held: nothing unapproved may slip in with it.
	if _, err := config.VerifyApproved(path, approvedStateDir(g.currentConfig().DataDir)); err != nil {
		return err
	}
	doc, err := config.ParseDocument(old)
	if err != nil {
		return err
	}
	if _, _, err := doc.Set([]string{"plugins", "entries", name, "disabled"}, off, !off); err != nil {
		return err
	}
	data := doc.Bytes()
	if _, err := config.Parse(data); err != nil {
		return err
	}
	if _, err := config.ReplaceFile(path, data, old); err != nil {
		return err
	}
	g.recordApprovedConfig(path, data)
	return nil
}
