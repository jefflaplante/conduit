package gateway

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"conduit/internal/approval"
	"conduit/internal/channels"
	"conduit/internal/members"
	"conduit/internal/principal"
	"conduit/internal/shared"
	"conduit/internal/tools/types"
)

// Relay (multi-user design 6.3, phase 3): a message from one person of the
// household to another, sent only with the sender's consent.
//
//   - Send checks everything (sender may share, recipient is the owner or
//     an active member with sharing on, the household settings allow the
//     pair, the recipient has not muted the sender, the recipient has a
//     reachable channel, the sender's hourly rate), then asks the sender
//     through the approval primitive in their own channel. The prompt
//     shows the exact text that will be delivered: it is cleaned first
//     (control characters, the channel sanitizer's rewrites, the length
//     cap), and the confirmation is bound to that text by its
//     fingerprint. The model cannot confirm (only a human reply does) and
//     nobody but the sender can (the approval manager binds the reply to
//     the sender's session, user, channel and principal).
//   - On confirmation everything is checked again and the text is
//     delivered as a gateway notice to the recipient's notification
//     channels: their connections that declared shared.v1 (a relay_notice
//     frame) and their paired Telegram chats. It is never a message in
//     the recipient's conversation and never starts a turn. It is also
//     kept in the recipient's inbox (shared.db), which their agent reads
//     only through Relay inbox, inside the untrusted envelope.
//   - A recipient with no reachable channel is refused with an error;
//     nothing is queued.
//   - Audit lines carry sender, recipient and length, never the text.

// Relay bounds.
const (
	maxRelayRunes = 1000
)

// Relay refusals (shown to the model and the sender).
var (
	errRelayText        = fmt.Errorf("a message needs text, at most %d characters", maxRelayRunes)
	errRelayMuted       = errors.New("they are not accepting messages from you right now; nothing was sent")
	errRelayUnreachable = errors.New("they have no connected app or paired chat to receive messages right now; nothing was sent or queued")
	errRelayRate        = members.ErrRelayRate
	errRelayNotAllowed  = errors.New("messages to that person are not allowed in this household")
	errRelayConfirm     = errors.New("messages can only be confirmed by the sender in a live conversation")
)

// relayNotice is one delivery.
type relayNotice struct {
	From     string
	FromName string
	Agent    string
	Text     string
	At       time.Time
}

// relayHeader is the fixed first line of a relay notice in a chat, so it
// cannot be taken for the assistant's words or an approval prompt.
const relayHeader = "RELAYED MESSAGE (from a person, not from the assistant)"

// line is the notice for chat channels without a frame (Telegram): the
// fixed header, who sent it, and the confirmed text quoted line by line
// with "> " (review L4).
func (n relayNotice) line() string {
	var b strings.Builder
	b.WriteString(relayHeader)
	b.WriteString("\n")
	fmt.Fprintf(&b, "From %s, via %s:", n.FromName, n.Agent)
	for _, l := range strings.Split(n.Text, "\n") {
		b.WriteString("\n> ")
		b.WriteString(l)
	}
	return b.String()
}

var manyNewlines = regexp.MustCompile(`\n{3,}`)

// codeLikeRe finds text shaped like an approval prompt or reply ("YES
// AB12CD", "APPROVAL NEEDED"): a relay never carries one, so a notice can
// never be mistaken for, or used to coach, a confirmation (review L4).
var codeLikeRe = regexp.MustCompile(`(?i)approval\s+needed|\b(?:yes|y|approve|no|n|deny|reject|cancel)[\s:_-]+([a-z0-9]{6})\b`)

// errRelayCodeLike refuses such text.
var errRelayCodeLike = errors.New("a message must not contain anything that looks like an approval code; rephrase it")

