package gateway

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"conduit/internal/agent"
	"conduit/internal/channels"
	"conduit/internal/members"
	"conduit/internal/principal"
	"conduit/internal/protocol"
	"conduit/internal/sessions"
	"conduit/internal/threads"
	"conduit/internal/tools/scheduling"
	"conduit/internal/tools/types"
)

// Members' reminders and scheduled tasks. Each member's are in their own
// members/<id>/reminders.json (members/reminders.go), never among the
// owner's scheduler jobs, which can run shell commands. One loop looks
// every few seconds at what is due. A plain reminder is its text; a task is
// one turn of the member's in a session of its own (their model, their
// tools, their limits, behind everyone who is waiting), deleted once its
// answer is in the conversation the task was made in. What comes out goes
// to the member and nobody else (deliverToMember).

const (
	reminderCheckEvery = 5 * time.Second
	reminderTries      = 3
	reminderRetryAfter = 2 * time.Minute
	reminderTaskTime   = 20 * time.Minute
	// reminderLate is from when on a message says that it is late;
	// reminderStale drops a run of a repeating one (a server that was off,
	// a member who was disabled).
	reminderLate  = 10 * time.Minute
	reminderStale = 24 * time.Hour
)

// memberReminderLoop is the state of the loop.
type memberReminderLoop struct {
	mu      sync.Mutex
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	running map[string]bool
	// done holds what was delivered but could not be recorded, so that a
	// full disk does not repeat it every few seconds.
	done map[string]time.Time
	// tiles are the refreshes of members' tiles (member_tile_refresh.go).
	tiles     map[string]*tileRefresh
	tilesNext time.Time
}

func (g *Gateway) startMemberReminders(ctx context.Context) {
	l := &g.memberReminderLoop
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.cancel != nil {
		return
	}
	ctx, l.cancel = context.WithCancel(ctx)
	l.wg.Add(1)
	go func() {
		defer l.wg.Done()
		t := time.NewTicker(reminderCheckEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-t.C:
				g.runSafe("member_reminders", nil, func() { g.runDueReminders(ctx, now) })
				g.runSafe("member_tile_refresh", nil, func() { g.runDueTileRefreshes(ctx, now) })
			}
		}
	}()
}

