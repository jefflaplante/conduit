package display

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"conduit/internal/principal"
	"conduit/internal/surface"
	"conduit/internal/tools/types"
)

// The Widget tool's layout actions (surface/page_layout.go,
// surface/home_rules*.go): page_layout sets a home page's layout; rules
// lists the home rules, rule_set adds or replaces one, rule_remove removes
// one, rule_explain says where each of a tile's properties comes from, and
// reset drops the user's own placement of a tile or a page. They work on
// the home screen of whoever the turn is for: the owner's, or a member's
// own (personHome). A change needs that person in a live turn, never a
// scheduled one, since a layout is a choice about how their screens look.

func layoutForbidden(h personHome) *types.ToolResult {
	if h.member != "" {
		return failure("forbidden", "page layouts and home rules can only be changed while the user is in the conversation")
	}
	return failure("forbidden", "page layouts and home rules can only be changed by the owner in their own live conversation")
}

// layoutParams adds the layout parameters to the Widget tool's schema.
func layoutParams(props map[string]interface{}) {
	props["layout"] = map[string]interface{}{
		"type": "object",
		"description": "page_layout: how the page's tiles are arranged. {\"kind\":\"grid\"} (or no layout): the plain grid (default). " +
			"{\"kind\":\"master\",\"side\":\"leading|trailing\",\"ratio\":0.5-0.75,\"hero\":\"<tile id, or empty for the page's first tile>\"}: one large tile beside the others stacked. " +
			"{\"kind\":\"columns\",\"widths\":[2 to 4 fractions adding up to 1]}: columns of stacked tiles; a tile goes in its column, else the shortest.",
	}
}

// ruleParams adds the rule parameters to the Widget tool's schema.
func ruleParams(props map[string]interface{}) {
	props["rule"] = map[string]interface{}{
		"type": "object",
		"description": "rule_set: a tile rule {\"id\", \"match\":[matchers, any may match], \"exclude\":[matchers], \"set\":{page, order, column, span, width, max_width, max_height, compact}} " +
			"(a matcher is all of {\"id\": glob with * and ?, \"plugin\": a plugin's name, \"page\": the page a tile is on}), or a page rule {\"id\", \"page\", \"layout\"}. " +
			"Rules apply in order, a later one overriding a property an earlier one set. Replacing a rule (same id) keeps its place unless position is given.",
	}
	props["position"] = map[string]interface{}{
		"type":        "integer",
		"minimum":     1,
		"maximum":     surface.MaxHomeRules,
		"description": "rule_set: the rule's place in the list, 1 = first. Default: the end, or a replaced rule's own place.",
	}
}