func looksLikeApproval(text string) bool {
	for _, m := range codeLikeRe.FindAllStringSubmatch(text, -1) {
		if m[1] == "" {
			return true
		}
		letter, digit := false, false
		for _, r := range m[1] {
			if r >= '0' && r <= '9' {
				digit = true
			} else {
				letter = true
			}
		}
		if letter && digit {
			return true
		}
	}
	return false
}

// cleanRelayText returns the exact text a relay delivers: control
// characters removed, at most two newlines in a row, trimmed, and stable
// under the channel sanitizer (applied until nothing changes), so the
// text the sender confirms is byte for byte what arrives.
func cleanRelayText(raw string) (string, error) {
	text, err := shared.CleanText(raw)
	if err != nil {
		return "", errRelayText
	}
	for i := 0; i < 8; i++ {
		next := strings.TrimSpace(manyNewlines.ReplaceAllString(channels.SanitizeOutgoingText(text), "\n\n"))
		if next == text {
			break
		}
		text = next
	}
	if text == "" || utf8.RuneCountInString(text) > maxRelayRunes || channels.SanitizeOutgoingText(text) != text {
		return "", errRelayText
	}
	if looksLikeApproval(text) {
		return "", errRelayCodeLike
	}
	return text, nil
}

// relayView is types.RelayService for one principal.
type relayView struct {
	h *household
	p principal.Principal
}

var _ types.RelayService = (*relayView)(nil)

func (r *relayView) People(context.Context) ([]types.SharedPerson, error) {
	c, err := r.h.caller(r.p)
	if err != nil {
		return nil, err
	}
	var out []types.SharedPerson
	for _, p := range c.people(r.h.now()) {
		if p.Relay {
			out = append(out, p)
		}
	}
	return out, nil
}

// resolve finds the person raw names among the people c may see: an id
// first, else a display name (case-insensitive). Two people with that
// name are refused (errAmbiguous), so a message never goes to the wrong
// one (review L3).
func (c householdCaller) resolve(raw string, now time.Time) (types.SharedPerson, error) {
	raw = strings.TrimSpace(raw)
	people := c.people(now)
	for _, p := range people {
		if p.ID == raw {
			return p, nil
		}
	}
	var found []types.SharedPerson
	for _, p := range people {
		if strings.EqualFold(p.DisplayName, raw) {
			found = append(found, p)
		}
	}
	switch len(found) {
	case 0:
		return types.SharedPerson{}, errNoPerson
	case 1:
		return found[0], nil
	}
	return types.SharedPerson{}, errAmbiguous
}

// recipient checks that c may send to raw now and returns them.
func (r *relayView) recipient(c householdCaller, raw string) (principal.Principal, string, error) {
	person, err := c.resolve(raw, r.h.now())
	if err != nil {
		return principal.Principal{}, "", err
	}
	if person.You {
		return principal.Principal{}, "", errNoPerson
	}
	if !person.Relay {
		return principal.Principal{}, "", errRelayNotAllowed
	}
	to, err := principal.Parse(person.ID)
	if err != nil {
		return principal.Principal{}, "", errNoPerson
	}
	// The recipient must share too (the owner: while there are members).
	if _, err := r.h.caller(to); err != nil {
		return principal.Principal{}, "", errNoPerson
	}
	return to, person.DisplayName, nil
}

// muted reports whether to muted from (no store = nobody muted anyone).
func (h *household) muted(ctx context.Context, to, from principal.Principal) (bool, error) {
	s, err := h.openStore(false)
	if err != nil || s == nil {
		return false, err
	}
	return s.Muted(ctx, to, from)
}

