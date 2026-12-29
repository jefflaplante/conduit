package gateway

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"fmt"
	"math/big"
	"os"
	"strings"
	"time"

	"conduit/internal/config"
	"conduit/internal/members"
	"conduit/internal/plugins"
	"conduit/internal/principal"
)

// A member's own answers about their plugins: /plugins in their chat. The
// gateway writes the notice, the member answers it by sending the code it
// carries, and the answer is recorded as theirs (members.PluginConsent).
// Only a message of the member's reaches this: slash commands are taken
// from inbound messages before the model sees them and their replies are
// not in the conversation, so the agent can neither send the command nor
// read the code, and no owner command or CLI writes an answer.

// pluginNoticeVersion is the version of pluginNotice's text. Raise it when
// the text promises less: every member is then asked again.
const pluginNoticeVersion = 1

const (
	memberPluginCodeTTL   = 10 * time.Minute
	memberPluginCodeTries = 5
)

// memberPluginCode is a code shown to a member for one action.
type memberPluginCode struct {
	code    string
	expires time.Time
	tries   int
}

// pluginNotice is what a member reads before a plugin that keeps food,
// training or health records starts for them.
func pluginNotice(plugin, code string) string {
	return fmt.Sprintf(`Before %[1]s starts for you, please read this.

%[1]s keeps the records you give it, such as food, training or health. You get a copy of your own: nobody else in the household sees it here, and the assistant does not read it for anyone else.

Your records are kept on this household's Conduit server, not only on your phone. The person who runs that server could technically open the files, and backups of the server may hold them. What you ask the assistant about your records goes to the AI model this server uses, which may run in your home or at an AI company; the person who runs the server can tell you which.

You can stop at any time with /plugins withdraw %[1]s, and then delete your records.

If you agree, send: /plugins accept %[1]s %[2]s
If not, do nothing. The code works for 10 minutes.`, plugin, code)
}

// newCode makes the code for member's action on plugin, replacing one
// shown before.
func (mp *memberPlugins) newCode(member, action, plugin string) (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		return "", err
	}
	code := fmt.Sprintf("%06d", n)
	mp.mu.Lock()
	defer mp.mu.Unlock()
	now := mp.now()
	for k, c := range mp.codes {
		if !now.Before(c.expires) {
			delete(mp.codes, k)
		}
	}
	mp.codes[member+" "+action+" "+plugin] = &memberPluginCode{code: code, expires: now.Add(memberPluginCodeTTL)}
	return code, nil
}

// takeCode reports whether code is the one shown, and uses it up.
func (mp *memberPlugins) takeCode(member, action, plugin, code string) bool {
	mp.mu.Lock()
	defer mp.mu.Unlock()
	k := member + " " + action + " " + plugin
	c := mp.codes[k]
	if c == nil {
		return false
	}
	if !mp.now().Before(c.expires) {
		delete(mp.codes, k)
		return false
	}
	if subtle.ConstantTimeCompare([]byte(c.code), []byte(code)) == 1 {
		delete(mp.codes, k)
		return true
	}
	if c.tries++; c.tries >= memberPluginCodeTries {
		delete(mp.codes, k)
	}
	return false
}

// memberPluginsCommand reports whether text is /plugins.
func isMemberPluginsCommand(text string) bool {
	f := strings.Fields(text)
	return len(f) > 0 && f[0] == "/plugins"
}

