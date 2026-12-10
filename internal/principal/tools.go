package principal

import (
	"context"
	"sort"
	"strings"
)

// memberTools is the complete set of tools a member's turn may see or call
// (multi-user design, sections 5.3 and 7, phase 1). It is a closed list in
// code: configuration can only remove tools from it (enabled_tools still
// applies), never add one, and a tool registered later is denied to members
// until someone adds it here and updates the member catalog golden test.
//
// Every entry must be safe with no member-scoped store, because phase 1 has
// none: it may reach only the public internet, the member's own channel or
// the member's own session surface.
//
//   - WebSearch: public search results; nothing of the owner's.
//   - WebFetch: public pages only; a member's fetch blocks private, loopback
//     and tailnet ranges whatever tools.web says (web.MemberSSRFPolicy).
//   - StatusUpdate: a short note to the turn's own channel and user.
//   - Canvas, Widget: the member's own session surface. Home-screen writes
//     and listings are refused for non-owners, image nodes may not name a
//     file path and fetch only public addresses.
var memberTools = map[string]bool{
	"WebSearch":    true,
	"WebFetch":     true,
	"StatusUpdate": true,
	"Canvas":       true,
	"Widget":       true,
}

// MemberTools returns the member tool allowlist, sorted.
func MemberTools() []string {
	out := make([]string, 0, len(memberTools))
	for name := range memberTools {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// normalizeTool folds a tool name the way the tool registry matches names
// (case and underscores ignored), so "web_search" cannot slip past a check
// that the registry would then resolve to WebSearch.
func normalizeTool(name string) string {
	return strings.ToLower(strings.ReplaceAll(strings.TrimSpace(name), "_", ""))
}

var memberToolsNormalized = func() map[string]bool {
	m := make(map[string]bool, len(memberTools))
	for name := range memberTools {
		m[normalizeTool(name)] = true
	}
	return m
}()

// ToolAllowed reports whether p may see and call the tool name. The owner
// and the system keep every tool the configuration enables (unchanged by
// the member work); a member gets only the allowlist above. An invalid
// principal gets nothing.
func (p Principal) ToolAllowed(name string) bool {
	switch {
	case p.IsOwner(), p == System:
		return true
	case p.IsMember():
		return memberToolsNormalized[normalizeTool(name)]
	}
	return false
}

// Effective is the principal whose limits apply to work on a session:
// the turn's principal from ctx, unless the session is recorded as a
// member's (recorded is the session's SessionContextKey value), in which
// case the member's limits apply whoever runs it. Paths that build a
// prompt or a tool catalog for a session without a turn context (a side
// call, a summary) therefore still get the member's narrow view, never the
// owner's.
func Effective(ctx context.Context, recorded string) Principal {
	p, _ := From(ctx)
	if p.IsMember() {
		return p
	}
	if r, err := Parse(recorded); err == nil && r.IsMember() {
		return r
	}
	return p
}