// admitRelay counts one relay request of c's principal against the
// household's hourly limit, persisted: a member's in their usage ledger,
// the owner's in shared.db (review L2). Refused requests count too.
func (h *household) admitRelay(ctx context.Context, c householdCaller) error {
	limit := c.hh.Settings.RelayPerHour
	if c.p.IsMember() {
		if err := h.reg.AdmitRelay(c.member, limit); err != nil {
			if errors.Is(err, members.ErrRelayRate) {
				return errRelayRate
			}
			return h.safeErr(c.p, "relay.rate", err)
		}
		return nil
	}
	s, err := h.openStore(true)
	if err != nil {
		return h.safeErr(c.p, "relay.rate", err)
	}
	ok, err := s.AdmitRelay(ctx, c.p.ID, limit, h.now())
	if err != nil {
		return h.safeErr(c.p, "relay.rate", err)
	}
	if !ok {
		return errRelayRate
	}
	return nil
}

func (r *relayView) auditRelay(ctx context.Context, action, to string, bytes int, ok bool, reason string) {
	r.h.audit(members.Event{Event: members.EventRelay, Principal: r.p.ID, Tool: "Relay", Action: action, To: to,
		Bytes: bytes, OK: members.Bool(ok), Reason: reason, SessionKey: types.RequestSessionKey(ctx)})
}

// check runs every pre-delivery check; it is run at request and again at
// delivery, when anything may have changed. At request, the rate is
// counted (rate) before muting and reachability are looked at, so asking
// cannot be used to poll whether someone is reachable (review L1).
func (r *relayView) check(ctx context.Context, rawTo string, rate bool) (householdCaller, principal.Principal, string, error) {
	c, err := r.h.caller(r.p)
	if err != nil {
		return c, principal.Principal{}, "", err
	}
	to, name, err := r.recipient(c, rawTo)
	if err != nil {
		return c, to, name, err
	}
	if rate {
		if err := r.h.admitRelay(ctx, c); err != nil {
			return c, to, name, err
		}
	}
	if m, err := r.h.muted(ctx, to, r.p); err != nil {
		return c, to, name, r.h.safeErr(r.p, "relay.muted", err)
	} else if m {
		return c, to, name, errRelayMuted
	}
	if r.h.reachable == nil || !r.h.reachable(to) {
		return c, to, name, errRelayUnreachable
	}
	return c, to, name, nil
}

func (r *relayView) Send(ctx context.Context, rawTo, rawText string) (types.RelayResult, error) {
	text, err := cleanRelayText(rawText)
	if err != nil {
		return types.RelayResult{}, err
	}
	if !liveTurn(ctx) || r.h.approvals == nil {
		r.auditRelay(ctx, "relay.refused", "", len(text), false, "no person in the turn")
		return types.RelayResult{}, errRelayConfirm
	}
	c, to, toName, err := r.check(ctx, rawTo, true)
	if err != nil {
		r.auditRelay(ctx, "relay.refused", to.ID, len(text), false, err.Error())
		return types.RelayResult{}, err
	}
	fromName := c.nameOf(r.p.ID)
	shownTo := fmt.Sprintf("%s (%s)", toName, to.ID)
	action := approval.Action{
		Kind:  "relay.send",
		Title: "Send this message to " + shownTo,
		Fields: []approval.Field{
			{Name: "To", Value: shownTo},
			{Name: "Message (delivered exactly as shown)", Value: text},
		},
		Audit:       map[string]string{"to": to.ID, "bytes": strconv.Itoa(len(text))},
		Fingerprint: approval.Fingerprint("relay.send", map[string]string{"from": r.p.ID, "to": to.ID, "text": text}),
	}
	sender := r.p
	exec := func(ectx context.Context, t approval.Ticket) (string, error) {
		if t.Principal != sender.ID {
			return "", errRelayConfirm
		}
		return r.deliver(ectx, to, fromName, text)
	}
	t, err := r.h.approvals.Request(ctx, action, exec)
	if err != nil {
		r.auditRelay(ctx, "relay.refused", to.ID, len(text), false, "confirmation not possible")
		return types.RelayResult{}, errRelayConfirm
	}
	r.auditRelay(ctx, "relay.requested", to.ID, len(text), true, "")
	return types.RelayResult{To: to.ID, ToName: toName, Code: t.Code, Text: text}, nil
}