func (g *Gateway) stopMemberReminders(ctx context.Context) {
	l := &g.memberReminderLoop
	l.mu.Lock()
	cancel := l.cancel
	l.cancel = nil
	l.mu.Unlock()
	if cancel == nil {
		return
	}
	cancel()
	done := make(chan struct{})
	go func() { l.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// runDueReminders starts every reminder that is due at now and not running.
func (g *Gateway) runDueReminders(ctx context.Context, now time.Time) {
	if g.members == nil || g.draining() {
		return
	}
	l := &g.memberReminderLoop
	for _, m := range g.members.Active() {
		if !m.RemindersOn() {
			continue
		}
		items, err := g.members.Reminders(m.ID)
		if err != nil {
			g.logger.Warn("members: reminders cannot be read", "component", "members", "principal", m.ID, "error", err)
			continue
		}
		p, err := principal.Member(m.ID)
		if err != nil {
			continue
		}
		for _, r := range items {
			key := m.ID + "/" + r.ID
			l.mu.Lock()
			start := r.Due(now) && !l.running[key] && !l.done[key].Equal(r.At)
			if start {
				if l.running == nil {
					l.running, l.done = map[string]bool{}, map[string]time.Time{}
				}
				l.running[key] = true
				l.wg.Add(1)
			}
			l.mu.Unlock()
			if !start {
				continue
			}
			go func() {
				defer l.wg.Done()
				defer func() {
					l.mu.Lock()
					delete(l.running, key)
					l.mu.Unlock()
				}()
				g.runSafe("member_reminder", nil, func() { g.runReminder(ctx, p, r, now) })
			}()
		}
	}
}

// runReminder does one run of r, which was due at r.At.
func (g *Gateway) runReminder(ctx context.Context, p principal.Principal, r members.Reminder, now time.Time) {
	late := now.Sub(r.At)
	if r.Schedule != "" && late > reminderStale {
		g.finishReminder(p, r, now, false)
		return
	}
	// The run is counted before it begins, so one that takes the gateway
	// down is not begun for ever.
	err := g.members.ChangeReminders(p.ID, func(b *members.ReminderBook) error {
		cur := b.Get(r.ID)
		if cur == nil || !cur.At.Equal(r.At) {
			return members.ErrNoReminder // deleted since
		}
		cur.Tries++
		r = *cur
		return nil
	})
	if err != nil {
		if !errors.Is(err, members.ErrNoReminder) {
			g.logger.Warn("members: a reminder was not begun", "component", "members", "principal", p.ID, "error", err)
		}
		return
	}
	text, meta := "Reminder: "+r.Text, map[string]string(nil)
	if r.Task {
		if r.Tries > reminderTries {
			err = errors.New("begun too often without finishing")
		} else {
			text, meta, err = g.runReminderTask(ctx, p, r)
		}
		if ctx.Err() != nil {
			return // the gateway stops; it runs again after the start
		}
		if err != nil {
			if r.Tries < reminderTries {
				g.retryReminder(p, r, now, err)
				return
			}
			g.logger.Warn("members: a scheduled task failed", "component", "members", "principal", p.ID, "reminder", r.ID, "error", err)
			g.auditReminder(p, r.ID, "failed", r.Task, false)
			text, meta = "I could not do this scheduled task: "+r.Text, nil
		}
	}
	if text != "" { // "" = the task had nothing to say
		if late > reminderLate {
			text += "\n(This was due " + r.At.In(time.Local).Format("Monday 15:04") + ".)"
		}
		if err := g.deliverToMember(ctx, p, r, text, meta); err != nil {
			if r.Tries < reminderTries {
				g.retryReminder(p, r, now, err)
				return
			}
			g.logger.Error("members: a reminder could not be delivered", "component", "members", "principal", p.ID, "reminder", r.ID, "error", err)
			g.auditReminder(p, r.ID, "failed", r.Task, false)
		}
	}
	g.finishReminder(p, r, now, true)
}

func (g *Gateway) retryReminder(p principal.Principal, r members.Reminder, now time.Time, cause error) {
	g.logger.Warn("members: a reminder is tried again", "component", "members", "principal", p.ID, "reminder", r.ID, "tries", r.Tries, "error", cause)
	at := now.Add(time.Duration(r.Tries) * reminderRetryAfter)
	if err := g.members.ChangeReminders(p.ID, func(b *members.ReminderBook) error {
		if cur := b.Get(r.ID); cur != nil && cur.At.Equal(r.At) {
			cur.NotBefore = &at
		}
		return nil
	}); err != nil {
		g.logger.Warn("members: a reminder's next try was not saved", "component", "members", "principal", p.ID, "error", err)
	}
}

// finishReminder moves r to its next time, or removes it.
func (g *Gateway) finishReminder(p principal.Principal, r members.Reminder, now time.Time, ran bool) {
	err := g.members.ChangeReminders(p.ID, func(b *members.ReminderBook) error {
		cur := b.Get(r.ID)
		if cur == nil || !cur.At.Equal(r.At) {
			return nil
		}
		if r.Schedule == "" {
			b.Remove(r.ID)
			return nil
		}
		next, err := scheduling.NextTime(r.Schedule, now)
		if err != nil {
			b.Remove(r.ID) // cannot happen for a schedule Set accepted
			return nil
		}
		cur.At, cur.Tries, cur.NotBefore = next, 0, nil
		if ran {
			cur.LastRun = &now
		}
		return nil
	})
	if err != nil {
		l := &g.memberReminderLoop
		l.mu.Lock()
		if l.done == nil {
			l.done = map[string]time.Time{}
		}
		l.done[p.ID+"/"+r.ID] = r.At
		l.mu.Unlock()
		g.logger.Error("members: a reminder's run was not recorded; it does not run again before the next start", "component", "members", "principal", p.ID, "reminder", r.ID, "error", err)
	}
	if ran {
		g.auditReminder(p, r.ID, "sent", r.Task, true)
	}
}

func (g *Gateway) auditReminder(p principal.Principal, id, action string, task, ok bool) {
	e := members.Event{Event: members.EventReminder, Principal: p.ID, Item: id, Action: action, OK: members.Bool(ok)}
	if task {
		e.Tier = "task"
	}
	g.auditMember(e)
}

// reminderTaskPrompt begins a scheduled task's turn.
const reminderTaskPrompt = "This is a scheduled task the person set up earlier. They are not here now, so do not ask anything. " +
	"Do it, and answer with the message they should get: the result, no introduction. " +
	"If the task says to write only under some condition and it is not met, answer NO_REPLY.\n\nThe task: "

// runReminderTask works on r in a session of its own and returns the answer
// with the metadata it was stored with ("" = nothing to say).
func (g *Gateway) runReminderTask(ctx context.Context, p principal.Principal, r members.Reminder) (string, map[string]string, error) {
	return g.runMemberBackground(ctx, p, r.ID, "member-reminder", reminderTaskPrompt+r.Text)
}

// runMemberBackground runs prompt as a turn of p's that nobody waits for, in
// a session of its own that is deleted afterwards (name is part of its key).
func (g *Gateway) runMemberBackground(ctx context.Context, p principal.Principal, name, job, prompt string) (string, map[string]string, error) {
	key := fmt.Sprintf(agent.CronSessionKeyPrefix+"%s-%s_%d", p.ID, name, uniqueNano())
	if _, err := g.sessions.GetOrCreateSessionByKey(key, memberUserPrefix+p.ID, "cron"); err != nil {
		return "", nil, err
	}
	defer func() {
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), scheduledSessionCleanupTimeout)
		defer cancel()
		if _, err := g.sessions.DeleteScheduledSession(dctx, key); err != nil {
			g.logger.Warn("members: a finished task's session was not deleted", "component", "members", "principal", p.ID, "error", err)
		}
	}()
	if _, err := g.sessions.StampSessionPrincipal(key, p.ID); err != nil {
		return "", nil, err
	}
	// Read again: the turn needs the session with its principal on it.
	session, err := g.sessions.GetSession(key)
	if err != nil {
		return "", nil, err
	}
	res := g.turns().Run(ctx, TurnRequest{
		Session: session, Text: prompt, NonInteractiveSource: "cron", Background: true,
		ScheduledJob: job, SkipReflection: true, Principal: p,
	}, discardTurnSink{})
	switch {
	case res.Err != nil:
		return "", nil, res.Err
	case res.Dropped || res.Cancelled:
		return "", nil, errors.New("the turn was stopped")
	case res.Silent || res.Empty || strings.TrimSpace(res.Content) == "" || channels.IsSilentResponse(res.Content):
		return "", nil, nil
	}
	// What the reply was stored with (what it read from others, its
	// pictures) belongs to the copy in the conversation too.
	var meta map[string]string
	if msgs, err := g.sessions.GetMessages(key, 10); err == nil {
		for _, m := range msgs {
			if m.ID == res.ReplyMessageID {
				meta = m.Metadata
			}
		}
	}
	return res.Content, meta, nil
}

