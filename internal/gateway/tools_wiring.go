package gateway

import (
	"fmt"
	"sort"
	"strings"

	"conduit/internal/ai"
	"conduit/internal/tools"
	"conduit/internal/tools/types"
)

// convertToolsToAIFormat converts tools registry tools to the AI layer's Tool
// format: each tool's own description and parameters, plus its per-action
// docs. Schema hints, usage examples and what an action returns are not
// sent: they are for the CLI and tool help, the model reads this text on
// every request, and "examples"/"validation_hints" mostly restate the
// parameter. A fact the model needs belongs in the parameter's description.
func convertToolsToAIFormat(registry *tools.Registry) []ai.Tool {
	var aiTools []ai.Tool

	// Member-only tools included: memberCatalog decides who sees them.
	availableTools := registry.GetAvailableToolsAll()

	// Sort tool names for deterministic ordering. GetAvailableTools returns
	// a Go map whose iteration order is randomized per call; without this,
	// the tools array reshuffles every request and invalidates provider
	// prompt caches (the cached prefix includes the tools block).
	names := make([]string, 0, len(availableTools))
	for name := range availableTools {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		tool := availableTools[name]
		// A plugin's machinery (timer rounds, uploads) and the tools of an
		// on_demand plugin stay callable but are not sent.
		if l, ok := tool.(interface{ Listed() bool }); ok && !l.Listed() {
			continue
		}
		description := tool.Description()
		params := tool.Parameters()

		// Append per-action documentation.
		if adp, ok := tool.(types.ActionDocProvider); ok {
			docs := adp.GetActionDocs()
			if len(docs) > 0 {
				description += "\n\nAction details:"
				// Sort action names: docs is a map, and a random order here
				// changes the tools-array bytes across restarts, missing the
				// provider prompt cache for the tools prefix (conduit-oc3u).
				actions := make([]string, 0, len(docs))
				for action := range docs {
					actions = append(actions, action)
				}
				sort.Strings(actions)
				for _, action := range actions {
					doc := docs[action]
					description += fmt.Sprintf("\n[%s] %s", action, doc.Description)
					if len(doc.RequiredParams) > 0 {
						description += fmt.Sprintf(" Required: %s.", strings.Join(doc.RequiredParams, ", "))
					}
					if len(doc.OptionalParams) > 0 {
						description += fmt.Sprintf(" Optional: %s.", strings.Join(doc.OptionalParams, ", "))
					}
				}
			}
		}

		aiTool := ai.Tool{
			Name:        tool.Name(),
			Description: description,
			Parameters:  params,
		}
		// Multi-user phase 2: a tool's member variant (no owner action docs) for members' catalogs.
		if mtd, ok := tool.(types.MemberToolDefinition); ok {
			aiTool.MemberDescription = mtd.MemberDescription()
			aiTool.MemberParameters = mtd.MemberParameters()
		}
		if mhd, ok := tool.(types.MemberHomeToolDefinition); ok {
			aiTool.MemberHomeDescription = mhd.MemberHomeDescription()
		}
		if hd, ok := tool.(types.HouseholdToolDefinition); ok {
			aiTool.HouseholdDescription = hd.HouseholdDescription()
			aiTool.HouseholdParameters = hd.HouseholdParameters()
		}
		aiTools = append(aiTools, aiTool)
	}

	return aiTools
}