// deliver runs after the sender confirmed: every check again, then the
// notice to the recipient's channels and their inbox.
func (r *relayView) deliver(ctx context.Context, to principal.Principal, fromName, text string) (string, error) {
	_, again, name, err := r.check(ctx, to.ID, false)
	if err == nil && again != to {
		err = errNoPerson
	}
	if err != nil {
		r.auditRelay(ctx, "relay.refused", to.ID, len(text), false, "at delivery: "+err.Error())
		return "", err
	}
	n := relayNotice{From: r.p.ID, FromName: fromName, Agent: r.h.agentName(), Text: text, At: r.h.now().UTC()}
	sent, derr := r.h.deliver(ctx, to, n)
	if sent == 0 {
		if derr == nil {
			derr = errRelayUnreachable
		}
		r.auditRelay(ctx, "relay.delivered", to.ID, len(text), false, derr.Error())
		return "", r.h.safeErr(r.p, "relay.deliver", derr)
	}
	if s, err := r.h.openStore(true); err == nil {
		if err := s.AddInbox(ctx, to, r.p, text, n.At); err != nil {
			r.h.logger.Warn("household: relay inbox write failed", "component", "members", "to", to.ID, "error", err)
		}
	}
	r.auditRelay(ctx, "relay.delivered", to.ID, len(text), true, "")
	return fmt.Sprintf("Delivered to %s.", name), nil
}

func (r *relayView) Inbox(ctx context.Context, limit int) ([]types.RelayMessage, error) {
	c, err := r.h.caller(r.p)
	if err != nil {
		return nil, err
	}
	s, err := r.h.openStore(false)
	if err != nil || s == nil {
		return nil, r.h.safeErr(r.p, "relay.inbox", err)
	}
	msgs, err := s.Inbox(ctx, r.p, limit, r.h.now())
	if err != nil {
		return nil, r.h.safeErr(r.p, "relay.inbox", err)
	}
	out := make([]types.RelayMessage, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, types.RelayMessage{From: c.idFor(m.From), FromName: c.nameOf(m.From), Text: m.Text,
			At: m.At.Format(time.RFC3339)})
	}
	return out, nil
}

func (r *relayView) Mute(ctx context.Context, rawSender string, on bool) error {
	c, err := r.h.caller(r.p)
	if err != nil {
		return err
	}
	if !on && !humanPresent(ctx) {
		return errNotLive
	}
	id, err := r.senderFor(ctx, c, rawSender)
	if err != nil {
		return err
	}
	from, err := principal.Parse(id)
	if err != nil || from == r.p {
		return errNoPerson
	}
	s, err := r.h.openStore(true)
	if err != nil {
		return r.h.safeErr(r.p, "relay.mute", err)
	}
	if err := s.SetMute(ctx, r.p, from, on, r.h.now()); err != nil {
		return r.h.safeErr(r.p, "relay.mute", err)
	}
	action := "relay.mute"
	if !on {
		action = "relay.unmute"
	}
	r.auditRelay(ctx, action, from.ID, 0, true, "")
	// Every connection of the caller's is sent the new list.
	r.h.mutesChanged(r.p)
	return nil
}

func (r *relayView) Mutes(ctx context.Context) ([]types.SharedPerson, error) {
	c, err := r.h.caller(r.p)
	if err != nil {
		return nil, err
	}
	s, err := r.h.openStore(false)
	if err != nil || s == nil {
		return []types.SharedPerson{}, r.h.safeErr(r.p, "relay.mutes", err)
	}
	ids, err := s.Mutes(ctx, r.p)
	if err != nil {
		return nil, r.h.safeErr(r.p, "relay.mutes", err)
	}
	out := make([]types.SharedPerson, 0, len(ids))
	for _, id := range ids {
		out = append(out, types.SharedPerson{ID: c.idFor(id), DisplayName: c.nameOf(id)})
	}
	return out, nil
}