// deliverToMember writes text as the assistant's message into p's
// conversation r was made in (their main chat when it is gone) and shows it
// where that conversation is: on their connected apps, in their Telegram
// chat, and their phone is notified. When none of that reaches them now, it
// also goes to every chat paired to p. Only an error means that nothing was
// delivered.
func (g *Gateway) deliverToMember(ctx context.Context, p principal.Principal, r members.Reminder, text string, meta map[string]string) error {
	s, err := g.memberConversation(ctx, p, r.SessionKey)
	if err != nil {
		return err
	}
	md := map[string]string{"source": "reminder"}
	for k, v := range meta {
		if k != "source" {
			md[k] = v
		}
	}
	if _, err := g.addOutOfTurnMessage(s.Key, "assistant", text, md); err != nil {
		return err
	}
	seen := g.pushReminder(p, s.Key, r.ID, r.Task)
	for _, c := range g.threadClients(p.ID) {
		seen = seen || c.pushLooking() // not a Mac app nobody has in front
	}
	for _, c := range g.memberClients(p) {
		if !c.ThreadsCapable() && (c.SessionKey() == s.Key || c.Watches(s.Key)) {
			g.sendToClient(c, &protocol.CommandResponse{
				BaseMessage: protocol.BaseMessage{Type: protocol.TypeCommandResponse, ID: fmt.Sprintf("rem_%d", uniqueNano()), Timestamp: time.Now()},
				SessionKey:  s.Key, Command: "reminder", Response: text})
			seen = true
		}
	}
	adapters, chats := g.relayTelegramChats(p)
	if slices.Contains(adapters, s.ChannelID) {
		adapters = []string{s.ChannelID}
		if slices.Contains(chats, s.UserID) {
			chats = []string{s.UserID}
		}
	} else if seen {
		return nil
	}
	for _, a := range adapters {
		for _, chat := range chats {
			if err := g.channelManager.SendMessageSync(&protocol.OutgoingMessage{
				BaseMessage: protocol.BaseMessage{Type: protocol.TypeOutgoingMessage, ID: fmt.Sprintf("rem_%d", uniqueNano()), Timestamp: time.Now()},
				ChannelID:   a, UserID: chat, Text: text}); err != nil {
				// It is in the conversation; sending it again would
				// write it twice.
				g.logger.Warn("members: a reminder did not reach a chat", "component", "members", "principal", p.ID, "error", err)
			}
		}
	}
	return nil
}

