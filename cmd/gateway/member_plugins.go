package main

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"conduit/internal/config"
	"conduit/internal/members"
)

// `conduit member set <name> --plugins a,b`. It switches plugins on for a
// member; it cannot accept a plugin's notice for them (member_consent),
// which only the member does, in their own chat.

// pluginSummary is the PLUGINS column of `member list`.
func pluginSummary(m members.Member) string {
	if on := m.PluginsOn(); len(on) > 0 {
		return strings.Join(on, ",")
	}
	return "none"
}

// setMemberPlugins replaces member id's plugins with raw ("none" or names
// separated by commas), checked against the config, and returns what to
// tell the owner once it is saved.
func setMemberPlugins(f *members.File, id, raw string) ([]string, error) {
	name := strings.TrimPrefix(id, "m_")
	raw = strings.TrimSpace(raw)
	if raw == "none" {
		if err := f.SetPlugins(id, nil); err != nil {
			return nil, err
		}
		return []string{fmt.Sprintf("Plugins off for %s: what ran for them stops within seconds. Nothing was deleted.", id)}, nil
	}
	cfg, err := memberConfig()
	if err != nil {
		return nil, err
	}
	if cfg == nil {
		return nil, errors.New("--plugins: no gateway config was found to check the names against (use --config)")
	}
	open := map[string]config.PluginEntry{}
	var choices []string
	for _, e := range cfg.Plugins.Entries {
		if e.MemberMode() != config.PluginMembersOff {
			open[e.Name] = e
			choices = append(choices, e.Name)
		}
	}
	sort.Strings(choices)
	var names, notes []string
	seen := map[string]bool{}
	for _, n := range strings.Split(raw, ",") {
		n = strings.TrimSpace(n)
		if n == "" {
			return nil, fmt.Errorf("--plugins %q: give plugin names separated by commas, or none", raw)
		}
		if seen[n] {
			continue
		}
		seen[n] = true
		e, ok := open[n]
		if !ok {
			have := "no plugin's config entry lets members in"
			if len(choices) > 0 {
				have = "members may have: " + strings.Join(choices, ", ")
			}
			return nil, fmt.Errorf("--plugins: %q is not a plugin members may use; set \"members\" in its config entry first (%s)", n, have)
		}
		names = append(names, n)
		switch {
		case e.MemberMode() == config.PluginMembersShared:
			notes = append(notes, fmt.Sprintf("  %s: shared, they use %s on your data", n, strings.Join(e.MemberTools, ", ")))
		case e.MemberConsent:
			notes = append(notes, fmt.Sprintf("  %s: a copy of their own, once they accept its notice. Ask them to send /plugins in their own chat; you cannot accept it for them", n))
		default:
			notes = append(notes, fmt.Sprintf("  %s: a copy of their own", n))
		}
	}
	if err := f.SetPlugins(id, names); err != nil {
		return nil, err
	}
	return append([]string{fmt.Sprintf("Plugins of %s from their next turn (`conduit member set %s --plugins none` takes them off):", id, name)}, notes...), nil
}
