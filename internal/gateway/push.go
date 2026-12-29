package gateway

// Apple push notifications (config `push`, docs/push.md). The gateway is
// the APNs provider: it keeps each app install's device token
// (push_devices, migration 33), and when something needs the person while
// no app of theirs is in front (an approval, a question, a long reply, a
// notify call, a relay) it asks Apple to show a notification. Payloads
// carry no conversation text (internal/push); a tap is resolved by the app
// with push_resolve over its own connection.
//
// The owner and household members, each on their own devices only; iPhone
// first, generic text.

import (
	"context"
	"encoding/hex"
	"errors"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"conduit/internal/approval"
	"conduit/internal/config"
	"conduit/internal/datadir"
	"conduit/internal/hoststat"
	"conduit/internal/logrotate"
	"conduit/internal/members"
	"conduit/internal/principal"
	"conduit/internal/protocol"
	"conduit/internal/push"
	"conduit/internal/push/apns"
	"conduit/internal/ratelimit"
)

// pushCollapsePurpose keys the opaque collapse and thread ids.
const pushCollapsePurpose = "push.collapse.v1"

// pushAuditFile is the push audit log's name under <data_dir>/logs.
const pushAuditFile = "push.jsonl"

// initPush loads the APNs keys and starts the dispatcher. A key that does
// not load leaves that environment off and is reported by the status
// check; push never stops the gateway from starting.
func (g *Gateway) initPush(cfg *config.Config) {
	if !cfg.Push.Enabled {
		return
	}
	db := g.gatewayDB()
	if db == nil {
		g.logger.Warn("push: enabled, but there is no gateway database; push stays off")
		return
	}
	var senders []push.Sender
	g.pushKeyErrs = map[apns.Environment]string{}
	for _, e := range []struct {
		env apns.Environment
		key *config.PushAPNsKey
	}{{apns.Sandbox, cfg.Push.APNs.Sandbox}, {apns.Production, cfg.Push.APNs.Production}} {
		if e.key == nil {
			continue
		}
		k, err := apns.LoadKey(e.key.KeyFile, e.key.KeyID, cfg.Push.APNs.TeamID)
		if err != nil {
			// The error names the file and the check that failed, never
			// key bytes.
			g.pushKeyErrs[e.env] = err.Error()
			g.logger.Error("push: APNs key not loaded", "environment", e.env, "error", err)
			continue
		}
		senders = append(senders, apns.NewClient(e.env, k))
	}
	if len(senders) == 0 {
		g.logger.Warn("push: no APNs key loaded; push stays off")
		return
	}
	var audit func([]byte)
	if dd, err := datadir.New(cfg.DataDir); err == nil {
		w := logrotate.New(filepath.Join(dd.Root(), "logs", pushAuditFile), 10<<20, 5)
		audit = func(line []byte) {
			if err := w.Append(line); err != nil {
				g.logger.Warn("push: audit line not written", "error", err)
			}
		}
	}
	kinds := map[push.Kind]bool{}
	for k, on := range cfg.Push.Kinds {
		kinds[push.Kind(k)] = on
	}
	var key []byte
	if g.auth != nil && g.auth.AuthStorage != nil {
		key = g.auth.AuthStorage.DeriveKey(pushCollapsePurpose)
	}
	if len(key) == 0 {
		g.logger.Warn("push: no token secret to key collapse ids; push stays off")
		for _, s := range senders {
			s.Close()
		}
		return
	}
	g.push = push.New(push.Options{
		Store:       push.NewStore(db),
		Senders:     senders,
		Presence:    pushPresence{g},
		Kinds:       kinds,
		Escalate:    time.Duration(cfg.Push.Escalate()) * time.Second,
		CollapseKey: key,
		Audit:       audit,
		Logger:      g.logger,
		Draining:    g.draining,
		Allowed: func(id string) bool {
			p, err := principal.Parse(id)
			return err == nil && g.ownDevices(p)
		},
	})
	g.pushRegRate = ratelimit.NewTokenBuckets(6, 6.0/3600, 1024)
	g.logger.Info("push: APNs provider ready", "environments", g.push.Environments())
}

// stopPush waits briefly for sends in flight. Called from stopAll.
func (g *Gateway) stopPush() {
	if g.push != nil {
		g.push.Close()
	}
}

// pushOn reports whether the provider is running.
func (g *Gateway) pushOn() bool { return g.push != nil }

// ownDevices reports whether p's own phone may be notified and share the
// focus timer: the owner, and an active member who is not a guest.
func (g *Gateway) ownDevices(p principal.Principal) bool {
	if p.IsOwner() {
		return true
	}
	m, err := g.memberFor(p)
	return err == nil && m.Kind != members.KindGuest
}

