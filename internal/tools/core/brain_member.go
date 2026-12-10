package core

import (
	"context"
	"fmt"
	"strings"

	"conduit/internal/principal"
	"conduit/internal/tools/types"
)

// A household member's Brain (multi-user design 5.3, phase 2). The store
// comes from ToolServices.For(p): the member's own brain.db under
// <data_dir>/members/<id>/, with the member's entry and size limits applied
// by the gateway. Only the actions below exist for a member; consolidation
// and the REM cycle (which run over the whole database and, for the owner,
// feed Situation Awareness and reflections) are not offered.
var memberBrainActions = []string{"store", "store_bulk", "get", "recall", "recall_cluster", "list", "delete",
	"push", "pop", "peek", "promote", "status"}

func memberBrainAction(a string) bool {
	for _, m := range memberBrainActions {
		if a == m {
			return true
		}
	}
	return false
}

func (t *BrainTool) executeMember(ctx context.Context, p principal.Principal, action string, args map[string]interface{}) (*types.ToolResult, error) {
	if !memberBrainAction(action) {
		return &types.ToolResult{Success: false, Error: fmt.Sprintf("action %q is not available here (use %s)",
			action, strings.Join(memberBrainActions, ", "))}, nil
	}
	brain := t.services.For(p).Brain
	if brain == nil {
		return &types.ToolResult{Success: false, Error: "memory is not available for this account right now"}, nil
	}
	switch action {
	case "store":
		return t.handleStore(ctx, args, brain)
	case "store_bulk":
		return t.handleStoreBulk(ctx, args, brain)
	case "get":
		return t.handleGet(ctx, args, brain)
	case "recall":
		return t.handleRecall(ctx, args, brain)
	case "recall_cluster":
		return t.handleRecallCluster(ctx, args, brain)
	case "list":
		return t.handleList(ctx, args, brain)
	case "delete":
		return t.handleDelete(ctx, args, brain)
	case "push":
		return t.handlePush(ctx, args, brain)
	case "pop":
		return t.handlePop(ctx, args, brain)
	case "peek":
		return t.handlePeek(ctx, args, brain)
	case "promote":
		return t.handlePromote(ctx, args, brain)
	default: // "status"
		return t.handleStatus(ctx, brain)
	}
}

// MemberDescription implements types.MemberToolDefinition.
func (t *BrainTool) MemberDescription() string {
	return `Long-term memory of the person you are talking with: facts as key and value, kept between conversations. Only they can reach it.

Actions:
- store: save a fact (key, value). tier=longterm keeps it; tier=working (default) is held in memory only and can be dropped at any time (as can the scratchpad). Optional 'ttl' (e.g. "7d") lets it expire; optional 'context' says why it was learned.
- store_bulk: save several facts at once (entries: [{key, value, tier?}])
- get: one fact by key
- recall: facts matching a query, best first
- recall_cluster: recall plus facts that share a key prefix with the matches
- list: facts whose key starts with a prefix (key)
- delete: forget a fact
- push, pop, peek: a scratchpad stack for multi-step work
- promote: move a working fact to long-term memory
- status: how many facts are stored

Store facts only when the person asks you to remember something or clearly wants it kept. Use keys like "prefs.units" or "family.birthdays.rex". There is a limit on how many facts and how much text can be kept; a refused store says so.`
}

// MemberParameters implements types.MemberToolDefinition: the owner's
// parameters without the REM, consolidation and source-filter ones.
func (t *BrainTool) MemberParameters() map[string]interface{} {
	params := t.Parameters()
	props, _ := params["properties"].(map[string]interface{})
	out := make(map[string]interface{}, len(props))
	for k, v := range props {
		switch k {
		case "phases", "dry_run", "force_groom", "auto_promote", "source_prefix":
			continue
		case "action":
			out[k] = map[string]interface{}{"type": "string", "enum": memberBrainActions,
				"description": "Action to perform on the memory"}
			continue
		}
		out[k] = v
	}
	return map[string]interface{}{"type": "object", "properties": out, "required": []string{"action"}}
}
