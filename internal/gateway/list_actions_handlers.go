package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"conduit/internal/approval"
	"conduit/internal/chain"
	"conduit/internal/policy"
	"conduit/internal/principal"
	"conduit/internal/protocol"
	"conduit/internal/surface"
	"conduit/internal/tools/types"
)

// The handlers of a row action other than local (list_actions.go). Both
// run in the worker with no agent turn and never raise an approval prompt:
// what would need one is refused.
//
// mqtt: one publish, under exactly the rules of a tap on an action node
// (rich_client_action_mqtt.go): publishing on, the topic exempt from
// approval, the tool policy allowing home.mqtt.publish, the zigbee2mqtt
// guard, the rate limits. They are checked when the action arrives, where
// a failure refuses it and nothing is queued (there is no turn to fall
// back to), and again when it runs. A publish that fails or is not
// confirmed is not sent again: it may have reached the device.
//
// chain: a saved chain named in surface.list.tap_chains, given the
// variables item_id, ref and op_id. Every step is judged by the tool
// policy table first; anything but allow stops the chain for good. Tools
// run as a turn nobody can answer, so one that wants approval is refused
// by its own gate. A step that fails otherwise is tried again with the
// whole chain, up to itemMaxAttempts, so a chain run from a tap must be
// safe to repeat.

const (
	// itemChainStepTimeout bounds one step of a chain run from a tap, and
	// itemChainTimeout the whole chain.
	itemChainStepTimeout = 30 * time.Second
	itemChainTimeout     = 2 * time.Minute

	// itemOrigin is the policy origin of a row action.
	itemOrigin = "tap"
)

// errItemFinal marks a handler error that trying again cannot cure.
type errItemFinal struct{ err error }

func (e errItemFinal) Error() string { return e.err.Error() }
func (e errItemFinal) Unwrap() error { return e.err }

func finalf(format string, args ...any) error {
	return errItemFinal{fmt.Errorf(format, args...)}
}

// itemTools is what a chain needs of the tool registry.
type itemTools interface {
	GetAvailableTools() map[string]types.Tool
	ExecuteTool(ctx context.Context, name string, args map[string]interface{}) (*types.ToolResult, error)
}

// itemRunContext is the context a handler runs in: the owner, with an
// origin nobody can answer, so nothing waits for an approval.
func itemRunContext(ctx context.Context) context.Context {
	return principal.With(approval.WithNonInteractive(ctx, itemOrigin), principal.Owner)
}

// itemRunContextFor is itemRunContext for person who ("" for the owner).
func itemRunContextFor(ctx context.Context, who string) context.Context {
	if p, err := principal.Member(who); err == nil {
		return principal.With(approval.WithNonInteractive(ctx, itemOrigin), p)
	}
	return itemRunContext(ctx)
}

func (g *Gateway) itemChainsDir() string {
	if g.itemActions.chainsDir != nil {
		return g.itemActions.chainsDir()
	}
	workspace := "."
	if cfg := g.currentConfig(); cfg != nil && cfg.Tools.Sandbox.WorkspaceDir != "" {
		workspace = cfg.Tools.Sandbox.WorkspaceDir
	}
	return filepath.Join(workspace, "chains")
}

func (g *Gateway) itemToolRegistry() itemTools {
	if g.itemActions.tools != nil {
		return g.itemActions.tools
	}
	if g.tools == nil {
		return nil
	}
	return g.tools
}

// itemMQTTGate applies the direct publish rules to topic and payload. It
// returns the service and its status, or a refusal code and the audit
// result. spend takes the rate limit tokens (when the action arrives, not
// when it runs).
func (g *Gateway) itemMQTTGate(b surface.MQTTBinding, spend bool) (types.MQTTService, types.MQTTServiceStatus, string, string) {
	svc := g.actionMQTT.svc
	if svc == nil {
		return nil, types.MQTTServiceStatus{}, protocol.ItemCodeNotAllowed, "mqtt_off"
	}
	st := svc.Status()
	if !directPublishExempt(st, b.Topic) {
		return nil, st, protocol.ItemCodeNotAllowed, "mqtt_not_exempt"
	}
	if eng := g.actionMQTT.audit; eng != nil {
		res := eng.Evaluate(itemRunContext(context.Background()), []policy.Action{{Class: directPublishClass, Target: b.Topic}})
		if len(res) > 0 && res[0].Decision != policy.Allow {
			return nil, st, protocol.ItemCodeNotAllowed, "mqtt_policy_" + string(res[0].Policy)
		}
	}
	if !st.Connected {
		return nil, st, protocol.ItemCodeUnavailable, "mqtt_unavailable"
	}
	if guard := g.actionMQTT.guard; guard != nil {
		if err := guard(b.Topic, []byte(b.Payload)); err != nil {
			result := "mqtt_refused"
			var why interface{ AuditResult() string }
			if errors.As(err, &why) {
				result = why.AuditResult()
			}
			return nil, st, protocol.ItemCodeNotAllowed, result
		}
	}
	if spend && !g.actionMQTT.allow(b.Topic) {
		return nil, st, protocol.ItemCodeRateLimited, "rate_limited"
	}
	return svc, st, "", ""
}

