package gateway

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"conduit/internal/approval"
	"conduit/internal/config"
	"conduit/internal/configui"
	"conduit/internal/settings"
	toolstypes "conduit/internal/tools/types"
)

// The TUI config editor's backend (internal/configui). The owner, at the
// in-process TUI, edits a form; the edit goes through the same plan and
// apply as the Gateway tool's update_config (config_reload.go): applied to
// the raw config document, validated by config.Parse, live keys swapped
// in, the file recorded as the approved config. The editor's review screen
// is the owner's approval, so no approval ticket is raised.
//
// Runtime settings (internal/settings) are saved in gateway.db, not the
// file, and the editor may change the owner tier too (the tool policy
// class table): it is the owner's own screen.
//
// The other keys update_config refuses (the rest of tool_policy, home
// safety, thread deletion, backup target, retention, the list row action
// limits under surface.list) stay refused here:
// the editor shows them locked. They change only in the config file, by hand or with
// `conduit config edit`, which the agent's shell cannot run.

type configEditorBackend struct{ g *Gateway }

// ConfigEditor returns the config editor backend of the running gateway.
func (g *Gateway) ConfigEditor() configui.Backend { return configEditorBackend{g: g} }

func (b configEditorBackend) Snapshot(ctx context.Context) (*configui.Snapshot, error) {
	// The file with the runtime settings over it: what a restart loads.
	data, err := b.g.effectiveFile(ctx)
	if err != nil {
		return nil, err
	}
	b.g.reload.mu.Lock()
	path := b.g.reload.path
	b.g.reload.mu.Unlock()
	running := b.g.currentConfig()
	// What the file loads as, so pending restart-only changes show too.
	cfg, perr := config.Parse(data)
	if perr != nil {
		cfg = running
	}
	s, err := configui.NewSnapshot(path, data, cfg)
	if err != nil {
		return nil, err
	}
	s.Source = "running gateway"
	inDB := b.g.settingsUsable()
	fileLock := ""
	if !configFileWritable(path) {
		fileLock = "The config file is read-only here, so this key cannot be saved. Runtime settings (marked live) are kept in the gateway database and stay editable."
		s.Notice = "The config file is read-only: only runtime settings can be changed."
	}
	s.Locked = func(p []string) string {
		if _, runtime := settings.Classify(p); runtime && inDB {
			// Saved in the database. The editor is the owner's own, so
			// the owner tier (the tool policy table) is open here.
			return ""
		}
		if why := configEditorLock(p); why != "" {
			return why
		}
		return fileLock
	}
	s.Live = func(p []string) bool {
		if len(p) > 0 && p[0] == "tool_policy" {
			_, runtime := settings.Classify(p)
			return runtime && inDB && b.g.policyEng != nil
		}
		return liveHint(p, running)
	}
	if shadowed := b.g.settingsShadowedNow(ctx); len(shadowed) > 0 && s.Notice == "" {
		s.Notice = fmt.Sprintf("%d runtime %s in the database override a different value in the config file (see `conduit settings list`).",
			len(shadowed), map[bool]string{true: "setting", false: "settings"}[len(shadowed) == 1])
	}
	if perr != nil {
		s.Notice = "The config file no longer loads (" + perr.Error() + "); values shown are the running gateway's."
	}
	return s, nil
}

func (b configEditorBackend) Plan(ctx context.Context, patch map[string]interface{}) (*configui.Result, error) {
	res, err := b.g.PlanConfigUpdate(editorOrigin(ctx), patch)
	return editorResult(res), err
}

func (b configEditorBackend) Apply(ctx context.Context, patch map[string]interface{}) (*configui.Result, error) {
	res, err := b.g.ApplyConfigUpdate(editorOrigin(ctx), patch)
	if err == nil {
		b.g.log().Info("config edited from the TUI config editor", "component", "config_reload",
			"keys", len(res.Changes), "security_keys", res.SecurityKeys())
	}
	return editorResult(res), err
}