// memberPluginsCommand answers member p's /plugins command; client names
// where they sent it from.
func (g *Gateway) memberPluginsCommand(ctx context.Context, p principal.Principal, text, client string) string {
	mp := g.memberPlugins
	if mp == nil || !p.IsMember() || g.memberRefusal(p) != nil {
		return memberCommandRefusal
	}
	if answer, ok := g.memberSignIn(ctx, p, text, client); ok {
		return answer
	}
	f := strings.Fields(text)[1:]
	if len(f) == 0 {
		return mp.describe(p.ID)
	}
	const usage = "Use /plugins, /plugins accept <name>, /plugins withdraw <name>, /plugins delete <name> or /plugins signin <name>."
	if len(f) < 2 || len(f) > 3 {
		return usage
	}
	action, name, code := f[0], strings.ToLower(f[1]), ""
	if len(f) == 3 {
		code = f[2]
	}
	unknown := fmt.Sprintf("You have no plugin called %q. /plugins lists yours.", strings.ToValidUTF8(clipRunes(name, 24), ""))
	if !config.ValidPluginName(name) {
		return unknown
	}
	mp.consentMu.Lock()
	defer mp.consentMu.Unlock()
	a, err := mp.allowed(p.ID, g.pluginList())
	if err != nil {
		return memberCommandRefusal
	}
	waiting := false
	for _, w := range a.waiting {
		waiting = waiting || w == name
	}
	switch action {
	case "accept":
		if !waiting {
			if a.has(name) {
				return name + " is already on for you."
			}
			return unknown
		}
		if code != "" {
			if !mp.takeCode(p.ID, action, name, code) {
				return "That code is wrong or has expired. Send /plugins accept " + name + " to see the notice again."
			}
			if err := g.members.AcceptPlugin(p.ID, name, pluginNoticeVersion, client); err != nil {
				g.logger.Error("members: a plugin answer could not be saved", "component", "plugins", "principal", p.ID, "plugin", name, "error", err)
				return "Your answer could not be saved, so " + name + " stays off. Try again later."
			}
			mp.noteChange()
			g.auditMember(members.Event{Event: members.EventPluginConsent, Principal: p.ID, Item: name, Action: "accept", Channel: client, OK: members.Bool(true)})
			return "Thank you. " + name + " is on for you from your next message. /plugins withdraw " + name + " stops it."
		}
		if code, err = mp.newCode(p.ID, action, name); err != nil {
			return "Something went wrong. Try again later."
		}
		return pluginNotice(name, code)

	case "withdraw":
		own := plugins.Find(a.own, name)
		if own == nil || !own.Entry.MemberConsent {
			if waiting {
				return name + " is not on for you."
			}
			if a.has(name) {
				return name + " did not ask for your agreement, so there is nothing to take back. The person who runs this server can switch it off for you."
			}
			return unknown
		}
		if err := g.members.WithdrawPlugin(p.ID, name); err != nil {
			g.logger.Error("members: a plugin answer could not be saved", "component", "plugins", "principal", p.ID, "plugin", name, "error", err)
			return "That could not be saved, so " + name + " is still on. Try again."
		}
		mp.noteChange()
		mp.sweep()
		g.auditMember(members.Event{Event: members.EventPluginConsent, Principal: p.ID, Item: name, Action: "withdraw", Channel: client, OK: members.Bool(true)})
		return name + " is stopped for you. Your records are still there, in case you change your mind.\n" +
			"To delete them, send: /plugins delete " + name

	case "delete":
		if !mp.hasData(p.ID, name) {
			return "There are no records of yours in " + strings.TrimSuffix(clipRunes(name, 24), " ") + "."
		}
		if code != "" {
			if !mp.takeCode(p.ID, action, name, code) {
				return "That code is wrong or has expired. Send /plugins delete " + name + " to get a new one."
			}
			if _, err := mp.deleteData(ctx, p.ID, name); err != nil {
				g.logger.Error("members: a plugin's records could not be deleted", "component", "plugins", "principal", p.ID, "plugin", name, "error", err)
				g.auditMember(members.Event{Event: members.EventPluginConsent, Principal: p.ID, Item: name, Action: "delete", Channel: client, OK: members.Bool(false)})
				return "Your records could not all be deleted. Send /plugins delete " + name + " to try again."
			}
			g.auditMember(members.Event{Event: members.EventPluginConsent, Principal: p.ID, Item: name, Action: "delete", Channel: client, OK: members.Bool(true)})
			return "Your " + name + " records are deleted from this server. Backups made before now may still hold them."
		}
		if code, err = mp.newCode(p.ID, action, name); err != nil {
			return "Something went wrong. Try again later."
		}
		return "This deletes everything " + name + " keeps for you on this server. It cannot be undone.\n" +
			"To go ahead, send: /plugins delete " + name + " " + code
	}
	return usage
}

func (mp *memberPlugins) hasData(member, plugin string) bool {
	_, err := os.Lstat(plugins.MemberDirs(mp.g.members.DataRoot(), member, plugin)[0])
	return err == nil
}

// describe answers /plugins.
func (mp *memberPlugins) describe(id string) string {
	a, err := mp.allowed(id, mp.g.pluginList())
	if err != nil {
		return memberCommandRefusal
	}
	var b strings.Builder
	for _, p := range a.own {
		fmt.Fprintf(&b, "\n%s: on, with a copy of your own", p.Name())
		if p.Entry.MemberConsent {
			fmt.Fprintf(&b, " (/plugins withdraw %s stops it)", p.Name())
		}
		if p.SignInTool() != "" {
			fmt.Fprintf(&b, "\n  sign in with /plugins signin %s", p.Name())
		}
	}
	for _, p := range a.shared {
		fmt.Fprintf(&b, "\n%s: on, shared by the person who runs this server", p.Name())
	}
	for _, n := range a.waiting {
		fmt.Fprintf(&b, "\n%s: waiting for you. Send /plugins accept %s to read its notice", n, n)
	}
	if b.Len() == 0 {
		return "You have no plugins. The person who runs this server can switch them on for you."
	}
	return "Your plugins:" + b.String()
}
