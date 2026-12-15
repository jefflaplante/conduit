package surface

import "sort"

// What the user's actions on the rows of a list have done, as the gateway
// keeps it beside the tile (gateway/list_actions.go). The tile the agent
// put is never rewritten to say a row is waiting: the state of a row is an
// overlay, sent with the tile and applied by the client. So the agent can
// put the list again straight from its source, and a row the user swiped
// away does not come back.

// OpItemState is the home-scope op that carries one row's state after it
// changed: widget_id, node_id, item_id and state. It is on the home
// revision sequence and goes to clients that declared surface.list.v1.
const OpItemState = "item.state"

// ItemState is the overlay of one row of a list on a home tile. The zero
// value means the row is as the tile has it.
type ItemState struct {
	// WidgetID, NodeID and ItemID name the row in a list of states
	// (snapshot, widget.put). On an item.state op the op carries them.
	WidgetID string `json:"widget_id,omitempty"`
	NodeID   string `json:"node_id,omitempty"`
	ItemID   string `json:"item_id,omitempty"`
	// Hidden: the row is not shown (a remove is waiting or was done).
	Hidden bool `json:"hidden,omitempty"`
	// Flags are row flags (unread, flagged) to show instead of the tile's.
	Flags map[string]bool `json:"flags,omitempty"`
	// Pending is the id of the action the row waits on (a keep).
	Pending string `json:"pending,omitempty"`
	// Failed is the id of the action that failed on the row, and Reason a
	// short generic sentence. OpID is that action's op.
	Failed string `json:"failed,omitempty"`
	Reason string `json:"reason,omitempty"`
	OpID   string `json:"op_id,omitempty"`
	// Done is the id of the action that was carried out on the row and
	// left it in view, and Note what the agent said it did (may be empty).
	// OpID is then that action's op. Never set together with Failed.
	Done string `json:"done,omitempty"`
	Note string `json:"note,omitempty"`
	// Commit, on an item.state op only: the gateway wrote Hidden or Flags
	// into the stored tile, and the client does the same to its copy (takes
	// the row out, sets the flags) without being sent the tile again.
	Commit bool `json:"commit,omitempty"`
}

// Empty reports whether the row has no overlay.
func (s ItemState) Empty() bool {
	return !s.Hidden && len(s.Flags) == 0 && s.Pending == "" && s.Failed == "" && s.Done == ""
}

// Item entry states, as stored.
const (
	ItemQueued    = "queued"
	ItemClaimed   = "claimed"
	ItemDone      = "done"
	ItemFailed    = "failed"
	ItemCancelled = "cancelled"
)

// ItemEntry is what the overlay needs of one queued action.
type ItemEntry struct {
	OpID   string
	Action string
	Effect string          // remove, keep, set
	Flags  map[string]bool // for set: the flags it writes
	State  string
	Reason string // for failed
	// Wait: the entry waits for the agent, which may take a while, so a
	// row that stays in view is marked as waiting.
	Wait bool
	// Outcome: when done, the row says so (Done) with Note, until the entry
	// is settled. For actions that leave the row in view and were carried
	// out away from it, so nothing else on the row shows they ran.
	Outcome bool
	Note    string
}

// ComposeItemState is the overlay of one row given its entries that still
// count (not cancelled, not settled), oldest first. A waiting or finished
// remove hides the row, a set shows its flags, a waiting keep marks the
// row, and a failure marks it failed with the reason. The outcome of a
// finished action (Done, Note) is shown until a later action on the row
// waits or fails.
func ComposeItemState(entries []ItemEntry) ItemState {
	var out ItemState
	for _, e := range entries {
		switch e.State {
		case ItemQueued, ItemClaimed:
			if out.Done != "" {
				out.Done, out.Note, out.OpID = "", "", ""
			}
			switch e.Effect {
			case "remove":
				out.Hidden = true
			case "set":
				out.Flags = mergeFlags(out.Flags, e.Flags)
				if e.Wait {
					out.Pending = e.Action
				}
			default:
				out.Pending = e.Action
			}
		case ItemDone:
			switch e.Effect {
			case "remove":
				out.Hidden = true
			case "set":
				out.Flags = mergeFlags(out.Flags, e.Flags)
			}
			if e.Outcome && e.Effect != "remove" {
				out.Done, out.Note, out.OpID = e.Action, e.Note, e.OpID
				out.Failed, out.Reason = "", ""
			}
		case ItemFailed:
			out.Failed, out.Reason, out.OpID = e.Action, e.Reason, e.OpID
			out.Done, out.Note = "", ""
		}
	}
	return out
}

