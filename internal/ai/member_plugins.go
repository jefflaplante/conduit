package ai

import (
	"context"
	"crypto/sha256"
	"encoding/hex"

	"conduit/internal/principal"
)

// MemberPlugins is what a member's turn has of plugins (docs/plugins.md,
// "Household members"): the gateway puts it on the turn's context at
// admission. The catalog, the member prompt's Tooling line and its Plugins
// section all read this one value, so they agree; ExecuteTool asks the
// gateway again at each call. Without it a member has no plugin tools.
type MemberPlugins struct {
	// Principal is whose turn it is for; it counts for nobody else.
	Principal principal.Principal
	Tools     []Tool
	// Guide is the plugins' own guides, "" without tools.
	Guide string
	// Waiting names plugins that start only once the member has accepted
	// their notice.
	Waiting []string
}

type memberPluginsKey struct{}

// WithMemberPlugins puts mp on ctx.
func WithMemberPlugins(ctx context.Context, mp MemberPlugins) context.Context {
	return context.WithValue(ctx, memberPluginsKey{}, mp)
}

// MemberPluginsFor returns the turn's plugins when they are p's; the zero
// value otherwise.
func MemberPluginsFor(ctx context.Context, p principal.Principal) MemberPlugins {
	mp, _ := ctx.Value(memberPluginsKey{}).(MemberPlugins)
	if !p.IsMember() || mp.Principal != p {
		return MemberPlugins{}
	}
	return mp
}

// CacheKey tells prompts with different plugins apart; "" without any.
func (mp MemberPlugins) CacheKey() string {
	if len(mp.Tools) == 0 && len(mp.Waiting) == 0 {
		return ""
	}
	h := sha256.New()
	for _, t := range mp.Tools {
		h.Write([]byte(t.Name + "\n"))
	}
	for _, w := range mp.Waiting {
		h.Write([]byte("?" + w + "\n"))
	}
	h.Write([]byte(mp.Guide))
	return hex.EncodeToString(h.Sum(nil)[:8])
}
