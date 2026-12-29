package gateway

import (
	"context"
	"encoding/hex"
	"errors"
	"net/http"
	"slices"

	"conduit/internal/auth"
	"conduit/internal/middleware"
	"conduit/internal/plugins"
	"conduit/internal/principal"
)

// Who a device's request to a plugin's endpoints (ingest, query, call) is
// for (docs/plugins.md, "Members' devices"). The token alone says it: the
// owner's reach the owner's instance, a member's reach the instance of that
// plugin that is their own, and nothing in the request can name another. A
// plugin shared from the owner's instance has no device endpoint for
// members, because what they sent would go into the owner's records.
//
// A device that keeps several people's records says whose it is sending
// (X-Conduit-Principal). It is only ever a reason to refuse: the records of
// one person must not land with another because the phone's token changed.
// Members' requests must carry it.

// pluginPrincipalHeader names whose records the request holds.
const pluginPrincipalHeader = "X-Conduit-Principal"

// gatewayIDPurpose derives gateway_info.gateway_id from the token secret.
const gatewayIDPurpose = "gateway-id.v1"

// gatewayID names this install, "" without a token secret.
func (g *Gateway) gatewayID() string {
	if g.auth == nil {
		return ""
	}
	key := g.auth.AuthStorage.DeriveKey(gatewayIDPurpose)
	if len(key) < 16 {
		return ""
	}
	return hex.EncodeToString(key[:16])
}

// pluginCaller is whose request r is. refusal is "" when they may ask for a
// plugin at all; info is nil when there was no token.
func (g *Gateway) pluginCaller(r *http.Request) (info *middleware.AuthInfo, who principal.Principal, refusal string) {
	const need = "this endpoint requires an owner's or a member's token"
	// A request with no token at all (a path the auth middleware was told
	// to skip) is refused too: there is no device to name and no bucket to
	// charge.
	if info = middleware.GetAuthInfo(r.Context()); info == nil {
		return nil, principal.System, need
	}
	who = auth.TokenPrincipal(info.Metadata)
	meant := r.Header.Get(pluginPrincipalHeader)
	switch {
	case who.IsOwner():
		if meant != "" && meant != who.ID {
			return info, who, "these records are someone else's; nothing was stored"
		}
	case who.IsMember():
		if g.memberRefusal(who) != nil {
			return info, who, "this token is not in use"
		}
		if meant == "" {
			return info, who, "the request does not say whose records it holds (" + pluginPrincipalHeader + "); update the app"
		}
		if meant != who.ID {
			return info, who, "these records are someone else's; nothing was stored"
		}
	default:
		return info, who, need
	}
	return info, who, ""
}

// devicePlugin is the plugin called name as who's devices find it: the
// owner's instance, or for a member what their own instance would offer.
// Nil when they have none; a member is not told whether it exists.
func (g *Gateway) devicePlugin(who principal.Principal, name string) *plugins.Plugin {
	if who.IsMember() {
		return g.memberPlugins.device(who.ID, name)
	}
	p := plugins.Find(g.pluginList(), name)
	if p == nil || p.Entry.Disabled || !p.Loaded() {
		return nil
	}
	return p
}

type pluginCallFunc func(*plugins.Plugin, context.Context, string, map[string]any, plugins.CallContext) (*plugins.CallResult, error)

var (
	errMemberPluginBusy   = errors.New("the member's plugin processes are all in use")
	errMemberPluginGone   = errors.New("the member no longer has the plugin")
	errMemberPluginFailed = errors.New("the member's plugin did not load")
)

