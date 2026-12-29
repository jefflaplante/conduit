package gateway

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"time"

	"conduit/internal/members"
	"conduit/internal/plugins"
	"conduit/internal/principal"
	"conduit/internal/protocol"
)

// A member signs in to an outside service (their own Google account, say)
// from their own chat: /plugins signin <plugin> <text>. The gateway hands
// the text to the sign-in tool of their own instance and shows them the
// answer. Neither is stored in the conversation, given to the model or
// logged; what the plugin keeps lies in that member's private directory.

const (
	maxSignInText   = 4096
	maxSignInAnswer = 8000
)

// signInRe takes /plugins signin apart: the plugin and the text as typed.
var signInRe = regexp.MustCompile(`(?is)^/plugins\s+sign-?in(?:\s+(\S+)(?:\s+(.*))?)?$`)

// memberSignIn answers text when it is /plugins signin.
func (g *Gateway) memberSignIn(ctx context.Context, p principal.Principal, text, client string) (string, bool) {
	m := signInRe.FindStringSubmatch(strings.TrimSpace(text))
	if m == nil {
		return "", false
	}
	name, said := strings.ToLower(m[1]), strings.TrimSpace(m[2])
	if name == "" {
		return "Use /plugins signin <name>. /plugins lists your plugins.", true
	}
	none := "You have no plugin of that name that you sign in to. /plugins lists yours."
	a, err := g.memberPlugins.allowed(p.ID, g.pluginList())
	if err != nil {
		return memberCommandRefusal, true
	}
	own := plugins.Find(a.own, name)
	if own == nil {
		for _, w := range a.waiting {
			if w == name {
				return name + " is waiting for your yes. Send /plugins accept " + name + " first.", true
			}
		}
		return none, true
	}
	if !own.Loaded() || own.SignInTool() == "" {
		return none, true
	}
	if len(said) > maxSignInText {
		return "That is too long to be part of a sign-in.", true
	}
	answer, ok := g.runSignIn(ctx, p.ID, own, said)
	g.auditMember(members.Event{Event: members.EventPluginConsent, Principal: p.ID, Item: name, Action: "sign_in", Channel: client, OK: members.Bool(ok)})
	return answer, true
}

func (g *Gateway) runSignIn(ctx context.Context, id string, p *plugins.Plugin, said string) (string, bool) {
	cctx, cancel := context.WithTimeout(ctx, time.Duration(p.Entry.Timeout())*time.Second+5*time.Second)
	defer cancel()
	own, rctx, release, err := g.memberPlugins.enterOwn(cctx, id, p.Name())
	if err != nil {
		if errors.Is(err, errMemberPluginBusy) {
			return p.Name() + " is busy. Try again in a moment.", false
		}
		return p.Name() + " could not be started. Try again later.", false
	}
	defer release()
	tool := own.SignInTool()
	if tool == "" {
		return p.Name() + " could not be started. Try again later.", false
	}
	res, err := own.Call(rctx, tool, map[string]any{"text": said},
		plugins.CallContext{Origin: plugins.OriginCLI, RootOrigin: plugins.OriginCLI, Principal: id})
	if err != nil {
		g.logger.Warn("member's sign-in could not run", "component", "plugins", "principal", id, "plugin", p.Name(), "error", plugins.LogReason(err))
		return p.Name() + " could not answer. Try again.", false
	}
	out := res.Content
	if !res.OK {
		out = res.Error
	}
	if out = strings.TrimSpace(clipRunes(own.HidePaths(out), maxSignInAnswer)); out == "" {
		out = "Done."
	}
	return out, res.OK
}

// sendPlainCommandResponse answers in a chat with the text as it is: a
// sign-in link has underscores, which Telegram's Markdown would eat, and a
// line of a plugin's is never a MEDIA instruction.
func (g *Gateway) sendPlainCommandResponse(msg *protocol.IncomingMessage, text string) {
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		if strings.HasPrefix(l, "MEDIA:") {
			lines[i] = " " + l
		}
	}
	g.sendCommandResponseWith(msg, strings.Join(lines, "\n"), map[string]string{"parse_mode": ""})
}
