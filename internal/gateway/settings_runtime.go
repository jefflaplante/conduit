package gateway

import (
	"context"
	"fmt"
	"os"
	"slices"
	"sync"
	"time"

	"conduit/internal/approval"
	"conduit/internal/settings"
)

// Runtime settings (internal/settings): config keys that do not need a
// restart live as sealed rows in gateway.db and overlay config.json; for a
// registered key the database wins.
//
//   - The server lays the rows over the file before it builds the gateway
//     (cmd/gateway), so the startup config already holds them.
//   - A config update (update_config, the config editor, an owner client)
//     writes a runtime key to the table instead of the file and applies it
//     live where the gateway can (config_reload.go).
//   - `conduit settings set` writes the table from the host; the watcher
//     here notices the new revision and applies it the same way.
//
// Who may write: the agent's update_config only the agent tier, and only
// after the owner's approval as before; the owner tier (the tool policy
// table) only a context marked by withOwnerSettings, which the in-process
// config editor and owner clients' frames set, never a model turn.

type ownerSettingsKey struct{}

// withOwnerSettings marks ctx as an owner's own change (not a model's), so
// owner-tier runtime settings may be written.
func withOwnerSettings(ctx context.Context) context.Context {
	return context.WithValue(ctx, ownerSettingsKey{}, true)
}

func ownerSettings(ctx context.Context) bool {
	v, _ := ctx.Value(ownerSettingsKey{}).(bool)
	return v
}

// settingsWatchEvery is how often the watcher looks for a revision written
// by another process.
const settingsWatchEvery = 2 * time.Second

// settingsStore returns the store over gateway.db, nil without a session
// store (tests, embedded use).
func (g *Gateway) settingsStore() *settings.Store {
	if g.sessions == nil || g.sessions.DB() == nil {
		return nil
	}
	var key []byte
	if g.auth != nil && g.auth.AuthStorage != nil {
		key = g.auth.AuthStorage.DeriveKey(settings.SealPurpose)
	}
	return settings.NewStore(g.sessions.DB(), key)
}

// settingsUsable reports whether runtime keys can be saved as rows: a
// database, its tables and a seal key. Otherwise they go to the config
// file as before.
func (g *Gateway) settingsUsable() bool {
	if g.sessions == nil || g.sessions.DB() == nil || g.auth == nil || g.auth.AuthStorage == nil {
		return false
	}
	if len(g.auth.AuthStorage.DeriveKey(settings.SealPurpose)) == 0 {
		return false
	}
	return settings.HasSchema(context.Background(), g.sessions.DB())
}

// effectiveConfig lays the stored settings over file.
func (g *Gateway) effectiveConfig(ctx context.Context, file []byte) (*settings.Result, error) {
	st := g.settingsStore()
	if st == nil {
		return nil, fmt.Errorf("no settings store")
	}
	rows, err := st.List(ctx)
	if err != nil {
		return nil, err
	}
	return settings.Overlay(file, rows)
}

// saveSettings writes changes, attributed to the turn or person in ctx.
func (g *Gateway) saveSettings(ctx context.Context, changes []settings.Change) (int64, error) {
	st := g.settingsStore()
	if st == nil {
		return 0, fmt.Errorf("no settings store")
	}
	who := settings.Actor{By: "agent"}
	if ownerSettings(ctx) {
		who.By = "owner"
	}
	if o, ok := approval.OriginFrom(ctx); ok {
		who.Source = o.Source
	}
	return st.Apply(ctx, changes, who)
}

// settingsBelow is the removal of every stored setting under path.
func (g *Gateway) settingsBelow(ctx context.Context, path []string) []settings.Change {
	st := g.settingsStore()
	if st == nil {
		return nil
	}
	rows, err := st.List(ctx)
	if err != nil {
		return nil
	}
	var out []settings.Change
	for _, r := range rows {
		if len(r.Path) > len(path) && slices.Equal(r.Path[:len(path)], path) {
			out = append(out, settings.Change{Path: r.Path, Unset: true})
		}
	}
	return out
}

// noteSettings records that the running config holds the settings as of
// rev, so the watcher does not apply them again. Caller holds g.reload.mu.
func (g *Gateway) noteSettings(ctx context.Context, rev int64) {
	g.reload.settingsRev = rev
	g.reload.settingsRows = g.settingsFingerprint(ctx)
}

