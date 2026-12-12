package surface

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// Who handles a list action (list_node.go). Exactly one of:
//
//	"local": true                     the gateway applies the effect, nothing else
//	"mqtt": {"topic": ..., "payload": ...}   the gateway publishes one message
//	"chain": "archive-mail"           the gateway runs a saved chain
//
// The mqtt topic and payload may name the row with {{item.id}},
// {{item.ref}} and {{op_id}} and nothing else. All three have id-like
// alphabets (no slash, wildcard, quote, brace or white space), so a row
// can never widen the topic or break out of a JSON payload. A chain is
// given the same three as its variables item_id, ref and op_id.

// ListTemplateVars are the names a list action's mqtt binding may use.
var ListTemplateVars = []string{"item.id", "item.ref", "op_id"}

// listTemplateRefs returns the template names used in s, in order. A {{
// that does not open one of ListTemplateVars is an error.
func listTemplateRefs(s string) ([]string, error) {
	var out []string
	for {
		start := strings.Index(s, "{{")
		if start < 0 {
			return out, nil
		}
		end := strings.Index(s[start:], "}}")
		if end < 0 {
			return nil, fmt.Errorf("has {{ with no closing }}")
		}
		name := s[start+2 : start+end]
		if !contains(ListTemplateVars, name) {
			return nil, fmt.Errorf("uses {{%s}}: only {{item.id}}, {{item.ref}} and {{op_id}} are filled in, written exactly so", clipTemplateName(name))
		}
		out = append(out, name)
		s = s[start+end+2:]
	}
}

func clipTemplateName(s string) string {
	if len(s) > 40 {
		return s[:40] + "..."
	}
	return s
}

// expandListTemplate fills s in. The values are trusted to be id-like:
// ExpandListMQTT checks them.
func expandListTemplate(s, itemID, ref, opID string) string {
	return strings.NewReplacer("{{item.id}}", itemID, "{{item.ref}}", ref, "{{op_id}}", opID).Replace(s)
}

// validateListMQTT checks a list action's `mqtt`: an action node's binding
// (action_mqtt.go) whose strings may carry the templates.
func validateListMQTT(val interface{}, path string) error {
	obj, ok := val.(map[string]interface{})
	if !ok {
		return verr(path, `must be an object {"topic": ..., "payload": ...}`)
	}
	for _, k := range []string{"topic", "payload"} {
		s, _ := obj[k].(string)
		if _, err := listTemplateRefs(s); err != nil {
			return verr(path+"."+k, "%s", err.Error())
		}
	}
	// With the templates filled by a stand-in the binding must be a valid
	// fixed publish. The stand-in is as long as a value can be, so the
	// limits hold for every row.
	filled := map[string]interface{}{}
	for k, v := range obj {
		if s, ok := v.(string); ok {
			long := strings.Repeat("x", ListMaxRefLen)
			v = expandListTemplate(s, strings.Repeat("x", 64), long, strings.Repeat("0", 36))
		}
		filled[k] = v
	}
	return validateActionMQTT(filled, path)
}

// ExpandListMQTT is the publish of a list action for one row: the binding
// with its templates filled in. It fails when a value is not id-like, the
// row has no ref and the binding uses one, or the result is not a valid
// fixed publish.
func ExpandListMQTT(b MQTTBinding, itemID, ref, opID string) (MQTTBinding, error) {
	if !ValidID(itemID) {
		return MQTTBinding{}, fmt.Errorf("item id is not an id")
	}
	if ref != "" && !ValidListRef(ref) {
		return MQTTBinding{}, fmt.Errorf("item ref is not a ref")
	}
	for _, c := range opID {
		if !(c == '-' || c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return MQTTBinding{}, fmt.Errorf("op id is not an id")
		}
	}
	if ref == "" && (strings.Contains(b.Topic, "{{item.ref}}") || strings.Contains(b.Payload, "{{item.ref}}")) {
		return MQTTBinding{}, fmt.Errorf("the row has no ref")
	}
	out := MQTTBinding{
		Topic:   expandListTemplate(b.Topic, itemID, ref, opID),
		Payload: expandListTemplate(b.Payload, itemID, ref, opID),
	}
	if why := validMQTTTopic(out.Topic); why != "" {
		return MQTTBinding{}, fmt.Errorf("topic %s", why)
	}
	if out.Payload == "" || len(out.Payload) > MaxMQTTPayloadBytes || !utf8.ValidString(out.Payload) {
		return MQTTBinding{}, fmt.Errorf("payload is empty, too long or not UTF-8")
	}
	return out, nil
}