// callFromDevice runs tool for one of who's devices: on p for the owner, on
// the member's own instance of p for a member.
func (g *Gateway) callFromDevice(ctx context.Context, who principal.Principal, p *plugins.Plugin, tool string, args map[string]any, client string, call pluginCallFunc) (*plugins.CallResult, error) {
	cc := plugins.CallContext{Origin: plugins.OriginDevice, Principal: who.String(), Client: client}
	if !who.IsMember() {
		return call(p, ctx, tool, args, cc)
	}
	own, rctx, release, err := g.memberPlugins.enterOwn(ctx, who.ID, p.Name())
	if err != nil {
		return nil, err
	}
	defer release()
	res, err := call(own, rctx, tool, args, cc)
	if err != nil {
		if rctx.Err() != nil && ctx.Err() == nil {
			return nil, errMemberPluginGone
		}
		return nil, err
	}
	res.Error = own.HidePaths(res.Error)
	if len(res.Data) > 0 {
		res.Data = []byte(own.HidePaths(string(res.Data)))
	}
	return res, nil
}

// memberDeviceRefusal is the answer to a member's device whose call did not
// start, code "" for any other error.
func memberDeviceRefusal(err error) (status int, code, msg string) {
	switch {
	case errors.Is(err, errMemberPluginBusy):
		return http.StatusTooManyRequests, ingestCodeRateLimited, "the plugin is busy; send it again in a moment"
	case errors.Is(err, errMemberPluginGone):
		return http.StatusNotFound, ingestCodeNotFound, "no such plugin is loaded"
	}
	return 0, "", ""
}

// noteChange records that what members have may have changed.
func (mp *memberPlugins) noteChange() {
	if mp != nil {
		mp.changes.Add(1)
	}
}

// changeCount only ever grows, like members.Store.Generation.
func (mp *memberPlugins) changeCount() uint64 {
	if mp == nil {
		return 0
	}
	return mp.changes.Load()
}

// device is member id's own plugin name as their devices find it, nil when
// they have none now. Nothing is started.
func (mp *memberPlugins) device(id, name string) *plugins.Plugin {
	if mp == nil {
		return nil
	}
	a, err := mp.allowed(id, mp.g.pluginList())
	if err != nil {
		return nil
	}
	p := plugins.Find(a.own, name)
	if p == nil || !p.Loaded() {
		return nil
	}
	return plugins.MemberDevice(p)
}

// devicePlugins names the plugins member id's devices may use, never nil.
func (mp *memberPlugins) devicePlugins(id string) []string {
	out := []string{}
	if mp == nil {
		return out
	}
	a, err := mp.allowed(id, mp.g.pluginList())
	if err != nil {
		return out
	}
	for _, p := range a.own {
		if p.Loaded() && plugins.MemberDevice(p).TakesDevices() {
			out = append(out, p.Name())
		}
	}
	return out
}

// enterOwn admits one call on member id's own instance of plugin, for a
// caller that is not a model's tool call: their device or a tap on their
// tile. The instance is checked to be theirs, and the plugin to be on for
// them still once a slot is free.
func (mp *memberPlugins) enterOwn(ctx context.Context, id, plugin string) (*plugins.Plugin, context.Context, func(), error) {
	if mp == nil {
		return nil, nil, nil, errMemberPluginGone
	}
	s, err := mp.load(ctx, id)
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, nil, errMemberPluginBusy
		}
		return nil, nil, nil, errMemberPluginGone
	}
	own := s.own(id, plugin)
	if own == nil {
		if s.set != nil && slices.Contains(s.set.Failed, plugin) {
			return nil, nil, nil, errMemberPluginFailed
		}
		return nil, nil, nil, errMemberPluginGone
	}
	rctx, release, err := mp.slot(ctx, id, plugin)
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, nil, errMemberPluginBusy
		}
		return nil, nil, nil, errMemberPluginGone
	}
	if a, err := mp.allowed(id, mp.g.pluginList()); err != nil || plugins.Find(a.own, plugin) == nil {
		release()
		return nil, nil, nil, errMemberPluginGone
	}
	return own, rctx, release, nil
}

// own is member id's own instance of plugin in the set, nil without one.
func (s *memberPluginSet) own(id, plugin string) *plugins.Plugin {
	if s.set == nil {
		return nil
	}
	for _, p := range s.set.Plugins {
		if p.Name() == plugin && p.Member() == id {
			return p
		}
	}
	return nil
}