// layoutArg reads the layout argument: absent or null is the grid.
func layoutArg(args map[string]interface{}) (*surface.PageLayout, error) {
	v, given := args["layout"]
	if !given || v == nil {
		return nil, nil
	}
	if s, ok := v.(string); ok {
		return surface.ParsePageLayout([]byte(s))
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return surface.ParsePageLayout(raw)
}

func (t *WidgetTool) layoutAction(ctx context.Context, action string, args map[string]interface{}) *types.ToolResult {
	if p, _ := principal.From(ctx); p.IsMember() && action == "reset" {
		return t.resetMember(ctx, args) // where the member moved their own tiles
	}
	h, ok := homeFor(ctx, t.hub, false)
	if !ok || (h.member == "" && !principal.IsOwner(ctx)) {
		return homeForbidden()
	}
	switch action {
	case "rules":
		return h.rulesResult()
	case "rule_explain":
		return h.explainResult(stringArg(args, "id"))
	}
	if !types.LiveTurn(ctx) {
		return layoutForbidden(h)
	}
	switch action {
	case "page_layout":
		return h.setPageLayoutAction(args)
	case "rule_set":
		return h.setRuleAction(args)
	case "rule_remove":
		id := stringArg(args, "id")
		if id == "" {
			return failure("missing_parameter", "id (the rule's) is required for rule_remove")
		}
		res, err := h.removeRule(id)
		if err != nil {
			return failure("invalid_parameter", err.Error(), "Nothing was changed.")
		}
		what := "Home rule " + id + " removed; tiles it placed stay where they are, sizes it gave revert"
		if h.member != "" {
			what = "Home rule " + id + " removed; the tiles it applied to are as they were without it"
		}
		return homeOutcome(what, res, "")
	default: // reset
		id, page := stringArg(args, "id"), pageArg(args)
		if (id == "") == (page == "") {
			return failure("missing_parameter", "reset takes either id (a tile) or page")
		}
		res, err := t.hub.ResetHome(id, page)
		if err != nil {
			return h.pageFailure("invalid_parameter", err.Error())
		}
		what := "Home tile " + id
		if page != "" {
			what = "Page " + page
		}
		if res.Unchanged {
			return &types.ToolResult{Success: true, Content: what + " has nothing placed by hand; nothing changed."}
		}
		return homeOutcome(what+" reset: the user's own placement is dropped and the rules apply again", res, "")
	}
}

func (h personHome) setPageLayoutAction(args map[string]interface{}) *types.ToolResult {
	ref := pageArg(args)
	if ref == "" {
		return failure("missing_parameter", "page is required for page_layout")
	}
	layout, err := layoutArg(args)
	if err != nil {
		return failure("invalid_parameter", err.Error(), "Nothing was changed.")
	}
	page, res, err := h.setPageLayout(ref, layout)
	if err != nil {
		return h.pageFailure("invalid_parameter", err.Error())
	}
	what := "Page " + page.Name + " is now laid out as " + surface.DescribePageLayout(page.Base)
	if res.Unchanged {
		return &types.ToolResult{Success: true, Content: what + " already; nothing changed."}
	}
	extra := ""
	if !surface.SamePageLayout(page.Base, page.Layout) {
		extra = "A page rule takes precedence, so clients show it as " + surface.DescribePageLayout(page.Layout) + "."
	}
	return homeOutcome(strings.TrimSpace(what), res, extra)
}

func (h personHome) setRuleAction(args map[string]interface{}) *types.ToolResult {
	v, given := args["rule"]
	if !given || v == nil {
		return failure("missing_parameter", "rule is required for rule_set")
	}
	var raw []byte
	if s, ok := v.(string); ok {
		raw = []byte(s)
	} else {
		var err error
		if raw, err = json.Marshal(v); err != nil {
			return failure("invalid_parameter", err.Error())
		}
	}
	rule, at, res, err := h.setRule(raw, intArg(args, "position"))
	if err != nil {
		return failure("invalid_parameter", err.Error(), "Nothing was changed. Rules list shows the rules; guide: a tile rule is {id, match:[{id glob, plugin, page}], exclude, set:{page, order, column, span, width, max_width, max_height, compact}}, a page rule {id, page, layout}.")
	}
	stored, _ := json.Marshal(rule)
	return homeOutcome(fmt.Sprintf("Home rule %s saved at position %d: %s", rule.ID, at, stored), res,
		"Tiles the user placed by hand keep their place for the properties they chose.")
}

// rulesResult lists the rules, numbered, each as stored.
func (h personHome) rulesResult() *types.ToolResult {
	rules, err := h.rules()
	if err != nil {
		return failure("internal", err.Error())
	}
	type entry struct {
		Position int              `json:"position"`
		Rule     surface.HomeRule `json:"rule"`
	}
	list := make([]entry, len(rules))
	for i, r := range rules {
		list[i] = entry{Position: i + 1, Rule: r}
	}
	raw, err := json.Marshal(map[string]interface{}{
		"rules": list,
		"note":  "Rules apply in order; a later one overrides a property an earlier one set. Placement: the user's own drag > rule > put or plugin view > default. Size: rule > put or view.",
	})
	if err != nil {
		return failure("internal", err.Error())
	}
	return &types.ToolResult{Success: true, Content: string(raw)}
}

// explainResult says where each of a tile's properties comes from.
func (h personHome) explainResult(id string) *types.ToolResult {
	if id == "" {
		return failure("missing_parameter", "id (a home tile's) is required for rule_explain")
	}
	ex, err := h.explain(id)
	if err != nil {
		return failure("invalid_parameter", err.Error(), "Widget list shows the home tiles.")
	}
	raw, err := json.Marshal(ex)
	if err != nil {
		return failure("internal", err.Error())
	}
	return &types.ToolResult{Success: true, Content: string(raw)}
}
