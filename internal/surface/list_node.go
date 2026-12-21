package surface

import (
	"fmt"
	"math"
	"regexp"
	"strings"
)

// The list node is rows the user reads and, later, acts on: a mail list is
// one arrangement of it.
//
//	{"type": "list", "empty": "Inbox zero",
//	 "actions": [{"id": "archive", "label": "Archive", "icon": "archive", "tone": "ok", "effect": "remove"}],
//	 "trailing": ["archive"],
//	 "items": [{"id": "m1", "ref": "msg-0001", "title": "Acme Billing", "subtitle": "Invoice for January",
//	            "meta": "9:41", "unread": true, "detail": "The whole message, as markdown."}]}
//
// On the owner's home screen a row's actions can be run: the client sends
// surface_item_action and the gateway queues it (gateway/list_actions.go).
// An action names who handles it, exactly one of (list_handlers.go):
// `local: true` (the gateway applies the effect to the stored tile and
// nothing else runs), `mqtt` (the gateway publishes one message) or
// `chain` (the gateway runs a saved chain the owner allowed taps to run).
// None of them makes an agent turn. `urgency` is refused as an unknown
// field, and an action with no handler is refused, until actions handled
// by the agent exist.
// Everywhere else (a canvas, a pinned widget, a member's tile) the list is
// read-only and the actions are not offered.

// ListIcons are the names an action or a row of a list can carry as its
// icon. A closed list like WeatherIcons, and separate from it: these are
// things to do, not conditions. The client owns the artwork.
var ListIcons = []string{
	"archive", "trash", "clock", "bell", "flag", "envelope", "envelope-open", "reply",
	"pin", "check", "star", "folder", "mute", "eye", "more", "undo",
	// The bullets and signifiers of a journal (list_gestures.go).
	"bujo-task", "bujo-done", "bujo-migrated", "bujo-scheduled", "bujo-struck",
	"bujo-event", "bujo-note", "bujo-priority", "bujo-inspiration", "bujo-explore",
	// Change the row's text; drawn by clients that open sheets (list_sheet.go).
	"edit",
}

// ListEffects are what an action does to its row: remove takes the row out,
// keep leaves it marked as waiting, set writes row flags.
var ListEffects = []string{"remove", "keep", "set"}

// ListFlags are the row flags a `set` action may write.
var ListFlags = []string{"unread", "flagged"}

const (
	// ListMaxPerEdge is the most actions one side of a row shows.
	ListMaxPerEdge = 3
	// ListMaxRefLen bounds an item's ref.
	ListMaxRefLen = 200
)

