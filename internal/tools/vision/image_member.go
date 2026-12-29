package vision

import (
	"context"
	"strings"

	toolargs "conduit/internal/tools/args"
	"conduit/internal/tools/types"
)

// A member's Image tool looks at pictures the member sent, by the id in
// the message, and at nothing else: no paths, addresses or data.

// MemberDescription implements types.MemberToolDefinition.
func (t *ImageTool) MemberDescription() string {
	return "Look again at a picture the user sent in this chat: read its text, find something in it."
}

// MemberParameters implements types.MemberToolDefinition.
func (t *ImageTool) MemberParameters() map[string]interface{} {
	return map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"image": map[string]interface{}{
				"type":        "string",
				"description": "The id in \"[Attached image: ..., id ...]\"",
			},
			"prompt": map[string]interface{}{
				"type":        "string",
				"description": "What to find out, e.g. \"Transcribe the text\"",
			},
		},
		"required": []string{"image"},
	}
}

func (t *ImageTool) executeMember(ctx context.Context, args map[string]interface{}) *types.ToolResult {
	fail := func(why string) *types.ToolResult { return &types.ToolResult{Error: why} }
	view := t.services.ForContext(ctx)
	if view.Photos == nil || t.services.Vision == nil {
		return fail("pictures cannot be looked at here")
	}
	data, mediaType, err := view.Photos.Photo(ctx, strings.TrimSpace(toolargs.GetString(args, "image", "")))
	if err != nil {
		return fail(err.Error())
	}
	text, err := t.services.Vision.AnalyzeImage(ctx, data, mediaType, toolargs.GetString(args, "prompt", ""))
	if err != nil {
		return fail("the picture could not be looked at just now")
	}
	return &types.ToolResult{Success: true, Content: text}
}