// memberConversation is p's session with key, or else their main chat.
func (g *Gateway) memberConversation(ctx context.Context, p principal.Principal, key string) (*sessions.Session, error) {
	usable := func(key string) *sessions.Session {
		if key == "" || isScheduledSessionKey(key) {
			return nil
		}
		s, err := g.sessions.GetSession(key)
		if err != nil {
			return nil
		}
		if owner, rec := sessionPrincipal(s); !rec || owner != p {
			return nil
		}
		// An archived thread comes back; with no room for it, the main
		// chat takes the message.
		if g.threadTurnGate(key) != nil {
			return nil
		}
		return s
	}
	if s := usable(key); s != nil {
		return s, nil
	}
	if svc := g.threadsActive(); svc != nil {
		if t, err := svc.store.Get(ctx, p.ID, threads.MainID); err == nil {
			if s := usable(t.SessionKey); s != nil {
				return s, nil
			}
		}
	}
	uid := memberUserPrefix + p.ID
	return g.sessions.GetOrCreatePrincipalSession(uid, wsChatChannel(uid), p.ID, false)
}

// memberClients returns p's open connections.
func (g *Gateway) memberClients(p principal.Principal) []*Client {
	if g.ws == nil || g.memberRefusal(p) != nil {
		return nil
	}
	g.ws.ClientMu.RLock()
	defer g.ws.ClientMu.RUnlock()
	var out []*Client
	for _, c := range g.ws.Clients {
		if c.TurnPrincipal() == p && !c.Gone() {
			out = append(out, c)
		}
	}
	return out
}

// memberReminders is types.ReminderService for one member.
type memberReminders struct {
	g *Gateway
	p principal.Principal
}

// remindersFor is the member's service, nil when they have no reminders.
func (g *Gateway) remindersFor(p principal.Principal) types.ReminderService {
	if m, err := g.memberFor(p); err != nil || !m.RemindersOn() {
		return nil
	}
	return memberReminders{g, p}
}

var errRemindersFailed = errors.New("the reminders could not be read or saved right now")

// failure keeps paths and file errors out of what the member is told.
func (r memberReminders) failure(err error) error {
	for _, known := range []error{members.ErrReminderLimit, members.ErrNoReminder} {
		if errors.Is(err, known) {
			return known
		}
	}
	r.g.logger.Error("members: reminders failed", "component", "members", "principal", r.p.ID, "error", err)
	return errRemindersFailed
}

func (r memberReminders) List(context.Context) ([]types.Reminder, error) {
	items, err := r.g.members.Reminders(r.p.ID)
	if err != nil {
		return nil, r.failure(err)
	}
	out := make([]types.Reminder, len(items))
	for i, it := range items {
		out[i] = reminderView(it)
	}
	slices.SortStableFunc(out, func(a, b types.Reminder) int { return a.At.Compare(b.At) })
	return out, nil
}