// planItemHandler decides, when an action arrives, who handles it and
// with what. code is empty when it may be queued; result is the audit
// word of a refusal.
func (g *Gateway) planItemHandler(who string, decl surface.ListActionDecl, widgetID, itemID, opID string) (tier, binding, code, result string) {
	switch {
	case decl.Local:
		return itemTierLocal, "", "", ""
	case who != "" && decl.Plugin == nil:
		// The agent's turns, publishes and chains are the owner's.
		return "", "", protocol.ItemCodeNotAllowed, "not_for_members"
	case decl.Agent:
		raw, _ := json.Marshal(itemAgentBinding{Urgency: decl.Urgency})
		return itemTierAgent, string(raw), "", ""
	case decl.MQTT != nil:
		b, err := surface.ExpandListMQTT(*decl.MQTT, itemID, decl.Ref, opID)
		if err != nil {
			return itemTierMQTT, "", protocol.ItemCodeNotAllowed, "mqtt_binding"
		}
		if _, _, code, result := g.itemMQTTGate(b, true); code != "" {
			return itemTierMQTT, "", code, result
		}
		raw, _ := json.Marshal(b)
		return itemTierMQTT, string(raw), "", ""
	case decl.Chain != "":
		if g.itemToolRegistry() == nil {
			return itemTierChain, "", protocol.ItemCodeUnavailable, "chain_no_tools"
		}
		switch v := g.checkTapChain(decl.Chain); {
		case v.Chain == nil:
			return itemTierChain, "", protocol.ItemCodeUnavailable, "chain_invalid"
		case v.Changed:
			return itemTierChain, "", protocol.ItemCodeNeedsApproval, "chain_changed"
		case v.Reason != "":
			return itemTierChain, "", protocol.ItemCodeNeedsApproval, "chain_not_approved"
		}
		raw, _ := json.Marshal(map[string]string{"chain": decl.Chain})
		return itemTierChain, string(raw), "", ""
	case decl.Plugin != nil:
		return g.planItemPlugin(who, decl, widgetID, itemID, opID)
	}
	// A tile saved by a later version may carry a handler this one lacks.
	return "", "", protocol.ItemCodeUnavailable, "no_handler"
}

// runItemMQTT publishes an mqtt entry's message.
func (g *Gateway) runItemMQTT(ctx context.Context, e itemEntry) error {
	var b surface.MQTTBinding
	if err := json.Unmarshal([]byte(e.Binding), &b); err != nil || b.Topic == "" {
		return finalf("the stored publish cannot be read")
	}
	svc, st, _, result := g.itemMQTTGate(b, false)
	if result != "" {
		g.recordItemPublish(e, b, result)
		return finalf("publish refused: %s", result)
	}
	c, cancel := context.WithTimeout(ctx, directPublishTimeout)
	defer cancel()
	if _, err := svc.Publish(c, b.Topic, []byte(b.Payload), directQoS(st), false); err != nil {
		g.recordItemPublish(e, b, "mqtt_failed")
		// Not sent again: it may still reach the device.
		return finalf("publish not confirmed: %v", err)
	}
	g.recordItemPublish(e, b, "published")
	return nil
}

// recordItemPublish writes the policy decision record of one publish, as
// a tap on an action node does (recordTap). The payload is never recorded,
// only its size.
func (g *Gateway) recordItemPublish(e itemEntry, b surface.MQTTBinding, result string) {
	eng := g.actionMQTT.audit
	if eng == nil {
		return
	}
	purpose := fmt.Sprintf("result=%s action=%s op=%s payload_bytes=%d topic_bytes=%d topic=%q",
		result, e.Action, e.OpID, len(b.Payload), len(b.Topic), b.Topic)
	eng.Observe(itemRunContext(context.Background()), itemActionTool, purpose,
		[]policy.Action{{Class: directPublishClass, Target: b.Topic}})
}