// editorOrigin labels the editor's updates in the config reload audit log
// and marks them as the owner's own: the in-process editor is reached only
// over the SSH TUI, never by a model turn.
func editorOrigin(ctx context.Context) context.Context {
	return withOwnerSettings(approval.WithInteractiveOrigin(ctx, approval.Origin{Source: "tui-config-editor"}))
}

// configFileWritable reports whether the config file can be replaced: its
// directory takes a new file (config.ReplaceFile writes a temp file and
// renames it). A read-only mount or a ConfigMap fails this.
func configFileWritable(path string) bool {
	if path == "" {
		return false
	}
	target := path
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		target = resolved
	}
	f, err := os.CreateTemp(filepath.Dir(target), ".conduit-writable-*")
	if err != nil {
		return false
	}
	name := f.Name()
	_ = f.Close()
	_ = os.Remove(name)
	return true
}

func editorResult(res *toolstypes.ConfigUpdateResult) *configui.Result {
	if res == nil {
		return nil
	}
	out := &configui.Result{
		Unchanged: res.Unchanged, Warnings: res.Warnings, Applied: res.Applied,
		ConfigPath: res.ConfigPath, BackupPath: res.BackupPath,
	}
	for _, c := range res.Changes {
		mode := configui.ModeRestart
		if c.Mode == toolstypes.ConfigChangeLive {
			mode = configui.ModeLive
		}
		out.Changes = append(out.Changes, configui.Change{Path: c.Path, Old: c.OldValue, New: c.Value, Mode: mode, Risk: c.Risk,
			InDatabase: c.Store == toolstypes.ConfigStoreDatabase})
	}
	return out
}

const editorLockHint = " It changes only in the config file: edit it by hand and run `conduit config accept`, or use `conduit config edit` on the gateway's host."

// configEditorLock says why the running gateway refuses a change to the
// key at path; "" when it accepts one. It mirrors planConfigUpdate's
// refusals, which remain the enforcement.
func configEditorLock(path []string) string {
	switch {
	case len(path) > 0 && strings.EqualFold(path[0], "tool_policy"):
		return "The tool action policy decides what the agent may do without asking." + editorLockHint
	case config.IsHomeSafetyKey(path):
		return "Home device safety: whether devices can be switched, which ones, and how." + editorLockHint
	case config.IsThreadDeletionKey(path):
		return "This decides whether archived conversations are deleted for good." + editorLockHint
	case config.IsBackupTargetKey(path):
		return "This decides where backup archives holding secrets are written." + editorLockHint
	case config.IsRetentionKey(path):
		return "This decides what data is deleted for good by age." + editorLockHint
	case config.IsPluginsKey(path):
		return "Plugins are programs the gateway runs as agent tools." + editorLockHint
	case config.IsPushKey(path):
		return "Push notifications decide where news of your conversations is sent, and with which Apple key." + editorLockHint
	case len(path) >= 3 && config.IsTapChainsKey(path):
		return "This old list no longer decides which chains a tap may run; the owner approves a chain with `conduit chain approve`." + editorLockHint
	case len(path) >= 3 && config.IsListAgentKey(path):
		return "This limits how soon and how often swipes on list rows run the agent, and so what they may cost." + editorLockHint
	}
	return ""
}

// liveHint reports whether a change to the key at path is applied without
// a restart. It is the editor's hint only; classifyLive decides at plan
// time and the review screen shows its answer.
func liveHint(path []string, running *config.Config) bool {
	if len(path) < 2 || path[0] != "ai" {
		return false
	}
	switch path[1] {
	case "model_aliases", "pricing_overrides", "call_log":
		return true
	case "smart_routing":
		return len(path) >= 3 && path[2] == "pricing_overrides"
	case "subagent_default_model":
		return len(path) == 2
	case "providers":
		if len(path) < 4 {
			return false
		}
		switch path[3] {
		case "name", "type", "claude_code":
			return false
		}
		p := findProvider(running.AI.Providers, path[2])
		if p == nil {
			return false
		}
		return p.Type != "claude-code" || (path[3] == "routable" && len(path) == 4)
	}
	return false
}