func reminderView(r members.Reminder) types.Reminder {
	at := r.At.In(time.Local)
	if r.Schedule != "" {
		if next, err := scheduling.NextTime(r.Schedule, r.At.Add(-time.Second)); err == nil {
			at = r.At.In(next.Location()) // in the zone it was set in
		}
	}
	return types.Reminder{ID: r.ID, Text: r.Text, Task: r.Task, Schedule: r.Schedule, At: at}
}

func (r memberReminders) Set(ctx context.Context, n types.NewReminder) (types.Reminder, error) {
	m, err := r.g.memberFor(r.p)
	if err != nil || !m.RemindersOn() {
		return types.Reminder{}, members.ErrRemindersOff
	}
	text := strings.TrimSpace(strings.ToValidUTF8(n.Text, ""))
	if text == "" {
		return types.Reminder{}, members.ErrReminderTooFew
	}
	if utf8.RuneCountInString(text) > members.MaxReminderText {
		return types.Reminder{}, fmt.Errorf("the text is too long: at most %d characters", members.MaxReminderText)
	}
	now := time.Now()
	schedule, at, err := scheduling.When{InMinutes: n.InMinutes, At: n.At, Repeat: n.Repeat, Zone: n.Zone}.Resolve(now)
	if err != nil {
		return types.Reminder{}, err
	}
	if schedule != "" {
		least := members.MinReminderInterval
		if n.Task {
			least = members.MinTaskInterval
		}
		if gap, err := scheduling.ShortestGap(schedule, now); err != nil {
			return types.Reminder{}, err
		} else if gap < least {
			return types.Reminder{}, fmt.Errorf("that is too often: leave at least %d minutes between runs", int(least.Minutes()))
		}
	}
	item := members.Reminder{Text: text, Task: n.Task, Schedule: schedule, At: at.UTC(), SessionKey: types.RequestSessionKey(ctx), CreatedAt: now.UTC()}
	limit := m.Limits.Effective().MaxReminders
	if err := r.g.members.ChangeReminders(r.p.ID, func(b *members.ReminderBook) error {
		if len(b.Items) >= limit {
			return members.ErrReminderLimit
		}
		item = b.Add(item)
		return nil
	}); err != nil {
		return types.Reminder{}, r.failure(err)
	}
	r.g.auditReminder(r.p, item.ID, "set", item.Task, true)
	v := reminderView(item)
	v.At = at
	return v, nil
}

func (r memberReminders) Delete(_ context.Context, id string) (string, error) {
	text := ""
	if err := r.g.members.ChangeReminders(r.p.ID, func(b *members.ReminderBook) error {
		it := b.Get(id)
		if it == nil {
			return members.ErrNoReminder
		}
		text = it.Text
		b.Remove(id)
		return nil
	}); err != nil {
		return "", r.failure(err)
	}
	r.g.auditReminder(r.p, id, "delete", false, true)
	return text, nil
}

// isMemberRemindersCommand reports whether text is /reminders.
func isMemberRemindersCommand(text string) bool {
	f := strings.Fields(text)
	return len(f) > 0 && f[0] == "/reminders"
}

// memberRemindersCommand answers member p's /reminders command, without a
// model.
func (g *Gateway) memberRemindersCommand(ctx context.Context, p principal.Principal, text string) string {
	svc := g.remindersFor(p)
	if svc == nil {
		return memberCommandRefusal
	}
	f := strings.Fields(text)[1:]
	switch {
	case len(f) == 0:
		list, err := svc.List(ctx)
		if err != nil {
			return "Your reminders cannot be read right now. Try again later."
		}
		out := scheduling.ReminderList(list)
		if len(list) > 0 {
			out += "\n/reminders delete <number> removes one."
		}
		return out + "\nTo set one, just ask me."
	case len(f) == 2 && f[0] == "delete":
		what, err := svc.Delete(ctx, strings.TrimPrefix(f[1], "#"))
		if errors.Is(err, members.ErrNoReminder) {
			return "There is no reminder with that number. /reminders lists them."
		}
		if err != nil {
			return "It could not be deleted right now. Try again later."
		}
		return "Deleted: " + what
	}
	return "Use /reminders or /reminders delete <number>."
}