// listRefPattern is the id-like alphabet of an item's ref: the agent's
// handle for the object behind the row (a message id). It is the one item
// field a handler will ever be given, so it carries no spaces, quotes,
// braces, slashes or wildcards.
var listRefPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:@=\-]{0,199}$`)

// ValidListRef reports whether s is usable as a list item's ref.
func ValidListRef(s string) bool { return listRefPattern.MatchString(s) }

// ListTitleMono is the one value of an item's `title_style`.
const ListTitleMono = "mono"

// listNodeSpec is the built-in "list" node (listed in specs).
var listNodeSpec = nodeSpec{props: map[string]propSpec{
	"actions": objects(false, map[string]propSpec{
		"id":        {kind: kindID, required: true},
		"label":     str(true),
		"icon":      enum(ListIcons...),
		"tone":      tone(),
		"effect":    enum(ListEffects...),
		"set":       {kind: kindListFlags},
		"alt_label": str(false),
		"alt_icon":  enum(ListIcons...),
		"confirm":   str(false),
		"local":     boolean(),
		"undo":      boolean(),
		"mqtt":      {kind: kindListMQTT},
		"chain":     {kind: kindListChain},
		"plugin":    {kind: kindListPlugin},
		"agent":     boolean(),
		"urgency":   enum(ListUrgencies...),
		// The row's icon while a keep waits, and the choices the user is
		// given after the gesture (list_gestures.go).
		"pending_icon": enum(ListIcons...),
		"options":      {kind: kindListOptions},
		// A line of text the user is asked for first (list_input.go).
		"input": {kind: kindListInput},
		// Fields the user fills in first, for a `plugin` call
		// (action_form.go).
		"form": {kind: kindForm},
	}),
	"leading":  {kind: kindStrings},
	"trailing": {kind: kindStrings},
	// Action ids offered when a row is held, beside its sides, and the
	// stops of the row's slider in order (list_gestures.go).
	"menu":   {kind: kindStrings},
	"slider": {kind: kindStrings},
	// A line the user types into under the rows (list_input.go).
	"compose": {kind: kindListCompose},
	"items": objects(true, map[string]propSpec{
		"id":    {kind: kindID, required: true},
		"title": str(true),
		// "mono": the title is board text, drawn in the monospaced face.
		"title_style": enum(ListTitleMono),
		"subtitle":    str(false),
		"preview":     str(false),
		"meta":        str(false),
		"unread":      boolean(),
		"flagged":     boolean(),
		"badge":       str(false),
		"icon":        enum(ListItemIcons...),
		"tone":        tone(),
		"href":        link(false),
		"detail":      longText(false),
		"ref":         {kind: kindListRef},
		"leading":     {kind: kindStrings},
		"trailing":    {kind: kindStrings},
		// A journal row (list_gestures.go): marks before the icon, a line
		// through the title, a nesting depth, the action a tap on the icon
		// runs, and the row's own hold menu.
		"signifiers": {kind: kindListIcons},
		"struck":     boolean(),
		"indent":     intRng(0, ListMaxIndent),
		"tap":        {kind: kindID},
		"menu":       {kind: kindStrings},
		// The sheet a tap on the row opens, in a plugin's tile, and the
		// text an action's input starts with (list_sheet.go).
		"sheet":      {kind: kindListSheet},
		"input_text": {kind: kindListInputText},
		// A thumbnail and two short columns (rich_nodes.go).
		"image":        listImageProp,
		"lead":         str(false),
		"value":        str(false),
		"value_detail": str(false),
		// A bar of parts with marks across it (bars_nodes.go).
		"bar": listBarProp,
	}),
	"empty":    str(false),
	"max_rows": rng(false, 1, 50),
	// Smaller row thumbnails (compact_nodes.go).
	"image_size": enum(ListImageSmall),
	// What each agent-handled action means, in the agent's own words: it
	// is given back when the waiting actions are handed over.
	"action_instructions": longText(false),
}}

// ListUrgencies are the values of an agent action's `urgency`: how long a
// swipe may wait before the agent is run for it. A deadline, not a
// priority.
var ListUrgencies = []string{ListUrgencyNow, ListUrgencySoon, ListUrgencyLazy}

const (
	ListUrgencyNow  = "now"
	ListUrgencySoon = "soon"
	ListUrgencyLazy = "lazy"
)

// MaxListActionInstructions bounds a list's action_instructions.
const MaxListActionInstructions = 2000

// validateListFlags checks an action's `set`: an object of row flags, each
// true or false, at least one.
func validateListFlags(val interface{}, path string) error {
	obj, ok := val.(map[string]interface{})
	if !ok {
		return verr(path, "must be an object of row flags, such as {\"unread\": false}")
	}
	if len(obj) == 0 {
		return verr(path, "names no flag (one or both of: unread, flagged)")
	}
	for k, v := range obj {
		if !contains(ListFlags, k) {
			return verr(path+"."+k, "unknown flag (allowed: unread, flagged)")
		}
		if _, ok := v.(bool); !ok {
			return verr(path+"."+k, "must be true or false")
		}
	}
	return nil
}

func validateListRef(val interface{}, path string) error {
	s, ok := val.(string)
	if !ok || !ValidListRef(s) {
		return verr(path, "must be an id of up to %d characters: letters, digits and _ . : @ = -, starting with a letter or digit", ListMaxRefLen)
	}
	return nil
}

// validateList checks what the per-property kinds cannot: ids are unique,
// every swipe id names a declared action, a side shows at most
// ListMaxPerEdge, `set` goes with effect set and only with it, and
// max_rows is a whole number, every action has a handler, and a list with
// actions has an id (a swipe names its list by it). The node's properties
// have passed their own kinds by now.
func validateList(n Node, path string) error {
	if f, ok := asNumber(n["max_rows"]); ok && f != math.Trunc(f) {
		return verr(path+".max_rows", "must be a whole number")
	}
	declared := map[string]struct{}{}
	var usesRef []string // actions whose mqtt binding names {{item.ref}}
	actions, _ := n["actions"].([]interface{})
	if len(actions) > 0 {
		if id, _ := n["id"].(string); !ValidID(id) {
			return verr(path+".id", "is required on a list with actions: a swipe names its list by it")
		}
	}
	if _, has := n["compose"]; has {
		if id, _ := n["id"].(string); !ValidID(id) {
			return verr(path+".id", "is required on a list with a compose line")
		}
	}
	for i, raw := range actions {
		a, _ := raw.(map[string]interface{})
		apath := fmt.Sprintf("%s.actions[%d]", path, i)
		id, _ := a["id"].(string)
		if _, dup := declared[id]; dup {
			return verr(apath+".id", "duplicate action id %q", id)
		}
		declared[id] = struct{}{}
		local, _ := a["local"].(bool)
		_, hasMQTT := a["mqtt"]
		_, hasChain := a["chain"]
		_, hasPlugin := a["plugin"]
		byAgent, _ := a["agent"].(bool)
		handlers := 0
		for _, on := range []bool{local, hasMQTT, hasChain, byAgent, hasPlugin} {
			if on {
				handlers++
			}
		}
		switch {
		case handlers == 0:
			return verr(apath, "needs a handler, one of: `agent: true` (you are run for it, with no step by the owner), `local: true` (the gateway applies the effect itself), `mqtt` {topic, payload}, or `chain` (a saved chain the owner approved)")
		case handlers > 1:
			return verr(apath, "has more than one handler: give exactly one of `agent: true`, `local: true`, `mqtt` and `chain` (or `plugin`, in a plugin's tile)")
		}
		if err := validateActionInput(a, apath); err != nil {
			return err
		}
		if err := validateFormUse(a, apath); err != nil {
			return err
		}
		if _, has := a["urgency"]; has && !byAgent {
			return verr(apath+".urgency", "is only for an action with `agent: true`")
		}
		if b := listActionMQTT(a); b != nil && (strings.Contains(b.Topic, "{{item.ref}}") || strings.Contains(b.Payload, "{{item.ref}}")) {
			usesRef = append(usesRef, id)
		} else if c := listActionPlugin(a); c != nil && c.usesRef() {
			usesRef = append(usesRef, id)
		}
		effect, _ := a["effect"].(string)
		_, hasSet := a["set"]
		switch {
		case effect == "set" && !hasSet:
			return verr(apath+".set", "is required when effect is \"set\"")
		case effect != "set" && hasSet:
			return verr(apath+".set", "is only for effect \"set\"")
		}
		if effect != "set" {
			for _, k := range []string{"alt_label", "alt_icon"} {
				if _, present := a[k]; present {
					return verr(apath+"."+k, "is only for effect \"set\"")
				}
			}
		}
	}
	edges := func(obj map[string]interface{}, opath string) error {
		for _, side := range []string{"leading", "trailing"} {
			ids, present := obj[side].([]interface{})
			if !present {
				continue
			}
			if len(ids) > ListMaxPerEdge {
				return verr(opath+"."+side, "has %d actions, a side shows at most %d", len(ids), ListMaxPerEdge)
			}
			seen := map[string]struct{}{}
			for j, x := range ids {
				id, _ := x.(string)
				ipath := fmt.Sprintf("%s.%s[%d]", opath, side, j)
				if _, ok := declared[id]; !ok {
					return verr(ipath, "names no action in `actions`: %q", id)
				}
				if _, dup := seen[id]; dup {
					return verr(ipath, "names %q twice", id)
				}
				seen[id] = struct{}{}
			}
		}
		return nil
	}
	if err := edges(n, path); err != nil {
		return err
	}
	if err := validateListGestures(n, path, declared); err != nil {
		return err
	}
	if text, _ := n["action_instructions"].(string); len([]rune(text)) > MaxListActionInstructions {
		return verr(path+".action_instructions", "is longer than %d characters", MaxListActionInstructions)
	}
	seen := map[string]struct{}{}
	items, _ := n["items"].([]interface{})
	for i, raw := range items {
		it, _ := raw.(map[string]interface{})
		ipath := fmt.Sprintf("%s.items[%d]", path, i)
		id, _ := it["id"].(string)
		if _, dup := seen[id]; dup {
			return verr(ipath+".id", "duplicate item id %q", id)
		}
		seen[id] = struct{}{}
		if err := edges(it, ipath); err != nil {
			return err
		}
		if err := validateItemGestures(it, ipath, declared); err != nil {
			return err
		}
		if err := validateRichItem(it, ipath); err != nil {
			return err
		}
		if err := validateListBar(it, ipath); err != nil {
			return err
		}
		if _, hasRef := it["ref"]; !hasRef && len(usesRef) > 0 {
			return verr(ipath+".ref", "is required: action %q uses {{item.ref}}", usesRef[0])
		}
	}
	return nil
}
