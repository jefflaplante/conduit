package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"sort"
	"strings"
	"syscall"
	"time"

	"conduit/internal/channels"
	"conduit/internal/hoststat"
	"conduit/internal/surface"
	"conduit/internal/top"
	"conduit/internal/version"
)

// The Services view of `conduit top` (docs/top.md, "Services"): the checks
// of GET /api/status and a few more, each with what is known, what is wrong
// and what the gateway can do about it now.

type servicePart struct{ topPart[top.Service] }

// newService starts a row from a check.
func newService(name, state, detail string) *servicePart {
	p := &servicePart{}
	p.v = top.Service{Name: name, State: state, Detail: detail}
	return p
}

func (p *servicePart) fact(name, format string, args ...any) {
	if t := fmt.Sprintf(format, args...); t != "" {
		p.v.Facts = append(p.v.Facts, top.Fact{Name: name, Text: t})
	}
}

// problem adds one, and what a person can do about it.
func (p *servicePart) problem(state, text, do string) {
	p.v.Problems = append(p.v.Problems, top.Problem{State: state, Text: text, Do: do})
}

// fix offers one; helps = it may put right what is wrong now.
func (p *servicePart) fix(helps bool, id, label, ask string, run func(context.Context) (string, error)) {
	p.fixes = append(p.fixes, topFix{Fix: top.Fix{ID: id, Label: label, Ask: ask, Helps: helps}, run: run})
}

// topServices returns the checks of a few seconds ago, and has them read
// again in the background when they are older: some ask the adapters, and a
// snapshot must not wait for one.
func (g *Gateway) topServices() []top.Service {
	s := &g.topSvc
	s.mu.Lock()
	first := s.servicesAt.IsZero()
	due := time.Since(s.servicesAt) > topServicesTTL && !s.refreshing
	s.refreshing = s.refreshing || due
	list := s.services
	s.mu.Unlock()
	if due {
		read := func() {
			l := g.readTopServices()
			s.mu.Lock()
			s.services, s.servicesAt, s.refreshing = l, time.Now(), false
			s.mu.Unlock()
		}
		if first {
			read()
			s.mu.Lock()
			list = s.services
			s.mu.Unlock()
		} else {
			go read()
		}
	}
	out := make([]top.Service, 0, len(list))
	for _, p := range list {
		v := p.v
		v.Fixes = offered(p.fixes)
		g.noteHealth(top.KindService, v.Name, v.State, v.Detail, &v.Health)
		out = append(out, v)
	}
	return out
}

func (g *Gateway) readTopServices() []servicePart {
	now := time.Now()
	var out []servicePart
	for _, make := range []func(time.Time) []*servicePart{
		g.gatewayParts, g.channelParts, g.schedulerParts, g.homeParts, g.mqttParts, g.listActionParts, g.pluginsParts,
		g.pushParts, g.cameraParts, g.aiParts, g.brainParts, g.searchParts, g.housekeepingParts, g.hostParts,
	} {
		for _, p := range make(now) {
			if p == nil {
				continue
			}
			if len(p.v.Problems) == 0 && (p.v.State == hoststat.Warn || p.v.State == hoststat.Crit) {
				p.problem(p.v.State, p.v.Detail, "")
			}
			out = append(out, *p)
		}
	}
	return out
}

func one(p *servicePart) []*servicePart { return []*servicePart{p} }

// ---- the gateway itself ----

