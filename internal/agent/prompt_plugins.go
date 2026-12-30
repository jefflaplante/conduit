package agent

import (
	"strings"

	"conduit/internal/ai"
)

// Plugins section: the guides that loaded plugins declare in their
// manifests (internal/plugins, docs/plugins.md). Empty, and so absent from
// the prompt, when no plugin is loaded. A member's section
// (buildMemberPluginsSection) is about that member's plugins only.

// PluginGuideMaxChars bounds the plugins' guides together: what is past it
// is cut, and the plugins check of /api/status says so. Each guide is
// already bounded by the plugin loader.
const PluginGuideMaxChars = 16000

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
	g = clipPluginGuide(g)
	return "## Plugins\n" +
		"Tools named <plugin>_<tool> come from plugins: programs the owner installed on this host. " +
		"Prefer them over shell commands for their domain. What follows is each plugin's own guide.\n\n" + g
}

func clipPluginGuide(g string) string {
	if r := []rune(g); len(r) > PluginGuideMaxChars {
		return string(r[:PluginGuideMaxChars]) + "\n…"
	}
	return g
}

// buildMemberPluginsSection is the member's: the guides of the plugins
// they have, and which ones wait for their own yes.
func buildMemberPluginsSection(mp ai.MemberPlugins) string {
	var b strings.Builder
	b.WriteString("## Plugins\n")
	if g := strings.TrimSpace(mp.Guide); g != "" {
		b.WriteString("Tools named <plugin>_<tool> come from plugins. " +
			"Where the guide of a member's own copy says \"the owner\", it means this member: the copy and everything in it is theirs.\n\n" +
			clipPluginGuide(g) + "\n")
	}
	if len(mp.Waiting) > 0 {
		b.WriteString("\nNot started yet: " + strings.Join(mp.Waiting, ", ") + ". " +
			"It keeps personal records on this server, so this member has to accept a notice first. " +
			"Only they can, by sending /plugins in this chat. You cannot accept it for them; say so if they ask for it.\n")
	}
	return b.String()
}