// pushOffered: gateway_info.supports lists push.v1 for this client while
// the provider runs.
func (g *Gateway) pushOffered(client *Client) bool {
	return g.pushOn() && g.ownDevices(client.TurnPrincipal())
}

// PushCapable reports whether the client declared push.v1 and may use it.
func (c *Client) PushCapable() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.pushDeclared
}

// pushLooking reports whether this connection counts as a person looking:
// a push.v1 connection only once it said its app is in front; any other
// connection while it is connected.
func (c *Client) pushLooking() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.pushDeclared || c.pushActive
}

func (g *Gateway) helloPush(client *Client, declared bool) {
	client.mu.Lock()
	client.pushDeclared = declared && g.pushOffered(client)
	client.pushActive = false
	client.mu.Unlock()
}

// pushPresence answers the dispatcher from the live connections.
type pushPresence struct{ g *Gateway }

func (p pushPresence) Attentive(principalID string) bool {
	ws := p.g.ws
	if ws == nil {
		return false
	}
	ws.ClientMu.RLock()
	defer ws.ClientMu.RUnlock()
	for _, c := range ws.Clients {
		if c.Gone() || c.TurnPrincipal().ID != principalID {
			continue
		}
		if c.pushLooking() {
			return true
		}
	}
	return false
}

func pushFrameBase(t protocol.MessageType) protocol.BaseMessage {
	now := time.Now()
	return protocol.BaseMessage{Type: t, ID: "psh_" + now.UTC().Format("150405.000000000"), Timestamp: now}
}

func (g *Gateway) sendPushResult(client *Client, requestID, code, message string, dev *push.Device) {
	res := &protocol.PushResult{BaseMessage: pushFrameBase(protocol.TypePushResult), RequestID: requestID, OK: code == ""}
	res.Code, res.Message = code, message
	if dev != nil {
		res.DeviceID, res.Environment = dev.DeviceID, string(dev.Environment)
	}
	g.sendToClient(client, res)
}

// pushGate answers a push frame from a connection that may not use push:
// not_allowed for one that declared push.v1 (or may, while push
// is off), nothing for one that never did.
func (g *Gateway) pushGate(client *Client, requestID string) bool {
	if client.PushCapable() {
		return true
	}
	if requestID != "" {
		code := "not_allowed"
		if !g.pushOn() {
			code = "unavailable"
		}
		g.sendPushResult(client, requestID, code, "push notifications are not available on this connection", nil)
	}
	return false
}

func (g *Gateway) handlePushPresence(client *Client, msg *protocol.PushPresence) {
	if !client.PushCapable() {
		return
	}
	switch msg.State {
	case protocol.PushActive, protocol.PushInactive:
	default:
		return
	}
	client.mu.Lock()
	client.pushActive = msg.State == protocol.PushActive
	client.mu.Unlock()
}

// validPushToken: an APNs device token in hex, 32 to 200 bytes.
func validPushToken(s string) bool {
	return len(s) <= 400 && validHexToken(s)
}

func validHexToken(s string) bool {
	_, err := hex.DecodeString(s)
	return len(s) >= 64 && err == nil
}