func (g *Gateway) gatewayParts(now time.Time) []*servicePart {
	p := newService("gateway", hoststat.OK, "version "+version.Version)
	if g.monitoring != nil && g.monitoring.GatewayMetrics != nil {
		up := g.monitoring.GatewayMetrics.GetUptime().Round(time.Second)
		p.fact("Started", "%s", now.Add(-up).Local().Format("Mon Jan 2 15:04:05"))
	}
	p.fact("Version", "%s, commit %s", version.Version, version.GitCommit)
	g.reload.mu.Lock()
	path := g.reload.path
	g.reload.mu.Unlock()
	p.fact("Config", "%s", path)
	approved, due := true, false
	if path != "" {
		next, err := g.approvedConfigForReload(context.Background())
		if err != nil {
			approved = false
			p.v.State, p.v.Detail = hoststat.Warn, "the config file is not the approved one"
			p.problem(hoststat.Warn, "The config file is not the one you approved, so the gateway runs with the old one and would not start again: "+firstLine(err.Error()),
				"Look at the change with `conduit config lint`, then approve it with `conduit config accept`.")
		} else if cur := g.currentConfig(); cur != nil {
			if later := restartSections(cur, next); len(later) > 0 {
				due = true
				p.v.Detail += ", a restart is due"
				p.fact("Restart due", "changed in the file since the start: %s", strings.Join(later, ", "))
			}
		}
	}
	if g.shutdownMgr == nil {
		return one(p)
	}
	if approved {
		n := len(g.runningTurns())
		ask := "Clients and chats are cut off for some seconds, up to a minute while running turns end."
		if n > 0 {
			ask = fmt.Sprintf("%s %d now running: the gateway waits up to 30 seconds for them.", ask, n)
		}
		p.fix(due, "restart", "Restart the gateway", ask+" This screen connects again by itself.", g.restartSelf)
	}
	return one(p)
}

func (g *Gateway) runningTurns() []liveTurnView {
	live, _ := g.turns().LiveTurns()
	var out []liveTurnView
	for _, t := range live {
		if t.Running {
			out = append(out, t)
		}
	}
	return out
}

// restartSelf is `conduit restart` from inside.
func (g *Gateway) restartSelf(context.Context) (string, error) {
	if f := g.topSvc.restart; f != nil {
		return "Restarting.", f()
	}
	self, err := os.FindProcess(os.Getpid())
	if err == nil {
		err = self.Signal(syscall.SIGHUP)
	}
	return "Restarting.", err
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	return s
}

// ---- channels ----

