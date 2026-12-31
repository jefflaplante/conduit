package principal

import (
	"context"
	"sort"
	"strings"
)

// memberTools is the complete set of tools a member's turn may see or call
// (multi-user design, sections 5.3 and 7, phases 1 and 2). It is a closed
// list in code: configuration can only remove tools from it (enabled_tools
// still applies), never add one, and a tool registered later is denied to
// members until someone adds it here and updates the member catalog golden
// test.
//
// Every entry reaches only the public internet, the member's own channel,
// the member's own session surface, or stores that hold nothing but the
// member's own data and are bound to the member's principal in code
// (types.ToolServices.For): a member's tool can never be handed the
// owner's Brain, search index, workspace or sessions.
//
//   - WebSearch: public search results; nothing of the owner's.
//   - WebFetch: public pages only; a member's fetch blocks private, loopback
//     and tailnet ranges whatever tools.web says (web.MemberSSRFPolicy).
//   - StatusUpdate: a short note to the turn's own channel and user.
//   - Canvas, Widget: the member's own session surface. Home-screen writes
//     and listings are refused for non-owners, image nodes may not name a
//     file path and fetch only public addresses, and node types declared by
//     the owner's clients are neither described nor accepted.
//   - Notes (phase 2): the member's own notes and profile, files under
//     <data_dir>/members/<id>/ resolved from the turn's principal; names are
//     plain file names, never paths.
//   - Brain (phase 2): bound to <data_dir>/members/<id>/brain.db, the
//     member's own database. No REM cycle, consolidation or reflections.
//   - MemorySearch (phase 2): a separate member implementation that reads
//     only the member's notes, the member's Brain and the messages of the
//     member's own sessions (SQL-scoped to the principal before ranking);
//     never the workspace index, vectors or anyone else's sessions.
//   - Shared (phase 3): the household space in
//     <data_dir>/members/shared/shared.db. Every read is filtered in SQL to
//     items whose audience includes the caller; writes are recorded with
//     the author; results reach the model inside the untrusted-content
//     envelope. Only with the member's sharing switch on (WithSharing).
//   - Relay (phase 3): a message to another person of the household, sent
//     only after the member confirms the exact text in their own channel
//     through the approval primitive, delivered as a gateway notice (never
//     a turn). Only with the member's sharing switch on.
//   - Home (phase 4): the home devices the owner granted the member, and
//     nothing else: list, get and act see only granted entities (an
//     ungranted one is answered exactly like an unknown one), locks,
//     alarms, scenes, scripts and automations are never grantable, every command
//     needs the member's own approval in their chat. Only with the
//     member's home switch on (WithHome).
//   - Reminders (daily use): the member's own reminders and scheduled
//     tasks, members/<id>/reminders.json. Never the owner's scheduler or
//     cron_jobs.json, and no shell job. Only while WithReminders says so.
//   - Image (daily use): a separate member implementation that looks at
//     pictures the member sent, by id; no file path, address or data. Only
//     while WithPhotos says so.
//   - Skill (skills.go): the instructions of the skills the owner shares,
//     as the owner saw them. Text only: no script, action or file of a
//     skill. Only while something is shared (WithSkills).
var memberTools = map[string]bool{
	"Home":         true,
	"Reminders":    true,
	"Image":        true,
	"Skill":        true,
	"WebSearch":    true,
	"WebFetch":     true,
	"StatusUpdate": true,
	"Canvas":       true,
	"Widget":       true,
	"Notes":        true,
	"Brain":        true,
	"MemorySearch": true,
	"Shared":       true,
	"Relay":        true,
}

// memberOnlyTools exist only for members: the owner's notes live in the
// workspace, so the owner and the system neither see nor run them.
var memberOnlyTools = map[string]bool{
	"Notes": true,
	// The owner has Cron.
	"Reminders": true,
	// The owner has the skills themselves (skill_*).
	"Skill": true,
}

// MemberOnly reports whether the tool name exists only in members' turns
// (matched the way the registry matches names).
func MemberOnly(name string) bool {
	return memberOnlyNormalized[normalizeTool(name)]
}

var memberOnlyNormalized = func() map[string]bool {
	m := make(map[string]bool, len(memberOnlyTools))
	for name := range memberOnlyTools {
		m[normalizeTool(name)] = true
	}
	return m
}()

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
// the member work) except the member-only ones, and the system never has
// the household tools (they act for a person: a cron job or an MCP client
// has nobody to write as or to confirm a message); a member gets only the
// allowlist above. An invalid principal gets nothing. ToolAllowedIn adds
// the per-turn switches (memory, sharing).
func (p Principal) ToolAllowed(name string) bool {
	switch {
	case p.IsOwner():
		return !MemberOnly(name)
	case p == System:
		return !MemberOnly(name) && !IsSharingTool(name)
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

// memoryTools are the member tools that reach the member's own memory
// stores (phase 2). A member has them only when their registry entry
// turns memory on (members.Limits.Memory); the turn carries that switch
// on its context (WithMemory), set at admission from the registry.
var memoryTools = map[string]bool{"notes": true, "brain": true, "memorysearch": true}

// IsMemoryTool reports whether name is a member memory tool.
func IsMemoryTool(name string) bool { return memoryTools[normalizeTool(name)] }

type memoryKey struct{}

// WithMemory records whether the member on ctx (set it first, With) has
// memory turned on. Like the sharing switch, it is bound to that
// principal (review L7).
func WithMemory(ctx context.Context, on bool) context.Context {
	p, _ := From(ctx)
	return context.WithValue(ctx, memoryKey{}, sharingSwitch{id: p.ID, on: on})
}

// MemoryEnabled reports whether member p has memory turned on in ctx: the
// switch is on and was set for p. A context without the switch (a side
// call, a path that lost it) has none: fail closed.
func MemoryEnabled(ctx context.Context, p Principal) bool {
	if ctx == nil {
		return false
	}
	sw, _ := ctx.Value(memoryKey{}).(sharingSwitch)
	return sw.on && sw.id == p.ID && p.IsMember()
}

// ToolAllowedIn is ToolAllowed for work in ctx: a member's memory tools
// also need memory turned on for the turn (MemoryEnabled), a member's home
// tools their home turned on (HomeEnabled), and the household tools need
// sharing turned on for the turn (SharingEnabled), for the owner as for a
// member. The owner's other tools are unaffected.
func ToolAllowedIn(ctx context.Context, p Principal, name string) bool {
	if !p.ToolAllowed(name) {
		return false
	}
	if IsSharingTool(name) && !SharingEnabled(ctx, p) {
		return false
	}
	if !p.IsMember() {
		return true
	}
	if IsHomeTool(name) && !HomeEnabled(ctx, p) {
		return false
	}
	if normalizeTool(name) == "reminders" && !RemindersEnabled(ctx, p) {
		return false
	}
	if normalizeTool(name) == "image" && !PhotosEnabled(ctx, p) {
		return false
	}
	if normalizeTool(name) == "skill" && len(SkillsFor(ctx, p)) == 0 {
		return false
	}
	return !IsMemoryTool(name) || MemoryEnabled(ctx, p)
}