// validateListChain checks a list action's `chain`: the name of a saved
// chain, id-like so it is safe in a log line and a file name.
func validateListChain(val interface{}, path string) error {
	s, ok := val.(string)
	if !ok || !ValidID(s) {
		return verr(path, "must be the name of a saved chain: letters, digits and _ . -, up to 64 characters")
	}
	return nil
}

// listActionMQTT returns the mqtt binding of a validated list action, with
// its templates as written, or nil.
func listActionMQTT(a map[string]interface{}) *MQTTBinding {
	obj, ok := a["mqtt"].(map[string]interface{})
	if !ok {
		return nil
	}
	topic, _ := obj["topic"].(string)
	payload, _ := obj["payload"].(string)
	if topic == "" || payload == "" {
		return nil
	}
	return &MQTTBinding{Topic: topic, Payload: payload}
}

// ListChain is one list action that names a chain, for the check against
// the owner's allowlist when a scene is written.
type ListChain struct {
	Path  string // "root.children[0].actions[2].chain"
	Chain string
}

// ListChains returns every chain a list action under root names.
func ListChains(root Node) []ListChain {
	var out []ListChain
	var walk func(n Node, path string, depth int)
	walk = func(n Node, path string, depth int) {
		if n == nil || depth > 64 {
			return
		}
		if t, _ := n["type"].(string); t == "list" {
			actions, _ := n["actions"].([]interface{})
			for i, raw := range actions {
				a, _ := raw.(map[string]interface{})
				if name, _ := a["chain"].(string); name != "" {
					out = append(out, ListChain{Path: fmt.Sprintf("%s.actions[%d].chain", path, i), Chain: name})
				}
			}
		}
		kids, _ := n["children"].([]interface{})
		for i, k := range kids {
			if child, ok := k.(map[string]interface{}); ok {
				walk(child, fmt.Sprintf("%s.children[%d]", path, i), depth+1)
			}
		}
	}
	walk(root, "root", 0)
	return out
}

// TapChainsKey is the config key that once listed the chains a tap may
// run. It is still parsed and still refused by update_config, but no
// longer decides anything: the owner's approval of a chain's content does
// (internal/tapchain).
const TapChainsKey = "surface.list.tap_chains"

// TapChainVerdict is the owner's gate's answer about one chain.
type TapChainVerdict struct {
	// Reason is empty when a tap may run the chain, otherwise why not.
	Reason string
	// NeedsApproval: the chain loads, and the owner's approval of its
	// content as it is now is all that is missing.
	NeedsApproval bool
	// SHA256 is the hash of the chain's content, when it loads.
	SHA256 string
	// Description and Steps describe the chain for an approval prompt.
	Description string
	Steps       []string
}

// TapChainGate decides whether a tap may run a saved chain, and records
// the owner's approval of one. The gateway provides it.
type TapChainGate interface {
	// CheckTapChain reports whether a tap may run name right now.
	CheckTapChain(name string) TapChainVerdict
	// ApproveTapChain records the owner's approval of name with content
	// hash sum, given by answering a prompt.
	ApproveTapChain(name, sum string) error
}

// checkListChains refuses a scene whose list actions name a chain a tap
// may not run. A nil gate allows none.
func checkListChains(root Node, gate TapChainGate) error {
	for _, c := range ListChains(root) {
		reason := "this gateway runs no chains from a tap"
		if gate != nil {
			reason = gate.CheckTapChain(c.Chain).Reason
		}
		if reason != "" {
			return verr(c.Path, "chain %q may not be run by a tap: %s. A tap runs only a chain whose current content the owner approved: save it as chains/%s.json, then put the tile (Widget put, slot \"home\") in the owner's own live conversation, which asks them to approve it; the owner can also run `conduit chain approve %s`. A changed file needs a new approval. Until then use a `local` action, or leave the action out and offer to do it when asked", c.Chain, reason, c.Chain, c.Chain)
		}
	}
	return nil
}

// SetTapChains installs the gate for chains a list action may name, for
// scenes written to a session and to the owner's home screen. A member's
// home screen allows none.
func (h *Hub) SetTapChains(gate TapChainGate) {
	h.store.SetTapChains(gate)
	h.home.store.SetTapChains(gate)
}

// TapChainGate returns the installed gate, or nil.
func (h *Hub) TapChainGate() TapChainGate {
	if h == nil {
		return nil
	}
	return h.home.store.tapChainGate()
}

// SceneChains returns the names of the chains root's list actions name,
// each once, in document order.
func SceneChains(root Node) []string {
	var out []string
	seen := map[string]bool{}
	for _, c := range ListChains(root) {
		if !seen[c.Chain] {
			seen[c.Chain] = true
			out = append(out, c.Chain)
		}
	}
	return out
}