func (g *Gateway) channelParts(now time.Time) []*servicePart {
	if g.channelManager == nil {
		return nil
	}
	st := g.channelManager.GetStatus()
	ids := make([]string, 0, len(st))
	for id := range st {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var out []*servicePart
	for _, id := range ids {
		c := st[id]
		state := hoststat.Warn
		switch c.Status {
		case channels.StatusOnline:
			state = hoststat.OK
		case channels.StatusError, channels.StatusOffline:
			state = hoststat.Crit
		}
		p := newService(id, state, strings.TrimSpace(string(c.Status)+"  "+c.Message))
		kind, _ := c.Details["type"].(string)
		if kind != id {
			p.fact("Kind", "%s", kind)
		}
		if n, ok := c.Details["message_count"].(int64); ok && n > 0 {
			p.fact("Messages", "%d since the gateway started", n)
		}
		if n, ok := c.Details["bot_username"].(string); ok && n != "" {
			p.fact("Bot", "@%s", strings.TrimPrefix(n, "@"))
		}
		if n, ok := seconds(c.Details["uptime_seconds"]); ok && n > 0 {
			p.fact("Up for", "%s", (time.Duration(n) * time.Second))
		}
		if n, ok := c.Details["attempts"].(int); ok {
			since, _ := c.Details["pending_since"].(time.Time)
			p.fact("Attempts", "%d since %s", n, since.Local().Format("Jan 2 15:04"))
		}
		if state != hoststat.OK {
			do := ""
			if kind == "telegram" || id == "telegram" {
				do = "When a new attempt fails too: is api.telegram.org reachable from here, and is the bot token in the channel's config still the one BotFather shows?"
			}
			p.problem(state, orText(c.Message, "The channel is "+string(c.Status)+"."), do)
		}
		// The terminals run through "tui": it is only touched when it is
		// not well.
		if state != hoststat.OK {
			p.fix(true, "reconnect", "Connect again", "", func(context.Context) (string, error) {
				if err := g.channelManager.EnsureAdapter(id); err != nil {
					return "", err
				}
				return channelNow(g, id)
			})
		} else if id != "tui" && kind != "tui" {
			p.fix(false, "reconnect", "Connect again", "It is well now. Messages that come in within the next seconds arrive late.", func(context.Context) (string, error) {
				if err := g.channelManager.RestartAdapter(id); err != nil {
					return "", err
				}
				return channelNow(g, id)
			})
		}
		out = append(out, p)
	}
	return out
}

func channelNow(g *Gateway, id string) (string, error) {
	c, ok := g.channelManager.GetStatus()[id]
	if !ok {
		return "", errors.New("the channel is not there any more")
	}
	if c.Status == channels.StatusError || c.Status == channels.StatusOffline {
		return "", errors.New(orText(c.Message, "it is still "+string(c.Status)))
	}
	return "It is " + string(c.Status) + ".", nil
}

func seconds(v any) (int64, bool) {
	switch n := v.(type) {
	case int64:
		return n, true
	case int:
		return int64(n), true
	case float64:
		return int64(n), true
	}
	return 0, false
}

func orText(s, other string) string {
	if strings.TrimSpace(s) == "" {
		return other
	}
	return s
}

func (g *Gateway) schedulerParts(time.Time) []*servicePart {
	sc, ok := g.scheduler.(interface {
		Next() (int, string, time.Time)
	})
	if !ok {
		return nil
	}
	n, name, at := sc.Next()
	d := fmt.Sprintf("%d jobs", n)
	if name != "" {
		d += fmt.Sprintf(", next %s at %s", name, at.Local().Format("15:04:05"))
	}
	p := newService("scheduler", hoststat.OK, d)
	p.fact("Jobs", "%d switched on; view 6 has them all", n)
	if name != "" {
		p.fact("Next", "%s, %s", name, at.Local().Format("Mon Jan 2 15:04:05"))
	}
	open := 0
	for _, f := range g.topFailures() {
		if f.State != top.FailureResolved {
			open++
		}
	}
	if open > 0 {
		p.fact("Failures", "%d to look at in view 9", open)
	}
	return one(p)
}

// ---- home devices and MQTT ----

func (g *Gateway) homeParts(now time.Time) []*servicePart {
	c, crit, warn, ok := g.homeProblems(now)
	if !ok {
		return nil
	}
	h, st := g.homeEntities, g.HomeStatus()
	p := newService(c.Name, c.State, c.Detail)
	p.fact("Entities", "%d, %d available, %d controllable", st.Entities, st.Available, st.Controllable)
	if h.usesMQTT {
		last := "none yet"
		if n := h.lastSource.Load(); n > 0 {
			last = "last message " + max(now.Sub(time.Unix(0, n)), 0).Round(time.Second).String() + " ago"
		}
		p.fact("Over MQTT", "%s", last)
	}
	if st.Zigbee2MQTT && !st.DevicesAt.IsZero() {
		p.fact("Zigbee", "device list of %s", st.DevicesAt.Local().Format("Jan 2 15:04:05"))
	}
	if h.ha != nil || h.haErr != "" {
		if cfg := g.currentConfig(); cfg != nil && cfg.Home.HomeAssistant != nil {
			p.fact("Address", "%s", plainURL(cfg.Home.HomeAssistant.URL))
		}
		p.fact("Assistant", "%s", strings.TrimPrefix(h.homeAssistantFacts(now).detail, "home assistant: "))
		if h.haErr != "" {
			p.fact("Not started", "%s", h.haErr)
		} else if x := h.ha.transport; x != nil {
			if hl := x.Health(); !hl.Connected {
				p.fact("Last error", "%s", hl.LastError)
			}
		}
	}
	for _, t := range crit {
		p.problem(hoststat.Crit, t, homeAdvice(t))
	}
	for _, t := range warn {
		p.problem(hoststat.Warn, t, homeAdvice(t))
	}
	if h.ha != nil {
		label, ask := "Connect to Home Assistant again", ""
		if h.ha.src.Connected() {
			ask = "It is connected now. For some seconds its devices take no commands and show their last states."
		} else if h.ha.authInvalid.Load() {
			ask = "Home Assistant rejected the token before, and may block this address after repeated failures. Correct the token first, unless the fault was on its side."
		}
		p.fix(homeHelps(p, "home assistant"), "reconnect", label, ask, func(ctx context.Context) (string, error) { return h.reconnectHA(ctx) })
	}
	if h.usesMQTT && len(crit)+len(warn) > 0 && g.mqttService != nil {
		p.fix(homeHelps(p, "mqtt"), "mqtt", "Connect to the MQTT broker again", mqttAsk(g.mqttService.Status().Connected), g.reconnectMQTT)
	}
	return one(p)
}

// homeHelps reports whether connecting to Home Assistant, or to the MQTT
// broker, again may end one of p's problems.
func homeHelps(p *servicePart, what string) bool {
	about := map[string][]string{
		"home assistant": {"rejected the access token", "not connected", "disconnected for", "REST fallback", "registry change", "elements dropped", "transport stopped"},
		"mqtt":           {"MQTT broker", "zigbee2mqtt device list"},
	}[what]
	for _, pr := range p.v.Problems {
		for _, a := range about {
			if strings.Contains(pr.Text, a) {
				return true
			}
		}
	}
	return false
}

func homeAdvice(t string) string {
	has := func(s string) bool { return strings.Contains(t, s) }
	switch {
	case has("rejected the access token"):
		return "Make a long-lived token in Home Assistant (your profile, Security), put it where home.home_assistant.token takes it from and restart the gateway."
	case has("transport stopped"):
		return "The gateway's log names the cause."
	case has("failed to start"):
		return "Correct home.home_assistant in the config, approve it and restart the gateway."
	case has("MQTT broker"):
		return "Is the broker running, and does mqtt.broker_url name it?"
	case has("dispatcher"):
		return "Only a restart of the gateway starts it again."
	case has("publish_allowed"):
		return "Set mqtt.publish_allowed to true when devices should take commands; otherwise this is as you want it."
	case has("zigbee2mqtt device list"):
		return "zigbee2mqtt keeps its list on the broker: is it running, and is home.zigbee2mqtt.base_topic its topic?"
	case has("REST fallback"), has("not connected"), has("disconnected for"):
		return "Is Home Assistant running and reachable from here? The gateway keeps trying by itself."
	case has("registry change"), has("elements dropped"):
		return "Connecting again reads the whole registry. When it comes back, the gateway's log names the cause."
	case has("plain http"):
		return "Use an https address in home.home_assistant.url. On a network you trust it can stay."
	}
	return ""
}

func (h *homeEntities) reconnectHA(ctx context.Context) (string, error) {
	if err := h.ha.restart(h.logger); err != nil {
		return "", err
	}
	t := time.NewTicker(200 * time.Millisecond)
	defer t.Stop()
	for end := time.Now().Add(30 * time.Second); time.Now().Before(end); {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-t.C:
		}
		switch {
		case h.ha.authInvalid.Load():
			return "", errors.New("the access token was rejected by Home Assistant")
		case h.ha.stopped.Load():
			return "", errors.New("the connection ended; the gateway's log says why")
		case h.ha.src.Connected():
			return "Connected.", nil
		}
	}
	why := ""
	if h.ha.transport != nil {
		why = h.ha.transport.Health().LastError
	}
	return "", errors.New("no connection yet, the gateway keeps trying: " + orText(why, "no answer"))
}

