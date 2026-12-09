package gateway

import (
	"fmt"
	"strings"
	"time"
)

// Home Assistant's part of the "home" check (rich_client_entities_health.go):
//
//   - crit: the token was rejected (auth_invalid: the transport has
//     stopped for good), the transport stopped for another reason, the
//     source failed to start, no connection within haConnectGrace of
//     startup, or disconnected for longer than haConnectGrace;
//   - warn: states come from the REST fallback (read-only, up to 30 s
//     old), a registry change has waited over 30 s for a refresh (those
//     entities take no commands), registry elements were dropped (the
//     source fails closed on them), or the URL is plain http;
//   - ok otherwise.
//
// The detail holds counts only: entities taken, skipped by reason, the
// zigbee2mqtt devices Home Assistant also knows, reconnects. Never a name
// or the URL's host.

// haConnectGrace is how long the source may be without its WebSocket (at
// startup, or after losing it) before the check is crit.
const haConnectGrace = 60 * time.Second

type haFacts struct {
	crit, warn []string
	detail     string
}

func (h *homeEntities) homeAssistantFacts(now time.Time) haFacts {
	w := h.ha
	if w == nil {
		return haFacts{crit: []string{"home assistant source failed to start"}, detail: "home assistant: not running"}
	}
	var f haFacts
	var hl struct {
		via                       string
		plain, authInvalid, stale bool
		dropped                   int
		reconnects                int64
	}
	if w.transport != nil {
		x := w.transport.Health()
		hl.via, hl.plain, hl.authInvalid, hl.stale = x.Via, x.PlainHTTP, x.AuthInvalid, x.RegistryPendingStale
		hl.dropped = x.Dropped.Entries + x.Dropped.Devices + x.Dropped.Areas
		hl.reconnects = x.Reconnects
	}
	connected := w.src.Connected()
	state := "connected via websocket"
	down := w.downSince.Load()
	switch {
	case w.authInvalid.Load() || hl.authInvalid:
		f.crit = append(f.crit, "home assistant rejected the access token (not retrying)")
		state = "stopped"
	case w.stopped.Load():
		f.crit = append(f.crit, "home assistant transport stopped")
		state = "stopped"
	case !w.everUp.Load():
		state = "waiting for home assistant"
		if now.Sub(w.startedAt) >= haConnectGrace {
			f.crit = append(f.crit, fmt.Sprintf("home assistant not connected after %s", haConnectGrace))
			state = "never connected"
		}
	case !connected && down > 0:
		gone := max(now.Sub(time.Unix(0, down)), 0)
		state = "disconnected for " + gone.Round(time.Second).String()
		if gone > haConnectGrace {
			f.crit = append(f.crit, "home assistant "+state)
		}
	}
	if hl.via == "rest" {
		f.warn = append(f.warn, "home assistant states from the REST fallback (read-only, up to 30s old)")
	}
	st := w.src.Stats()
	if st.PendingStale || hl.stale {
		f.warn = append(f.warn, "a home assistant registry change has waited over 30s (those entities take no commands)")
	}
	if hl.dropped > 0 {
		f.warn = append(f.warn, fmt.Sprintf("%d home assistant registry elements dropped", hl.dropped))
	}
	if hl.plain {
		f.warn = append(f.warn, "home assistant url is plain http (token and commands unencrypted)")
	}

	parts := []string{state}
	if w.readOnly {
		parts = append(parts, "read-only")
	}
	parts = append(parts, fmt.Sprintf("%d taken", st.Taken))
	var skipped []string
	for _, s := range []struct {
		n    int
		what string
	}{
		{st.OverLimit, "over max_entities"}, {st.Disabled, "disabled"}, {st.Hidden, "hidden"},
		{st.Category, "config/diagnostic"}, {st.Excluded, "excluded"}, {st.InvalidID, "invalid id"},
		{st.Zigbee, "zigbee2mqtt"}, {st.Unresolved, "unresolved"}, {st.NoState, "no state"},
		{st.OtherDomain, "other domain"}, {st.Untracked, "untracked"},
	} {
		if s.n > 0 {
			skipped = append(skipped, fmt.Sprintf("%d %s", s.n, s.what))
		}
	}
	if len(skipped) > 0 {
		parts = append(parts, "skipped "+strings.Join(skipped, ", "))
	}
	if st.PendingRegistry > 0 || st.PendingAll {
		parts = append(parts, fmt.Sprintf("%d pending a registry refresh", st.PendingRegistry))
		if st.PendingAll {
			parts[len(parts)-1] = "all pending a registry refresh"
		}
	}
	parts = append(parts, fmt.Sprintf("%d zigbee2mqtt devices in home assistant", len(w.src.ZigbeeIEEE())),
		fmt.Sprintf("%d reconnects", hl.reconnects))
	f.detail = "home assistant: " + strings.Join(parts, ", ")
	return f
}