// runItemChain runs a chain entry.
func (g *Gateway) runItemChain(ctx context.Context, e itemEntry) error {
	var b struct {
		Chain string `json:"chain"`
	}
	if err := json.Unmarshal([]byte(e.Binding), &b); err != nil || b.Chain == "" {
		return finalf("the stored chain name cannot be read")
	}
	// The gate again: the owner may have revoked the chain since the
	// swipe, or its file may have changed. What runs is the chain that
	// was just read and hashed, not a second read of the file.
	v := g.checkTapChain(b.Chain)
	if v.Reason != "" {
		return finalf("chain %q may not be run by a tap: %s", b.Chain, v.Reason)
	}
	c := v.Chain
	cctx, cancel := context.WithTimeout(itemRunContext(ctx), g.itemActions.chainTimeout)
	defer cancel()
	exec := &tapChainExec{reg: g.itemToolRegistry(), eng: g.actionMQTT.audit, ctx: cctx, step: g.itemActions.stepTimeout, opID: e.OpID}
	res, err := chain.NewRunner(exec).Execute(c, map[string]string{"item_id": e.ItemID, "ref": e.Ref, "op_id": e.OpID})
	switch {
	case exec.refused != nil:
		// Whatever the chain made of the step (on_error continue): a step
		// the policy refuses fails the action for good.
		return errItemFinal{exec.refused}
	case err != nil:
		return finalf("chain %q: %v", b.Chain, err)
	case !res.Success:
		return fmt.Errorf("chain %q failed: %s", b.Chain, res.Error)
	case cctx.Err() != nil:
		return fmt.Errorf("chain %q ran past %s", b.Chain, g.itemActions.chainTimeout)
	}
	return nil
}

// tapChainExec runs the steps of a chain started by a tap: each is judged
// by the tool policy table, then run with a time limit.
type tapChainExec struct {
	reg  itemTools
	eng  *policy.Engine
	ctx  context.Context
	step time.Duration
	opID string
	// refused is the first step the policy did not allow.
	refused error
}

func (x *tapChainExec) ToolExists(name string) bool {
	_, ok := x.reg.GetAvailableTools()[name]
	return ok
}

func (x *tapChainExec) ExecuteTool(name string, params map[string]interface{}) (string, error) {
	if x.ctx == nil {
		return "", errors.New("validation only")
	}
	if x.refused != nil {
		return "", x.refused
	}
	if err := x.ctx.Err(); err != nil {
		return "", fmt.Errorf("the chain ran out of time before %s", name)
	}
	tool, ok := x.reg.GetAvailableTools()[name]
	if !ok {
		return "", fmt.Errorf("tool %s is not available", name)
	}
	if strings.EqualFold(name, "Chain") {
		x.refused = fmt.Errorf("a chain run by a tap may not run another chain")
		return "", x.refused
	}
	// A plugin tool whose manifest leaves taps out refuses this step every
	// time: fail the action for good rather than run the chain again.
	if o, ok := tool.(interface{ AllowsOrigin(string) bool }); ok && !o.AllowsOrigin(itemOrigin) {
		x.refused = fmt.Errorf("%s may not be called from a tap (its plugin's origins leave taps out)", name)
		return "", x.refused
	}
	if c, ok := tool.(policy.Classifier); ok && x.eng != nil {
		actions := c.ClassifyActions(x.ctx, params)
		for _, r := range x.eng.Observe(x.ctx, itemActionTool, "chain step "+name+" op="+x.opID, actions) {
			if r.Decision != policy.Allow {
				x.refused = fmt.Errorf("the tool policy does not allow %s (%s is %s) from a tap", name, r.Class, r.Policy)
				return "", x.refused
			}
		}
	}
	limit := x.step
	if limit <= 0 {
		limit = itemChainStepTimeout
	}
	c, cancel := context.WithTimeout(x.ctx, limit)
	defer cancel()
	res, err := x.reg.ExecuteTool(c, name, params)
	switch {
	case err != nil:
		return "", fmt.Errorf("tool %s: %w", name, err)
	case res == nil:
		return "", fmt.Errorf("tool %s returned nothing", name)
	case !res.Success:
		text := res.Error
		if text == "" {
			text = "it reported failure with no message"
		}
		return "", fmt.Errorf("tool %s: %s", name, text)
	}
	return res.Content, nil
}