// settingsFingerprint maps each valid row's key to its content.
func (g *Gateway) settingsFingerprint(ctx context.Context) map[string]string {
	st := g.settingsStore()
	if st == nil {
		return nil
	}
	rows, err := st.List(ctx)
	if err != nil {
		return nil
	}
	return rowFingerprint(rows)
}

func rowFingerprint(rows []settings.Row) map[string]string {
	out := map[string]string{}
	for _, r := range rows {
		if !r.Valid {
			continue
		}
		v := "set:" + r.Raw
		if r.Deleted {
			v = "deleted"
		}
		out[settings.FormatKey(r.Path)] = v
	}
	return out
}

// startSettingsWatch applies settings written by another process (the
// host's `conduit settings`) to the running gateway.
func (g *Gateway) startSettingsWatch(ctx context.Context) {
	st := g.settingsStore()
	if st == nil {
		return
	}
	g.reload.mu.Lock()
	g.noteSettings(ctx, st.Rev(ctx))
	g.reload.mu.Unlock()

	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Add(1)
	g.settingsWatch = func() { cancel(); wg.Wait() }
	go func() {
		defer wg.Done()
		t := time.NewTicker(settingsWatchEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				g.syncSettings(ctx)
			}
		}
	}()
}

// syncSettings applies the stored settings when their revision moved past
// the one the running config was built from. It returns the keys applied
// live.
func (g *Gateway) syncSettings(ctx context.Context) []string {
	st := g.settingsStore()
	if st == nil {
		return nil
	}
	g.reload.mu.Lock()
	defer g.reload.mu.Unlock()
	rev := st.Rev(ctx)
	if rev == g.reload.settingsRev || g.reload.path == "" {
		return nil
	}
	file, err := os.ReadFile(g.reload.path)
	if err != nil {
		g.log().Warn("runtime settings: cannot read the config file", "component", "settings", "error", err)
		return nil
	}
	rows, err := st.List(ctx)
	if err != nil {
		g.log().Warn("runtime settings: cannot read the settings", "component", "settings", "error", err)
		return nil
	}
	eff, err := settings.Overlay(file, rows)
	if err != nil {
		g.log().Warn("runtime settings: not applied, the config file does not load", "component", "settings", "error", err)
		return nil
	}
	for _, sk := range eff.Skipped {
		g.log().Warn("runtime setting ignored", "component", "settings", "key", sk.Row.Key(), "reason", sk.Reason)
	}

	// Which keys changed since the running config was built.
	now := rowFingerprint(eff.Applied)
	changed := map[string][]string{}
	for _, r := range eff.Applied {
		if k := r.Key(); g.reload.settingsRows[k] != now[k] {
			changed[k] = r.Path
		}
	}
	for k := range g.reload.settingsRows {
		if _, ok := now[k]; !ok {
			changed[k] = settings.ParseKey(k) // unset: the file's value again
		}
	}
	running := g.currentConfig()
	var live liveKind
	var liveKeys, restartKeys []string
	for k, path := range changed {
		if g.classifyLive(path, running, eff.Config, &live) {
			liveKeys = append(liveKeys, k)
		} else {
			restartKeys = append(restartKeys, k)
		}
	}
	prep, err := g.prepareLive(live, eff.Config)
	if err != nil {
		g.log().Warn("runtime settings: not applied", "component", "settings", "error", err)
		return nil
	}
	prep.commit(g)
	g.reload.settingsRev = rev
	g.reload.settingsRows = now
	g.log().Info("runtime settings applied", "component", "settings",
		"rev", rev, "live_keys", liveKeys, "restart_keys", restartKeys)
	return liveKeys
}

// settingsShadowedNow is settingsShadowed for the file on disk.
func (g *Gateway) settingsShadowedNow(ctx context.Context) []string {
	if !g.settingsUsable() {
		return nil
	}
	data, err := g.readConfigFile()
	if err != nil {
		return nil
	}
	return g.settingsShadowed(ctx, data)
}

// settingsShadowed lists runtime settings whose key the config file also
// sets to another value (the file's value has no effect).
func (g *Gateway) settingsShadowed(ctx context.Context, file []byte) []string {
	eff, err := g.effectiveConfig(ctx, file)
	if err != nil {
		return nil
	}
	var out []string
	for _, r := range eff.Shadowed {
		out = append(out, r.Key())
	}
	return out
}
