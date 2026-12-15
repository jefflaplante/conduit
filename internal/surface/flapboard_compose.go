package surface

import (
	"fmt"
	"math"
	"strings"
)

// A flapboard's `compose` (docs/plugins.md): a field under the board of a
// plugin's tile in which the owner writes a message, and up to four
// buttons that give what they wrote to one of the plugin's tools.
//
//	{"type": "flapboard", "id": "draft", "rows": 3, "cols": 15, "cells": [...],
//	 "compose": {"placeholder": "Write a message", "text": "DINNER AT 7", "align": "center", "rev": 12,
//	   "actions": [
//	     {"id": "send", "label": "Send", "style": "primary",
//	      "plugin": {"tool": "send", "args": {"text": "{{input.text}}", "align": "{{input.align}}"}}},
//	     {"id": "save", "label": "Save",
//	      "plugin": {"tool": "saved_add", "args": {"text": "{{input.text}}"}}}]}}
//
// `text` and `align` are the draft as the plugin holds it and `rev` its
// revision: the client keeps what the user is typing to itself and takes
// the plugin's draft again only when `rev` changes. A button sends
// surface_board_action with the text and the alignment; the gateway cleans
// the text (CleanBoardInput), fills it in as {{input.text}} and the
// alignment as {{input.align}}, and queues the call like a list's compose
// line: once, with no undo window, judged by the tool policy as a tap. How
// it stands is the item state of the row ComposeItemID of the node.
//
// Only in a plugin's tile, like every `plugin` call. A client that did not
// declare surface.flap.v1 is sent the board as text, without the field.

const (
	// FlapComposeMaxActions is the most buttons under a compose field.
	FlapComposeMaxActions = 4
	// FlapAlignVar is the template of the alignment the user chose.
	FlapAlignVar = "input.align"

	FlapAlignLeft   = "left"
	FlapAlignCenter = "center"

	FlapStylePrimary = "primary"
	FlapStylePlain   = "plain"

	// flapMaxRev bounds `rev`: a whole number a client can hold exactly.
	flapMaxRev = 1 << 53
)

// FlapAligns are the values of a compose field's `align`.
var FlapAligns = []string{FlapAlignLeft, FlapAlignCenter}

// boardLineBreak is how a line break is given to a plugin: the two
// characters, backslash and n. The text is one argument on one line.
const boardLineBreak = `\n`

// CleanBoardInput is a message typed under a board as a plugin is given
// it: each line cleaned like a typed line (CleanListInput), lines at the
// end that are empty dropped, and the rest joined with the two characters
// `\n`. ok is false when nothing is left or it is longer than ListMaxInput
// characters.
func CleanBoardInput(s string) (string, bool) {
	s = strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		// An empty line is kept: it is a blank row of the board.
		lines[i], _ = CleanListInput(line)
	}
	for len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	out := strings.Join(lines, boardLineBreak)
	if strings.TrimSpace(strings.ReplaceAll(out, boardLineBreak, "")) == "" || len([]rune(out)) > ListMaxInput {
		return "", false
	}
	return out, true
}