func mqttAsk(connected bool) string {
	if connected {
		return "It is connected now. Messages of the next moment are missed; the retained ones come again."
	}
	return ""
}

func (g *Gateway) reconnectMQTT(ctx context.Context) (string, error) {
	up, err := g.mqttService.Reconnect(ctx)
	if err != nil {
		return "", err
	}
	if !up {
		return "", errors.New("the broker does not answer yet; the gateway keeps trying")
	}
	return "Connected.", nil
}

func (g *Gateway) mqttParts(time.Time) []*servicePart {
	if g.mqttService == nil {
		return nil
	}
	st := g.mqttService.Status()
	p := newService("mqtt", hoststat.OK, fmt.Sprintf("connected, %d topics heard", st.ActiveTopics))
	p.fact("Broker", "%s", plainURL(st.BrokerURL))
	p.fact("Listens to", "%s", strings.Join(st.SubscribedTopics, ", "))
	p.fact("Heard", "%d messages on %d topics", st.TotalEvents, st.ActiveTopics)
	pub := "off"
	if st.PublishAllowed {
		pub = "on"
	}
	p.fact("Publishing", "%s", pub)
	if !st.Connected {
		p.v.State, p.v.Detail = hoststat.Crit, "not connected to the broker"
		p.problem(hoststat.Crit, "The broker does not answer.", "Is it running, and do mqtt.broker_url, username and password fit it? The gateway keeps trying, at most two minutes apart.")
	}
	p.fix(!st.Connected, "reconnect", "Connect again", mqttAsk(st.Connected), g.reconnectMQTT)
	return one(p)
}