func mergeFlags(into, from map[string]bool) map[string]bool {
	if len(from) == 0 {
		return into
	}
	out := make(map[string]bool, len(into)+len(from))
	for k, v := range into {
		out[k] = v
	}
	for k, v := range from {
		out[k] = v
	}
	return out
}

// Refusal codes of a row action (surface_item_result.code).
const (
	ItemCodeUnknownItem   = "unknown_item"
	ItemCodeUnknownAction = "unknown_action"
	ItemCodeNotOffered    = "not_offered"
)

// ListActionDecl is one action as a row offers it right now.
type ListActionDecl struct {
	ID     string
	Effect string
	// Flags are what a set writes on this row: the action's `set`, or the
	// opposite values when the row already has exactly those (the action
	// is then offered as its opposite, see alt_label).
	Flags map[string]bool
	Local bool
	// Undo is false when the action opted out of the undo window.
	Undo bool
	// Input is true when the action asks the user for a line of text
	// first (list_input.go); InputText is that text, cleaned, set by the
	// gateway once it has it.
	Input     bool
	InputText string
	// Form is the fields the action asks for first (action_form.go), and
	// FormValues what the user gave, cleaned, set by the gateway.
	Form       []FormField
	FormValues map[string]string
	// Ref is the row's ref.
	Ref string
	// MQTT is the action's publish with its templates as written, and
	// Chain the saved chain it runs. At most one is set; neither with Local.
	MQTT  *MQTTBinding
	Chain string
	// Plugin is the plugin tool the action calls, with its templates as
	// written (only in a plugin's tile, list_plugin.go).
	Plugin *ListPluginCall
	// Options are the choices the user is given after the gesture
	// (list_gestures.go); Choose lays the picked one over Plugin.
	Options []ListOption
	// Agent: the action waits for the agent (gateway/list_actions_agent.go),
	// and Urgency is how long it may wait: now, soon or lazy.
	Agent   bool
	Urgency string
}

// findList returns the list node with id nodeID under n.
func findList(n Node, nodeID string, depth int) (Node, bool) {
	if n == nil || depth > 64 {
		return nil, false
	}
	if t, _ := n["type"].(string); t == "list" {
		if id, _ := n["id"].(string); id == nodeID {
			return n, true
		}
	}
	kids, _ := n["children"].([]interface{})
	for _, k := range kids {
		if child, ok := k.(map[string]interface{}); ok {
			if found, ok := findList(child, nodeID, depth+1); ok {
				return found, true
			}
		}
	}
	return nil, false
}

func listItem(list Node, itemID string) (map[string]interface{}, int) {
	items, _ := list["items"].([]interface{})
	for i, raw := range items {
		if it, ok := raw.(map[string]interface{}); ok {
			if id, _ := it["id"].(string); id == itemID {
				return it, i
			}
		}
	}
	return nil, -1
}