// validateFlapCompose checks a flapboard's `compose`.
func validateFlapCompose(val interface{}, path string) error {
	obj, ok := val.(map[string]interface{})
	if !ok {
		return verr(path, `must be an object {"placeholder": ..., "text": ..., "align": ..., "rev": ..., "actions": [...]}`)
	}
	for k := range obj {
		switch k {
		case "placeholder", "text", "align", "rev", "actions":
		default:
			return verr(path+"."+k, "unknown field (allowed: placeholder, text, align, rev, actions)")
		}
	}
	if err := validatePlaceholder(obj, path); err != nil {
		return err
	}
	if raw, has := obj["text"]; has {
		if s, ok := raw.(string); !ok || len([]rune(s)) > ListMaxInput {
			return verr(path+".text", "must be a string of up to %d characters", ListMaxInput)
		}
	}
	if raw, has := obj["align"]; has {
		if s, _ := raw.(string); !contains(FlapAligns, s) {
			return verr(path+".align", "must be one of: %s", strings.Join(FlapAligns, ", "))
		}
	}
	if raw, has := obj["rev"]; has {
		if f, ok := asNumber(raw); !ok || f != math.Trunc(f) || f < 0 || f > flapMaxRev {
			return verr(path+".rev", "must be a whole number, 0 or more")
		}
	}
	actions, ok := obj["actions"].([]interface{})
	if !ok || len(actions) == 0 || len(actions) > FlapComposeMaxActions {
		return verr(path+".actions", "must be 1 to %d actions", FlapComposeMaxActions)
	}
	seen := map[string]bool{}
	for i, raw := range actions {
		apath := fmt.Sprintf("%s.actions[%d]", path, i)
		a, ok := raw.(map[string]interface{})
		if !ok {
			return verr(apath, "must be an object")
		}
		for k := range a {
			switch k {
			case "id", "label", "style", "confirm", "form", "plugin":
			default:
				return verr(apath+"."+k, "unknown field (allowed: id, label, style, confirm, form, plugin)")
			}
		}
		id, _ := a["id"].(string)
		if !ValidID(id) {
			return verr(apath+".id", "is required: an id")
		}
		if seen[id] {
			return verr(apath+".id", "duplicate action id %q", id)
		}
		seen[id] = true
		if label, _ := a["label"].(string); label == "" || len([]rune(label)) > FormMaxLabel {
			return verr(apath+".label", "is required, up to %d characters", FormMaxLabel)
		}
		if raw, has := a["style"]; has {
			if s, _ := raw.(string); s != FlapStylePrimary && s != FlapStylePlain {
				return verr(apath+".style", "must be %s or %s", FlapStylePrimary, FlapStylePlain)
			}
		}
		if raw, has := a["confirm"]; has {
			if s, ok := raw.(string); !ok || s == "" || len([]rune(s)) > 200 {
				return verr(apath+".confirm", "must be a string of up to 200 characters")
			}
		}
		if raw, has := a["form"]; has {
			if err := validateForm(raw, apath+".form"); err != nil {
				return err
			}
		}
		raw, has := a["plugin"]
		if !has {
			return verr(apath+".plugin", "is required: the tool the message is given to")
		}
		if err := validateListPlugin(raw, apath+".plugin"); err != nil {
			return err
		}
		if row, _ := argsUse(raw); row {
			return verr(apath+".plugin.args", "may not use {{item.id}} or {{item.ref}}: a board has no rows")
		}
		if err := validateFormUse(a, apath); err != nil {
			return err
		}
	}
	return nil
}

// flapComposeActions is the actions of a flapboard node's compose.
func flapComposeActions(n Node) []map[string]interface{} {
	compose, _ := n["compose"].(map[string]interface{})
	list, _ := compose["actions"].([]interface{})
	var out []map[string]interface{}
	for _, raw := range list {
		if a, ok := raw.(map[string]interface{}); ok {
			out = append(out, a)
		}
	}
	return out
}

// FlapComposeAction is one button under a board's compose field.
type FlapComposeAction struct {
	ID     string
	Plugin ListPluginCall
	Form   []FormField
	// UsesText: an argument takes what was typed, so the action needs it.
	UsesText bool
}

// findFlapboard is the flapboard node with the id under root.
func findFlapboard(n Node, nodeID string, depth int) (Node, bool) {
	if n == nil || depth > 64 {
		return nil, false
	}
	if t, _ := n["type"].(string); t == "flapboard" {
		if id, _ := n["id"].(string); id == nodeID {
			return n, true
		}
	}
	kids, _ := n["children"].([]interface{})
	for _, k := range kids {
		if child, ok := k.(map[string]interface{}); ok {
			if found, ok := findFlapboard(child, nodeID, depth+1); ok {
				return found, true
			}
		}
	}
	return nil, false
}

// HomeFlapAction looks up the compose action actionID of the flapboard
// nodeID under root. code is empty when it is there, otherwise why not.
func HomeFlapAction(root Node, nodeID, actionID string) (FlapComposeAction, string) {
	board, ok := findFlapboard(root, nodeID, 0)
	if !ok {
		return FlapComposeAction{}, ItemCodeUnknownItem
	}
	for _, a := range flapComposeActions(board) {
		if id, _ := a["id"].(string); id != actionID {
			continue
		}
		call := listActionPlugin(a)
		if call == nil {
			break
		}
		_, uses := argsUse(a["plugin"])
		return FlapComposeAction{ID: actionID, Plugin: *call, Form: formFields(a), UsesText: uses}, ""
	}
	return FlapComposeAction{}, ItemCodeUnknownAction
}

// ExpandFlapAction is a compose action's arguments with the typed text and
// the form's values (both already cleaned), the alignment and the op id
// filled in.
func ExpandFlapAction(a FlapComposeAction, text, align, opID string, form map[string]string) map[string]interface{} {
	return expandArgs(a.Plugin.Args, form, ListInputVar, text, FlapAlignVar, align, "op_id", opID)
}