// plainURL is an address without a password in it.
func plainURL(s string) string {
	u, err := url.Parse(s)
	if err != nil {
		return "(not a valid address)"
	}
	u.User, u.RawQuery, u.Fragment = nil, "", ""
	return u.String()
}

// ---- actions on list rows ----

func (g *Gateway) listActionParts(now time.Time) []*servicePart {
	c, ok := g.itemActionsCheck(now)
	if !ok {
		return nil
	}
	ia := &g.itemActions
	p := newService(c.Name, c.State, c.Detail)
	n, err := ia.q.counts()
	if err != nil {
		p.problem(hoststat.Crit, "The queue in gateway.db cannot be read.", "`conduit maintenance run-task db_integrity` checks the database.")
		return one(p)
	}
	p.fact("Waiting", "%d, and %d for the agent", n.waiting, n.forAgent)
	if n.failed > 0 {
		p.fact("Failed", "%d rows still show it", n.failed)
		failed, _ := ia.q.query("state = 'failed' AND settled = 0 ORDER BY enqueued_at DESC LIMIT 5")
		for _, e := range failed {
			if who, _ := surface.SplitTileKey(e.WidgetID); who != "" {
				continue // a member's own
			}
			p.problem(hoststat.Crit, fmt.Sprintf("%s on a row of %s: %s", e.Action, e.WidgetID, orText(e.Error, "failed")), "")
		}
		if len(p.v.Problems) == 0 {
			p.problem(hoststat.Crit, fmt.Sprintf("%d failed on members' tiles.", n.failed), "")
		}
		p.fix(true, "clear", "Take the failure marks off the rows", "", g.clearFailedItems)
	}
	stalled := strings.Contains(c.Detail, "stalled")
	if stalled {
		p.problem(hoststat.Crit, "The worker that carries out the actions has stopped.", "")
	}
	if stalled || c.State != hoststat.OK && n.waiting > 0 {
		p.fix(true, "restart", "Start the worker again", "", func(ctx context.Context) (string, error) {
			stop, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			g.stopItemActions(stop)
			g.startItemActions(g.lifecycleCtx())
			g.itemActions.nudge()
			return "It works through the queue.", nil
		})
	}
	return one(p)
}

// clearFailedItems takes the marks off; what failed is not tried again.
func (g *Gateway) clearFailedItems(context.Context) (string, error) {
	ia := &g.itemActions
	list, err := ia.q.query("state = 'failed' AND settled = 0")
	if err != nil {
		return "", errors.New("the queue cannot be read")
	}
	ids := make([]string, len(list))
	for i, e := range list {
		ids[i] = e.OpID
	}
	if err := ia.q.settle(ids); err != nil {
		return "", errors.New("the queue cannot be written")
	}
	for _, e := range list {
		g.emitItemState(e.key(), false)
	}
	return fmt.Sprintf("%d cleared. What failed was not done: swipe the row again if it still should be.", len(list)), nil
}

func (g *Gateway) pluginsParts(time.Time) []*servicePart {
	c, ok := g.pluginsCheck()
	if !ok {
		return nil
	}
	p := newService(c.Name, c.State, c.Detail)
	p.fact("Each one", "is in view 4, with its own fixes")
	if g.tools != nil {
		p.fact("Tools", "%d registered", len(g.tools.PluginToolNames()))
		for _, t := range g.tools.PluginToolRejections() {
			p.problem(hoststat.Warn, "A tool was refused: "+t, "Two tools cannot have one name: rename it in the plugin.")
		}
	}
	for _, v := range g.readTopPlugins() {
		if v.v.State == "error" || v.v.State == hoststat.Warn {
			p.problem(hoststat.Warn, v.v.Name+": "+v.v.Detail, "")
		}
	}
	if n := g.memberPlugins.problems(); n > 0 {
		p.problem(hoststat.Warn, fmt.Sprintf("%d members' copies do not work.", n), "The gateway's log names the plugin and the reason.")
	}
	p.fix(c.State != hoststat.OK, "reload", "Load every plugin again", "", g.reloadPluginsFix)
	return one(p)
}

// ---- push, cameras ----

