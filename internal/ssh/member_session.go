package ssh

import (
	"log"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	charmssh "github.com/charmbracelet/ssh"
	"github.com/charmbracelet/wish"
	wishbubbletea "github.com/charmbracelet/wish/bubbletea"
	gossh "golang.org/x/crypto/ssh"

	"conduit/internal/tui"
)

// memberCheckEvery is how often a member's open session is checked again.
const memberCheckEvery = time.Second

// memberKeyHandler decides whether a key listed for member id may sign in.
func memberKeyHandler(ctx charmssh.Context, config SSHConfig, id string) bool {
	if id == "" {
		log.Printf("[SSH] Refused a key listed for more than one member")
		return false
	}
	if config.MemberClient == nil || config.MemberAllowed == nil {
		log.Printf("[SSH] Refused %s: this server serves the owner only; members use the gateway's own SSH server (ssh.enabled)", id)
		return false
	}
	if err := config.MemberAllowed(id); err != nil {
		log.Printf("[SSH] Refused %s: %v", id, err)
		return false
	}
	log.Printf("[SSH] Public key accepted for member %s", id)
	return true
}

// memberGate refuses a member's session once they may not sign in, and ends
// an open one within a second of that: disabled, expired, removed, or the
// key taken away or given to somebody else. Other sessions pass untouched.
func memberGate(config SSHConfig, keys *memberKeyStore) wish.Middleware {
	return func(next charmssh.Handler) charmssh.Handler {
		return func(sess charmssh.Session) {
			id, listed := keys.member(sess.PublicKey())
			if !listed {
				next(sess)
				return
			}
			allowed := func() bool {
				now, still := keys.member(sess.PublicKey())
				return id != "" && still && now == id && config.MemberAllowed != nil && config.MemberAllowed(id) == nil
			}
			if !allowed() {
				wish.Fatalln(sess, "This key may not sign in.")
				return
			}
			done := make(chan struct{})
			defer close(done)
			go func() {
				t := time.NewTicker(memberCheckEvery)
				defer t.Stop()
				for {
					select {
					case <-done:
						return
					case <-t.C:
						if allowed() {
							continue
						}
						log.Printf("[SSH] Closing the session of %s: they may not sign in any more", id)
						if conn, ok := sess.Context().Value(charmssh.ContextKeyConn).(*gossh.ServerConn); ok {
							_ = conn.Close()
						}
						_ = sess.Close()
						return
					}
				}
			}()
			next(sess)
		}
	}
}

// memberBubbleTeaHandler is the TUI of a member's session: a client that is
// that member's, and no shell escape whatever the config says.
func memberBubbleTeaHandler(sess charmssh.Session, config SSHConfig, id string) (tea.Model, []tea.ProgramOption) {
	if id == "" || config.MemberClient == nil {
		return nil, nil
	}
	client, err := config.MemberClient(id)
	if err != nil {
		log.Printf("[SSH] No session for %s: %v", id, err)
		wish.Errorln(sess, "No session could be opened.")
		return nil, nil
	}
	go func() {
		<-sess.Context().Done()
		client.Close()
	}()
	name := strings.TrimPrefix(id, "m_") // not the SSH user name: anyone may type "owner"
	model := tui.NewModel(tui.ModelConfig{
		Client:        client,
		UserID:        name,
		AssistantName: config.AssistantName,
		Location:      config.Location,
		Renderer:      wishbubbletea.MakeRenderer(sess),
		ShellSecurity: tui.ShellSecurityConfig{Enabled: false},
	})
	model.SetSSHUser(name)
	model.SetGatewayURL("ssh")
	return model, []tea.ProgramOption{tea.WithAltScreen()}
}
