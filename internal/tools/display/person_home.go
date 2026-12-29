package display

import (
	"context"
	"encoding/json"

	"conduit/internal/principal"
	"conduit/internal/surface"
	"conduit/internal/tools/types"
)

// personHome is the home screen and saved views a turn works on: the
// owner's, or for a member's turn (member set) that member's own. Every
// page and view action goes through one, made from the turn's principal, so
// no action can name whose home it means.
type personHome struct {
	hub    *surface.Hub
	member string
}

// savedViews is a person's saved views (surface.Hub, surface.MemberViews).
type savedViews interface {
	Views() ([]*surface.View, error)
	ForgetView(name string) (*surface.View, error)
	SaveCanvasView(sessionKey string, in surface.ViewInput) (*surface.View, string, error)
	SaveTileView(tileID string, in surface.ViewInput) (*surface.View, string, error)
	SavePageView(pageRef string, in surface.ViewInput) (*surface.View, string, error)
	ShowCanvasView(ctx context.Context, sessionKey, name string, data map[string]interface{}) (*surface.Result, *surface.View, error)
	ShowTileView(ctx context.Context, name string, at surface.TileTarget, data map[string]interface{}) (*surface.Result, *surface.View, string, error)
	ShowPageView(ctx context.Context, name, pageRef string, data map[string]interface{}) (*surface.Result, surface.Page, *surface.View, error)
}

// homeFor returns the home screen this turn may use, or false: a member
// needs their home switch on; the owner's takes homeWriteAllowed to change.
func homeFor(ctx context.Context, hub *surface.Hub, write bool) (personHome, bool) {
	if p, _ := principal.From(ctx); p.IsMember() {
		return personHome{hub: hub, member: p.ID}, principal.HomeEnabled(ctx, p)
	}
	return personHome{hub: hub}, !write || homeWriteAllowed(ctx)
}

func (h personHome) views() (savedViews, error) {
	if h.member == "" {
		return h.hub, nil
	}
	return h.hub.MemberViews(h.member)
}

func (h personHome) pages() []surface.Page {
	var pages []surface.Page
	if h.member == "" {
		pages, _ = h.hub.HomePages()
	} else {
		pages, _ = h.hub.MemberHomePages(h.member)
	}
	return pages
}

func (h personHome) snapshot() (*surface.Op, error) {
	if h.member == "" {
		return h.hub.HomeSnapshotFor(true)
	}
	return h.hub.MemberHomeListing(h.member)
}

func (h personHome) widget(id string) (*surface.Widget, bool) {
	if h.member == "" {
		return h.hub.HomeWidget(id)
	}
	return h.hub.MemberHomeWidget(h.member, id)
}

func (h personHome) place(p surface.Placement) (*surface.Result, error) {
	if h.member == "" {
		return h.hub.PlaceHome(p)
	}
	return h.hub.PlaceMemberHome(h.member, p, nil)
}

func (h personHome) setPage(ref, name string, number int) (surface.Page, *surface.Result, error) {
	if h.member == "" {
		return h.hub.SetHomePage(ref, name, number)
	}
	return h.hub.SetMemberHomePage(h.member, ref, name, number)
}

func (h personHome) removePage(ref string) (surface.Page, int, *surface.Result, error) {
	if h.member == "" {
		return h.hub.RemoveHomePage(ref)
	}
	return h.hub.RemoveMemberHomePage(h.member, ref)
}

func (h personHome) patchData(ctx context.Context, id string, data map[string]interface{}) (*surface.Result, []surface.Field, error) {
	if h.member == "" {
		return h.hub.PatchHomeData(ctx, id, data)
	}
	return h.hub.PatchMemberData(ctx, h.member, id, data)
}

func (h personHome) setPageLayout(ref string, l *surface.PageLayout) (surface.Page, *surface.Result, error) {
	if h.member == "" {
		return h.hub.SetHomePageLayout(ref, l)
	}
	return h.hub.SetMemberPageLayout(h.member, ref, l)
}

func (h personHome) rules() ([]surface.HomeRule, error) {
	if h.member == "" {
		return h.hub.HomeRules()
	}
	return h.hub.MemberHomeRules(h.member)
}

func (h personHome) setRule(raw json.RawMessage, position int) (surface.HomeRule, int, *surface.Result, error) {
	if h.member == "" {
		return h.hub.SetHomeRule(raw, position)
	}
	return h.hub.SetMemberHomeRule(h.member, raw, position)
}

func (h personHome) removeRule(id string) (*surface.Result, error) {
	if h.member == "" {
		return h.hub.RemoveHomeRule(id)
	}
	return h.hub.RemoveMemberHomeRule(h.member, id)
}

func (h personHome) explain(id string) (surface.TileExplanation, error) {
	if h.member == "" {
		return h.hub.ExplainHomeTile(id)
	}
	return h.hub.ExplainMemberTile(h.member, id)
}

// scheduleRefused refuses a member's refresh schedule in a turn they are
// not in: what a scheduled turn reads must not be able to set up more work.
func scheduleRefused(ctx context.Context) *types.ToolResult {
	if p, _ := principal.From(ctx); p.IsMember() && !types.LiveTurn(ctx) {
		return failure("forbidden", "a refresh schedule can only be changed while the user is in the conversation; leave out refresh_every, the tile keeps its schedule")
	}
	return nil
}

// resetMember gives a tile or a page of the member's home back its places.
func (t *WidgetTool) resetMember(ctx context.Context, args map[string]interface{}) *types.ToolResult {
	h, ok := homeFor(ctx, t.hub, true)
	if !ok || h.member == "" || !types.LiveTurn(ctx) {
		return homeForbidden()
	}
	id, page := stringArg(args, "id"), pageArg(args)
	if (id == "") == (page == "") {
		return failure("missing_parameter", "reset takes either id (a tile) or page")
	}
	res, err := t.hub.ResetMemberHome(h.member, id, page)
	if err != nil {
		return h.pageFailure("invalid_parameter", err.Error())
	}
	what := "Home tile " + id
	if id == "" {
		what = "The tiles of page " + page
	}
	if res.Unchanged {
		return &types.ToolResult{Success: true, Content: what + ": nothing had been moved; nothing changed."}
	}
	return homeOutcome(what+" back in place", res, h.whereIs(id))
}