func (g *Gateway) pushParts(time.Time) []*servicePart {
	c, ok := g.pushCheck()
	if !ok {
		return nil
	}
	p := newService(c.Name, c.State, c.Detail)
	for env, e := range g.pushKeyErrs {
		p.problem(c.State, fmt.Sprintf("The %s key did not load: %s", env, e), "Correct the key under push in the config and restart the gateway. `conduit push status` checks it.")
	}
	if g.push == nil {
		return one(p)
	}
	paused := false
	for _, e := range g.push.Status().Environments {
		p.fact(string(e.Environment), "key …%s", e.KeyIDSuffix)
		if e.BreakerOpen {
			paused = true
			p.problem(hoststat.Warn, fmt.Sprintf("Apple refused the gateway's key for %s (%s); nothing is sent for five minutes.", e.Environment, e.LastFault),
				"When it comes back: is the key still valid in the Apple developer account, and do key_id and team_id belong to it?")
		}
	}
	if devs, err := g.push.Store().List(context.Background(), ""); err == nil {
		p.fact("Devices", "%d", len(devs))
	}
	if paused {
		p.fix(true, "resume", "Send to Apple again now", "", func(context.Context) (string, error) {
			g.push.Resume()
			return "The next notification is sent again; `conduit push test <device>` tries one.", nil
		})
	}
	return one(p)
}

func (g *Gateway) cameraParts(time.Time) []*servicePart {
	c, ok := g.camerasCheck()
	if !ok {
		return nil
	}
	p := newService(c.Name, c.State, c.Detail)
	if g.cameras == nil {
		p.problem(c.State, c.Detail, "Correct cameras in the config and restart the gateway.")
		return one(p)
	}
	st := g.cameras.Stats()
	p.fact("Cameras", "%d online, %d offline", st.Cameras-st.Offline, st.Offline)
	if st.Watched > 0 {
		p.fact("Pictures", "%d kept fresh, the oldest %s old", st.Watched, st.Oldest.Round(time.Second))
	}
	if st.Rate > 0 {
		p.fact("Pace", "at most %.1f requests a second", st.Rate)
	}
	feed := "connected"
	if !st.Events {
		feed = "not connected"
	}
	p.fact("Detections", "%s", feed)
	if g.detections != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if t, err := g.detections.Totals(ctx); err == nil {
			p.fact("Kept", "%d detections, %d stills (%d MB)", t.Detections, t.Stills, t.Bytes>>20)
		}
	}
	if st.Asked && !st.Console.OK {
		do := "Is the console running and reachable from here?"
		switch st.Console.Cause {
		case "auth":
			do = "Make a new API key in the console and put it where cameras.api_key takes it from; then restart the gateway."
		case "rate_limited":
			do = "The console limits requests; the gateway slows down by itself."
		}
		p.problem(hoststat.Warn, fmt.Sprintf("The console has not answered since %s (%s).", time.UnixMilli(st.Console.Since).Local().Format("Jan 2 15:04:05"), st.Console.Cause), do)
	}
	if st.Late > 0 {
		p.problem(hoststat.Warn, fmt.Sprintf("%d cameras give no new picture.", st.Late), "")
	}
	recorded := true
	if f := g.footage(); f != nil {
		state := f.State()
		recorded = state == "ok"
		switch state {
		case "ok":
			p.fact("Recorded", "signed in, %d playing", f.Playing())
		case "refused":
			p.problem(hoststat.Warn, "Recorded video: the console refuses the user.", "Do cameras.username and cameras.password still fit? After a change restart the gateway. Several refusals can lock the user.")
		case "no_right":
			p.problem(hoststat.Warn, "Recorded video: the user may not see the cameras.", "Give the user a role with the right to view them in the console.")
		case "unreadable":
			p.problem(hoststat.Warn, "Recorded video: the console answers in a way this version does not know.", "`conduit cameras probe` shows which part.")
		default:
			p.problem(hoststat.Warn, "Recorded video: no answer to the sign-in.", "")
		}
	}
	if c.State != hoststat.OK || !st.Events || !recorded {
		p.fix(true, "retry", "Ask the console again now", "", func(ctx context.Context) (string, error) {
			if err := g.cameras.Retry(ctx); err != nil {
				return "", err
			}
			s := g.cameras.Stats()
			return fmt.Sprintf("It answers: %d online, %d offline.", s.Cameras-s.Offline, s.Offline), nil
		})
	}
	return one(p)
}
