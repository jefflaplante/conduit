package ai

import (
	"context"

	"conduit/internal/principal"
	"conduit/internal/sessions"
)

// memberCatalog narrows the tool catalog sent to the model to the member
// allowlist when the work is a member's: the turn's principal, or the
// session's recorded principal (multi-user design, phase 1). The owner and
// the system get tools unchanged. Registry.ExecuteTool refuses the same
// tools at execution, so a tool name the model invents is refused too.
func memberCatalog(ctx context.Context, session *sessions.Session, tools []Tool) []Tool {
	recorded := ""
	if session != nil {
		recorded = session.Context[sessions.ContextPrincipal]
	}
	p := principal.Effective(ctx, recorded)
	if !p.IsMember() {
		return tools
	}
	out := make([]Tool, 0, len(tools))
	for _, t := range tools {
		if p.ToolAllowed(t.Name) {
			out = append(out, t)
		}
	}
	return out
}
