package agent

import "strings"

// Plugins section: the guides that loaded plugins declare in their
// manifests (internal/plugins, docs/plugins.md). Empty, and so absent from
// the prompt, when no plugin is loaded; members never get it (their
// section allowlist does not name it, and plugin tools are not theirs).

// pluginsMaxChars bounds the whole section; each manifest guide is
// already bounded by the plugin loader.
const pluginsMaxChars = 12000

// SetPluginGuide sets the plugins section body (plugins.Guides).
func (pb *PromptBuilder) SetPluginGuide(guide string) { pb.pluginGuide = guide }

// SetPluginGuide sets the plugins section body and rebuilds the prompt
// builder.
func (a *ConduitAgentWithIntegration) SetPluginGuide(guide string) {
	a.mu.Lock()
	a.pluginGuide = guide
	a.promptBuilder = a.newPromptBuilder()
	a.mu.Unlock()
	a.InvalidatePromptCache()
}

// buildPluginsSection renders the guides, or "" without plugins.
func (pb *PromptBuilder) buildPluginsSection() string {
	g := strings.TrimSpace(pb.pluginGuide)
	if g == "" {
		return ""
	}
	if r := []rune(g); len(r) > pluginsMaxChars {
		g = string(r[:pluginsMaxChars]) + "\n…"
	}
	return "## Plugins\n" +
		"Tools named <plugin>_<tool> come from plugins: programs the owner installed on this host. " +
		"Prefer them over shell commands for their domain. What follows is each plugin's own guide.\n\n" + g
}
