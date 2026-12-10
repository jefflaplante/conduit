package core

import (
	"context"
	"testing"

	"conduit/internal/approval"
	"conduit/internal/principal"
	"conduit/internal/tools/types"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Multi-user phase 0: only the owner principal's live turn reads every
// session; a member's live turn, or one without a principal, goes through
// the per-session check like any other turn.
func TestFind_LiveTurnWithoutOwnerPrincipalIsFiltered(t *testing.T) {
	member, _ := principal.Member("m_rex")
	live := approval.WithInteractiveOrigin(types.WithRequestContext(context.Background(), "telegram", "7", "telegram_mine"),
		approval.Origin{Source: "telegram", ChannelID: "telegram", UserID: "7"})
	for name, ctx := range map[string]context.Context{
		"member":       principal.With(live, member),
		"no principal": live,
	} {
		t.Run(name, func(t *testing.T) {
			gw := &accessGateway{allowed: map[string]bool{"telegram_mine": true}}
			tool := NewFindTool(&types.ToolServices{Searcher: accessSearcher(), Gateway: gw})
			res, err := tool.Execute(ctx, map[string]interface{}{"query": "secret plan", "scope": "session"})
			require.NoError(t, err)
			assert.Equal(t, 2, res.Data["result_count"])
			assert.NotContains(t, res.Content, "victim")
			assert.NotEmpty(t, gw.asked, "every session must be checked")
		})
	}
}