func stringsOf(v interface{}) ([]string, bool) {
	raw, ok := v.([]interface{})
	if !ok {
		return nil, false
	}
	out := make([]string, 0, len(raw))
	for _, x := range raw {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out, true
}

// listSide is the action ids a list shows on one side. A list that
// declares actions and names neither side would offer none of them, on no
// client: its first ListMaxPerEdge actions are then on the trailing side,
// in the order declared. Clients apply the same rule.
func listSide(list map[string]interface{}, side string) []string {
	if ids, ok := stringsOf(list[side]); ok {
		return ids
	}
	if _, other := list["leading"]; other {
		return nil
	}
	if _, other := list["trailing"]; other || side != "trailing" {
		return nil
	}
	var ids []string
	actions, _ := list["actions"].([]interface{})
	for _, raw := range actions {
		a, _ := raw.(map[string]interface{})
		if id, _ := a["id"].(string); id != "" && len(ids) < ListMaxPerEdge {
			ids = append(ids, id)
		}
	}
	return ids
}

// ListAction looks up actionID as the row itemID of the list nodeID under
// root offers it. shown are the row's flags as the user sees them (the
// overlay's, where it has any); nil means the tile's own. code is empty
// when the action is offered, otherwise why not.
func ListAction(root Node, nodeID, itemID, actionID string, shown map[string]bool) (decl ListActionDecl, code string) {
	list, ok := findList(root, nodeID, 0)
	if !ok {
		return decl, ItemCodeUnknownItem
	}
	item, _ := listItem(list, itemID)
	if item == nil {
		return decl, ItemCodeUnknownItem
	}
	var action map[string]interface{}
	actions, _ := list["actions"].([]interface{})
	for _, raw := range actions {
		if a, ok := raw.(map[string]interface{}); ok {
			if id, _ := a["id"].(string); id == actionID {
				action = a
			}
		}
	}
	if action == nil {
		return decl, ItemCodeUnknownAction
	}
	offered := rowOffers(list, item, actionID)
	if !offered {
		return decl, ItemCodeNotOffered
	}
	decl.ID = actionID
	decl.Effect, _ = action["effect"].(string)
	if decl.Effect == "" {
		decl.Effect = "keep"
	}
	decl.Local, _ = action["local"].(bool)
	decl.Undo = true
	if undo, ok := action["undo"].(bool); ok {
		decl.Undo = undo
	}
	decl.Ref, _ = item["ref"].(string)
	decl.MQTT = listActionMQTT(action)
	decl.Chain, _ = action["chain"].(string)
	decl.Plugin = listActionPlugin(action)
	decl.Options = listOptions(action["options"])
	_, decl.Input = action["input"]
	decl.Form = formFields(action)
	if decl.Agent, _ = action["agent"].(bool); decl.Agent {
		if decl.Urgency, _ = action["urgency"].(string); decl.Urgency == "" {
			decl.Urgency = ListUrgencySoon
		}
	}
	if decl.Effect == "set" {
		set, _ := action["set"].(map[string]interface{})
		current := map[string]bool{}
		for _, f := range ListFlags {
			current[f], _ = item[f].(bool)
		}
		for k, v := range shown {
			current[k] = v
		}
		alreadySo := len(set) > 0
		flags := map[string]bool{}
		for k, v := range set {
			b, _ := v.(bool)
			flags[k] = b
			if current[k] != b {
				alreadySo = false
			}
		}
		if alreadySo {
			for k, v := range flags {
				flags[k] = !v
			}
		}
		decl.Flags = flags
	}
	return decl, ""
}

// ListRow is one row of a list as the tile has it: whether it is there,
// and its flags.
type ListRow struct {
	Present bool
	Flags   map[string]bool
	// Title and Subtitle are the row's own text, written by whoever put
	// the tile.
	Title, Subtitle string
}

// ListRowOf reports the row itemID of the list nodeID under root.
func ListRowOf(root Node, nodeID, itemID string) ListRow {
	list, ok := findList(root, nodeID, 0)
	if !ok {
		return ListRow{}
	}
	item, _ := listItem(list, itemID)
	if item == nil {
		return ListRow{}
	}
	row := ListRow{Present: true, Flags: map[string]bool{}}
	row.Title, _ = item["title"].(string)
	row.Subtitle, _ = item["subtitle"].(string)
	for _, f := range ListFlags {
		row.Flags[f], _ = item[f].(bool)
	}
	return row
}

// applyListEffect returns root with the effect written into the row:
// remove takes it out, set writes flags. changed is false when there was
// nothing to do (no such row, a keep, flags already so). root itself is
// not modified.
func applyListEffect(root Node, nodeID, itemID, effect string, flags map[string]bool) (Node, bool, error) {
	if effect != "remove" && effect != "set" {
		return root, false, nil
	}
	next, err := deepCloneNode(root)
	if err != nil {
		return nil, false, err
	}
	list, ok := findList(next, nodeID, 0)
	if !ok {
		return root, false, nil
	}
	item, at := listItem(list, itemID)
	if item == nil {
		return root, false, nil
	}
	if effect == "remove" {
		items := list["items"].([]interface{})
		list["items"] = append(items[:at:at], items[at+1:]...)
		return next, true, nil
	}
	changed := false
	keys := make([]string, 0, len(flags))
	for k := range flags {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if !contains(ListFlags, k) {
			continue
		}
		if was, _ := item[k].(bool); was != flags[k] {
			changed = true
		}
		// A false flag is left out, as the agent would write it.
		if flags[k] {
			item[k] = true
		} else {
			delete(item, k)
		}
	}
	return next, changed, nil
}

// HasListActions reports whether root holds a list node that declares
// actions. The display tools use it to tell the agent that such a list is
// read-only outside a home tile.
func HasListActions(root Node) bool {
	found := false
	walkNodes(root, func(n Node) {
		if found || n["type"] != "list" {
			return
		}
		if acts, _ := n["actions"].([]interface{}); len(acts) > 0 {
			found = true
		}
	})
	return found
}

// ListActionInstructions returns the action_instructions of the list node
// nodeID under root, or "".
func ListActionInstructions(root Node, nodeID string) string {
	n, ok := findList(root, nodeID, 0)
	if !ok {
		return ""
	}
	text, _ := n["action_instructions"].(string)
	return text
}

// PendingItemAction is one row action waiting for the agent, as the
// Widget tool lists it.
type PendingItemAction struct {
	OpID     string `json:"op_id"`
	WidgetID string `json:"widget_id"`
	NodeID   string `json:"node_id"`
	ItemID   string `json:"item_id"`
	Ref      string `json:"ref,omitempty"`
	Action   string `json:"action"`
	Effect   string `json:"effect"`
	Urgency  string `json:"urgency"`
	At       string `json:"at"` // when the user ran it (RFC 3339)
	Attempts int    `json:"attempts,omitempty"`
}

// ItemActionResolver is the agent's side of the row action queue. The
// gateway provides it.
type ItemActionResolver interface {
	// PendingItemActions lists what waits for the agent on one home tile
	// (widgetID "": on all), oldest first.
	PendingItemActions(widgetID string) ([]PendingItemAction, error)
	// ResolveItemAction ends one waiting action: done applies its effect
	// for good and reason, when given, is shown on the row as what was
	// done; otherwise it failed and reason is shown on the row. It
	// returns how the entry stands: "done", "failed", or "already ..." when
	// it had ended before.
	ResolveItemAction(opID string, done bool, reason string) (string, error)
}

// SetItemActionResolver installs the resolver the Widget tool uses.
func (h *Hub) SetItemActionResolver(r ItemActionResolver) {
	h.home.store.mu.Lock()
	h.home.store.itemResolver = r
	h.home.store.mu.Unlock()
}

// ItemActionResolver returns the installed resolver, or nil.
func (h *Hub) ItemActionResolver() ItemActionResolver {
	if h == nil {
		return nil
	}
	h.home.store.mu.Lock()
	defer h.home.store.mu.Unlock()
	return h.home.store.itemResolver
}
