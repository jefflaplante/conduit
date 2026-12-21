package tools

import (
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"

	"conduit/internal/principal"
	"conduit/internal/tools/types"
)

// Plugin tools (internal/plugins, docs/plugins.md) are external programs
// declared in the config. The gateway loads them before SetServices and
// hands them over with SetPluginTools; registerAllTools registers them
// after every built-in, optional and skill tool, enabled like skill tools
// (the config entry is the owner's opt-in), unless a name collides.

// untrustedOutputTool is implemented by tools whose output decides per
// tool whether it is third-party content (plugin tools).
type untrustedOutputTool interface{ UntrustedOutput() bool }

// readOnlyTool is implemented by tools that declare they change nothing.
type readOnlyTool interface{ ReadOnly() bool }

// dynamicToolTraits holds what registered plugin tools declare, read by
// the name-only checks the untrusted envelope and the turn ledger make
// (a Chain step and a Code call are known by name only).
var dynamicToolTraits = struct {
	sync.RWMutex
	untrusted map[string]bool
	readOnly  map[string]bool
}{untrusted: map[string]bool{}, readOnly: map[string]bool{}}

// isUntrustedOutput reports whether tool's results carry third-party text.
func isUntrustedOutput(tool string) bool {
	if untrustedOutputTools[tool] {
		return true
	}
	dynamicToolTraits.RLock()
	defer dynamicToolTraits.RUnlock()
	return dynamicToolTraits.untrusted[tool]
}

// isDeclaredReadOnly reports a registered tool that declared it changes
// nothing.
func isDeclaredReadOnly(tool string) bool {
	dynamicToolTraits.RLock()
	defer dynamicToolTraits.RUnlock()
	return dynamicToolTraits.readOnly[tool]
}

func noteToolTraits(t types.Tool) {
	dynamicToolTraits.Lock()
	defer dynamicToolTraits.Unlock()
	if u, ok := t.(untrustedOutputTool); ok && u.UntrustedOutput() {
		dynamicToolTraits.untrusted[t.Name()] = true
	} else {
		delete(dynamicToolTraits.untrusted, t.Name())
	}
	if r, ok := t.(readOnlyTool); ok && r.ReadOnly() {
		dynamicToolTraits.readOnly[t.Name()] = true
	} else {
		delete(dynamicToolTraits.readOnly, t.Name())
	}
}

// SetPluginTools gives the registry the plugin tools to register. Call it
// before SetServices; a later call (a plugin reload) registers them at
// once, in place of the plugin tools registered before.
func (r *Registry) SetPluginTools(ts []types.Tool) {
	r.mu.Lock()
	r.pluginTools = append([]types.Tool(nil), ts...)
	registered := len(r.tools) > 0
	r.mu.Unlock()
	if registered {
		r.registerPluginTools()
	}
}

// PluginToolNames lists the plugin tools registered, by name.
func (r *Registry) PluginToolNames() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return append([]string(nil), r.pluginRegistered...)
}

// PluginToolRejections lists the plugin tools that were not registered
// and why (a name that collides with another tool).
func (r *Registry) PluginToolRejections() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return append([]string(nil), r.pluginRejected...)
}

// pluginNameConflict says why a plugin tool may not take name, or "".
// Names are compared as the registry compares them (case and underscores
// ignored), against every registered tool and every name the member
// allowlist and member-only list hold, so a plugin cannot shadow a
// built-in or become a member tool by its spelling.
func (r *Registry) pluginNameConflictLocked(name string) string {
	n := normalizeToolName(name)
	for other := range r.tools {
		if normalizeToolName(other) == n {
			return fmt.Sprintf("collides with the tool %s", other)
		}
	}
	for _, m := range principal.MemberTools() {
		if normalizeToolName(m) == n {
			return fmt.Sprintf("collides with the tool %s", m)
		}
	}
	if principal.MemberOnly(name) {
		return "collides with a member-only tool"
	}
	if strings.HasPrefix(strings.ToLower(name), "skill_") {
		return "skill_ names belong to skills"
	}
	return ""
}

// servicesSetter is implemented by plugin tools, which need the
// registry's approver for the calls the owner must approve.
type servicesSetter interface {
	SetToolServices(*types.ToolServices)
}

// registerPluginTools registers the plugin tools handed over by
// SetPluginTools, replacing any registered before.
func (r *Registry) registerPluginTools() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, name := range r.pluginRegistered {
		delete(r.tools, name)
		delete(r.enabledTools, normalizeToolName(name))
		// A tool gone after a reload no longer counts as a read. Its
		// untrusted mark stays: it is harmless for a name nothing has.
		dynamicToolTraits.Lock()
		delete(dynamicToolTraits.readOnly, name)
		dynamicToolTraits.Unlock()
	}
	r.pluginRegistered, r.pluginRejected = nil, nil
	ts := append([]types.Tool(nil), r.pluginTools...)
	sort.SliceStable(ts, func(i, j int) bool { return ts[i].Name() < ts[j].Name() })
	n := 0
	for _, t := range ts {
		if t == nil {
			continue
		}
		if why := r.pluginNameConflictLocked(t.Name()); why != "" {
			msg := fmt.Sprintf("plugin tool %s not registered: its name %s", t.Name(), why)
			r.pluginRejected = append(r.pluginRejected, msg)
			log.Printf("[Plugins] WARNING: %s", msg)
			continue
		}
		if s, ok := t.(servicesSetter); ok && r.services != nil {
			s.SetToolServices(r.services)
		}
		r.tools[t.Name()] = t
		r.enabledTools[normalizeToolName(t.Name())] = true
		noteToolTraits(t)
		r.pluginRegistered = append(r.pluginRegistered, t.Name())
		n++
	}
	if n > 0 {
		log.Printf("Registered and enabled %d plugin tools", n)
	}
}
