package core

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"conduit/internal/principal"
	"conduit/internal/tools/types"
)

// NotesTool is a household member's private notes and profile (multi-user
// design 5.3, phase 2). It is member-only (principal.MemberOnly): the
// owner's notes are the workspace memory files. Every call resolves the
// member's own store from the turn's principal (ToolServices.For); a note
// is named, never addressed by path, so no argument can reach a file
// outside <data_dir>/members/<id>/.
type NotesTool struct {
	services *types.ToolServices
}

// NewNotesTool creates the Notes tool.
func NewNotesTool(services *types.ToolServices) *NotesTool {
	return &NotesTool{services: services}
}

func (t *NotesTool) Name() string { return "Notes" }

func (t *NotesTool) Description() string {
	return `Private notes and profile of the person you are talking with. Only they can read them; they persist between conversations.

Actions:
- list: names and sizes of the notes
- read: one note by name
- write: replace (or create) a note with text
- append: add text to the end of a note (creates it)
- delete: remove a note
- search: notes containing any of the query's words, with a snippet
- get_profile: the person's profile (who they are, preferences); it is also shown in your instructions
- set_profile: replace the profile with text ("" clears it)

A name is a short plain word or phrase (letters, digits, '-' and '_'), never a path. Write things down only when the person asks you to remember them or clearly wants them kept. Notes and the profile have size limits; a refused write says which.`
}

var notesActions = []string{"list", "read", "write", "append", "delete", "search", "get_profile", "set_profile"}

func (t *NotesTool) Parameters() map[string]interface{} {
	return map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"action": map[string]interface{}{"type": "string", "enum": notesActions},
			"name":   map[string]interface{}{"type": "string", "description": "Note name (read, write, append, delete), e.g. \"groceries\""},
			"text":   map[string]interface{}{"type": "string", "description": "Text to write or append, or the new profile (set_profile)"},
			"query":  map[string]interface{}{"type": "string", "description": "Words to search for (search)"},
			"limit":  map[string]interface{}{"type": "integer", "description": "Maximum search results (default 10)"},
		},
		"required": []string{"action"},
	}
}

func notesFailure(msg string) *types.ToolResult {
	return &types.ToolResult{Success: false, Error: msg}
}

func (t *NotesTool) Execute(ctx context.Context, args map[string]interface{}) (*types.ToolResult, error) {
	p, _ := principal.From(ctx)
	if !p.IsMember() {
		return notesFailure("Notes are only available in a household member's conversation"), nil
	}
	notes := t.services.For(p).Notes
	if notes == nil {
		return notesFailure("notes are not available for this account right now"), nil
	}
	action, _ := args["action"].(string)
	name, _ := args["name"].(string)
	text, hasText := args["text"].(string)
	switch action {
	case "list":
		list, err := notes.List(ctx)
		if err != nil {
			return notesFailure(err.Error()), nil
		}
		if len(list) == 0 {
			return &types.ToolResult{Success: true, Content: "No notes yet."}, nil
		}
		raw, _ := json.Marshal(list)
		return &types.ToolResult{Success: true, Content: string(raw)}, nil
	case "read":
		body, err := notes.Read(ctx, name)
		if err != nil {
			return notesFailure(err.Error()), nil
		}
		return &types.ToolResult{Success: true, Content: body}, nil
	case "write", "append":
		if !hasText {
			return notesFailure("text is required for " + action), nil
		}
		var n int
		var err error
		if action == "write" {
			n, err = notes.Write(ctx, name, text)
		} else {
			n, err = notes.Append(ctx, name, text)
		}
		if err != nil {
			return notesFailure(err.Error()), nil
		}
		return &types.ToolResult{Success: true, Content: fmt.Sprintf("Saved note %q (%d bytes).", strings.TrimSpace(name), n)}, nil
	case "delete":
		if err := notes.Delete(ctx, name); err != nil {
			return notesFailure(err.Error()), nil
		}
		return &types.ToolResult{Success: true, Content: fmt.Sprintf("Deleted note %q.", strings.TrimSpace(name))}, nil
	case "search":
		query, _ := args["query"].(string)
		if strings.TrimSpace(query) == "" {
			return notesFailure("query is required for search"), nil
		}
		limit := 10
		if l, ok := args["limit"].(float64); ok && l > 0 {
			limit = int(l)
		}
		hits, err := notes.Search(ctx, query, limit)
		if err != nil {
			return notesFailure(err.Error()), nil
		}
		if len(hits) == 0 {
			return &types.ToolResult{Success: true, Content: "No notes match."}, nil
		}
		raw, _ := json.Marshal(hits)
		return &types.ToolResult{Success: true, Content: string(raw)}, nil
	case "get_profile":
		body, err := notes.Profile(ctx)
		if err != nil {
			return notesFailure(err.Error()), nil
		}
		if body == "" {
			return &types.ToolResult{Success: true, Content: "No profile yet."}, nil
		}
		return &types.ToolResult{Success: true, Content: body}, nil
	case "set_profile":
		if !hasText {
			return notesFailure("text is required for set_profile"), nil
		}
		n, err := notes.SetProfile(ctx, text)
		if err != nil {
			return notesFailure(err.Error()), nil
		}
		if n == 0 {
			return &types.ToolResult{Success: true, Content: "Profile cleared."}, nil
		}
		return &types.ToolResult{Success: true, Content: fmt.Sprintf("Profile saved (%d bytes).", n)}, nil
	case "":
		return notesFailure("action is required"), nil
	}
	return notesFailure(fmt.Sprintf("unknown action: %s (use %s)", action, strings.Join(notesActions, ", "))), nil
}

// SelfTest implements types.SelfTester. The tool has no store of its own:
// a member's store is resolved per call.
func (t *NotesTool) SelfTest(ctx context.Context, opts *types.SelfTestOptions) *types.SelfTestResult {
	start := time.Now()
	res := &types.SelfTestResult{Status: types.SelfTestStatusOK, Capabilities: notesActions, TestedAt: start}
	dep := types.DependencyStatus{Name: "MemberStores", Required: true, Available: t.services != nil && t.services.Members != nil}
	if dep.Available {
		dep.Status = "available"
		res.Message = "Notes are available in household members' conversations"
	} else {
		// Degraded, not failed: the tool is member-only and harmless
		// without stores (every call is refused); nothing is broken for
		// the owner.
		dep.Status = "not_configured"
		res.Status = types.SelfTestStatusDegraded
		res.Message = "no member stores are wired: Notes refuses every call"
		res.UnavailableCapabilities = notesActions
		res.Capabilities = nil
	}
	res.Dependencies = []types.DependencyStatus{dep}
	res.TestDuration = time.Since(start)
	return res
}