// validInstallID: the app's own install id, 8 to 64 of [A-Za-z0-9_-].
func validInstallID(s string) bool {
	if len(s) < 8 || len(s) > 64 {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

// cleanPushLabel bounds a display string the app sends (device name,
// version).
func cleanPushLabel(s string, max int) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	if len(s) > max {
		s = strings.ToValidUTF8(s[:max], "")
	}
	return s
}

func (g *Gateway) handlePushRegister(ctx context.Context, client *Client, msg *protocol.PushRegister) {
	if !g.pushGate(client, msg.RequestID) {
		return
	}
	fail := func(code, text string) { g.sendPushResult(client, msg.RequestID, code, text, nil) }
	p := client.TurnPrincipal()
	if !validInstallID(msg.DeviceID) {
		fail("invalid_request", "device_id must be 8 to 64 letters, digits, - or _")
		return
	}
	if msg.Authorized != nil && !*msg.Authorized {
		// The person turned notifications off on the device.
		if _, err := g.push.Store().Mute(ctx, p.ID, msg.DeviceID); err != nil {
			fail("unavailable", "could not update the device")
			return
		}
		g.sendPushResult(client, msg.RequestID, "", "", &push.Device{DeviceID: msg.DeviceID})
		return
	}
	if !g.pushRegRate.Allow(client.ID) {
		fail("rate_limited", "too many registrations; try again later")
		return
	}
	env := apns.Environment(msg.Environment)
	switch {
	case msg.Platform != "ios" && msg.Platform != "macos":
		fail("invalid_request", "platform must be ios or macos")
		return
	case !env.Valid():
		fail("invalid_request", "environment must be sandbox or production")
		return
	case !g.push.HasEnvironment(env):
		fail("unsupported_environment", "this gateway has no APNs key for "+string(env))
		return
	case !g.config.Push.HasTopic(msg.Topic):
		fail("unsupported_topic", "this gateway does not send to that app")
		return
	case !validPushToken(msg.Token):
		fail("invalid_request", "token must be the device token in hex")
		return
	}
	kinds := map[string]bool{}
	for k, on := range msg.Kinds {
		if push.ValidSwitchKind(k) {
			kinds[k] = on
		}
	}
	if len(kinds) == 0 {
		kinds = nil
	}
	dev := push.Device{
		Principal: p.ID, AuthTokenID: client.TokenID, DeviceID: msg.DeviceID, Platform: msg.Platform,
		Topic: msg.Topic, Environment: env, Token: strings.ToLower(msg.Token), Client: client.ClientName(),
		DeviceName: cleanPushLabel(msg.DeviceName, 64), AppVersion: cleanPushLabel(msg.AppVersion, 32), Kinds: kinds,
	}
	if _, err := g.push.Store().Register(ctx, dev, g.config.Push.MaxDevices()); err != nil {
		if errors.Is(err, push.ErrTooManyDevices) {
			fail("too_many_devices", "too many devices are registered; remove one with conduit push remove")
			return
		}
		g.logger.Warn("push: register failed", "error", err)
		fail("unavailable", "could not save the device")
		return
	}
	g.sendPushResult(client, msg.RequestID, "", "", &dev)
}

func (g *Gateway) handlePushUnregister(ctx context.Context, client *Client, msg *protocol.PushUnregister) {
	if !g.pushGate(client, msg.RequestID) {
		return
	}
	if _, err := g.push.Store().Unregister(ctx, client.TurnPrincipal().ID, msg.DeviceID); err != nil {
		g.sendPushResult(client, msg.RequestID, "unavailable", "could not remove the device", nil)
		return
	}
	g.sendPushResult(client, msg.RequestID, "", "", &push.Device{DeviceID: msg.DeviceID})
}

func (g *Gateway) handlePushTest(ctx context.Context, client *Client, msg *protocol.PushTest) {
	if !g.pushGate(client, msg.RequestID) {
		return
	}
	dev, err := g.push.Store().ByInstall(ctx, client.TurnPrincipal().ID, msg.DeviceID)
	if err != nil {
		g.sendPushResult(client, msg.RequestID, "not_found", "this device is not registered", nil)
		return
	}
	if !g.pushRegRate.Allow(client.ID) {
		g.sendPushResult(client, msg.RequestID, "rate_limited", "too many tests; try again later", nil)
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	res, err := g.push.Test(ctx, dev.ID)
	switch {
	case err != nil:
		g.sendPushResult(client, msg.RequestID, "unavailable", "Apple could not be reached", &dev)
	case apns.Classify(res) != apns.Accepted:
		g.sendPushResult(client, msg.RequestID, "refused", "Apple refused the notification: "+res.Reason, &dev)
	default:
		g.sendPushResult(client, msg.RequestID, "", "", &dev)
	}
}

func (g *Gateway) handlePushResolve(client *Client, msg *protocol.PushResolve) {
	if !g.pushGate(client, msg.RequestID) {
		return
	}
	res := &protocol.PushResolved{BaseMessage: pushFrameBase(protocol.TypePushResolved), RequestID: msg.RequestID}
	if t, ok := g.push.Resolve(client.TurnPrincipal().ID, msg.NID); ok {
		res.Found, res.Kind, res.ThreadID = true, string(t.Kind), t.ThreadID
	}
	g.sendToClient(client, res)
}

// pushThreadTarget is what a tap on a notification about sessionKey opens.
func (g *Gateway) pushThreadTarget(kind push.Kind, sessionKey string) push.Target {
	t := push.Target{Kind: kind}
	if svc := g.threadSvc(); svc != nil {
		if r, ok := svc.ref(sessionKey); ok {
			t.ThreadID = r.ID
		}
	}
	return t
}

// pushApprovalPrompt is called when an approval prompt is raised for a
// WebSocket turn.
func (g *Gateway) pushApprovalPrompt(p principal.Principal, sessionKey string, n approval.Notice) {
	if g.push == nil || !g.ownDevices(p) || n.Code == "" {
		return
	}
	code := n.Code
	g.push.Notify(push.Notification{
		Kind: push.KindApproval, Principal: p.ID, Group: "approval", Ref: code,
		Expires: n.ExpiresAt, Target: g.pushThreadTarget(push.KindApproval, sessionKey),
		Pending: func() bool {
			if g.approvals == nil {
				return false
			}
			for _, t := range g.approvals.Pending(sessionKey) {
				if t.Code == code {
					return true
				}
			}
			return false
		},
	})
}

// pushApprovalDone replaces an approval notification once the ticket is
// answered or expired.
func (g *Gateway) pushApprovalDone(t approval.Ticket) {
	if g.push == nil || t.Code == "" {
		return
	}
	p := t.Principal
	if p == "" {
		p = principal.OwnerID
	}
	g.push.ApprovalDone(p, t.Code)
}

// pushTurnFinished is called when a WebSocket turn has delivered its
// reply: a question always; a reply when the turn ran long or its starter
// has gone. The dispatcher still holds both back while the person looks.
func (g *Gateway) pushTurnFinished(p principal.Principal, sessionKey string, awaiting bool, began time.Time, starterGone bool) {
	if g.push == nil || !g.ownDevices(p) {
		return
	}
	kind := push.KindReply
	if awaiting {
		kind = push.KindQuestion
	} else if !starterGone && time.Since(began) < time.Duration(g.config.Push.ReplyAfter())*time.Second {
		return
	}
	g.push.Notify(push.Notification{Kind: kind, Principal: p.ID, Group: "thread", Ref: sessionKey,
		Target: g.pushThreadTarget(kind, sessionKey)})
}

// pushNotify is called when a device call for the notify tool is queued
// for an app that is away.
func (g *Gateway) pushNotify(clientName string) {
	if g.push == nil {
		return
	}
	g.push.Notify(push.Notification{Kind: push.KindNotify, Principal: principal.OwnerID, Group: "notify", Ref: clientName,
		Target: push.Target{Kind: push.KindNotify}})
}

// pushRelay is called when a relay message is delivered to p.
func (g *Gateway) pushRelay(p principal.Principal) {
	if g.push == nil || !g.ownDevices(p) {
		return
	}
	g.push.Notify(push.Notification{Kind: push.KindRelay, Principal: p.ID, Group: "relay", Ref: p.ID,
		Target: push.Target{Kind: push.KindRelay}})
}

// pushReminder tells p's devices of a reminder (always, whoever looks: they
// chose the time) or of a finished scheduled task (as of a reply), and
// reports whether p has a device to tell.
func (g *Gateway) pushReminder(p principal.Principal, sessionKey, id string, task bool) bool {
	if g.push == nil || !g.ownDevices(p) {
		return false
	}
	n := push.Notification{Kind: push.KindReminder, Principal: p.ID, Group: "reminder", Ref: id,
		Target: g.pushThreadTarget(push.KindReminder, sessionKey)}
	if task {
		n.Kind, n.Group, n.Ref, n.Target.Kind = push.KindReply, "thread", sessionKey, push.KindReply
	}
	devs, err := g.push.Store().ForPrincipal(context.Background(), p.ID)
	if err != nil || !slices.ContainsFunc(devs, func(d push.Device) bool { return d.Wants(n.Kind) }) {
		return false
	}
	g.push.Notify(n)
	return true
}

// pushForgetToken drops the devices registered through a revoked token.
func (g *Gateway) pushForgetToken(tokenID string) {
	if g.push == nil || tokenID == "" {
		return
	}
	if n, err := g.push.Store().DeleteForAuthToken(context.Background(), tokenID); err != nil {
		g.logger.Warn("push: devices of a revoked token not removed", "error", err)
	} else if n > 0 {
		g.logger.Info("push: removed devices of a revoked token", "count", n)
	}
}

// pushCheck is the `push` entry of GET /api/status (false when push is
// not configured).
func (g *Gateway) pushCheck() (hoststat.Check, bool) {
	if g.config == nil || !g.config.Push.Enabled {
		return hoststat.Check{}, false
	}
	c := hoststat.Check{Name: "push", State: hoststat.OK}
	if g.push == nil {
		c.State, c.Detail = hoststat.Crit, "enabled, but no APNs key loaded"
		return c, true
	}
	var notes []string
	for env, e := range g.pushKeyErrs {
		notes = append(notes, string(env)+" key not loaded: "+e)
		c.State = hoststat.Warn
	}
	for _, e := range g.push.Status().Environments {
		if e.BreakerOpen {
			c.State = hoststat.Warn
			notes = append(notes, string(e.Environment)+" paused after Apple refused the provider ("+e.LastFault+")")
		}
	}
	if len(notes) > 0 {
		c.Detail = strings.Join(notes, "; ")
		return c, true
	}
	if devs, err := g.push.Store().List(context.Background(), ""); err == nil {
		c.Detail = "devices: " + strconv.Itoa(len(devs))
	}
	return c, true
}
