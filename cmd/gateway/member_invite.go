package main

import (
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"conduit/internal/auth"
	"conduit/internal/config"
	"conduit/internal/gateway"
	"conduit/internal/members"
	"conduit/internal/qr"
	"conduit/internal/tlscert"

	"github.com/spf13/cobra"
)

// inviteLink is what Aegis opens (docs/rich-client.md "Invites"): the
// address, the certificate to accept and a code. None of it is a lasting
// secret: the code is good once and for a short time.
type inviteLink struct {
	Address string
	Pin     string // bare-hex SHA-256; "" leaves the certificate to the device
	Tailnet bool
	Code    string
}

func (l inviteLink) String() string {
	q := url.Values{"u": {l.Address}, "c": {l.Code}}
	if l.Pin != "" {
		q.Set("p", l.Pin)
	}
	if l.Tailnet {
		q.Set("t", "1")
	}
	return "aegis://invite?" + q.Encode()
}

// inviteAddress is the server's address as the member's device reaches it:
// the one given, else what the tls section says.
func inviteAddress(cfg *config.Config, given string, tailnet bool) (*url.URL, error) {
	if given == "" {
		host := ""
		if cfg != nil && cfg.TLS.Enabled {
			switch hosts := cfg.TLS.Hosts; {
			case cfg.TLS.Mode == tlscert.ModeACME && len(cfg.TLS.ACME.Domains) > 0:
				host = cfg.TLS.ACME.Domains[0]
			case len(hosts) > 0:
				host = hosts[0]
			}
		}
		if host == "" {
			return nil, errors.New("say how their device reaches this server: --url https://conduit.example.com:18790 (or --token for an app token to type in)")
		}
		given = "https://" + net.JoinHostPort(host, strconv.Itoa(cfg.TLS.ListenPort()))
	}
	u, err := url.Parse(given)
	if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, fmt.Errorf("--url must be an address like https://conduit.example.com:18790")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("--url must be the address alone, with no user name, password or query")
	}
	if ip := net.ParseIP(u.Hostname()); u.Scheme == "http" && !tailnet && u.Hostname() != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return nil, errors.New("the app (Aegis) sends nothing over plain http outside a tailnet: use an https address (docs/rich-client.md \"HTTPS\"), or --tailnet if the app is to join yours itself")
	}
	u.Path = strings.TrimRight(u.Path, "/")
	return u, nil
}

// invitePin is the fingerprint of the server's certificate when their
// device has to be told it: the self-signed one on the TLS listener's own
// port, or with force whichever the listener has.
func invitePin(cfg *config.Config, u *url.URL, force bool) (string, error) {
	own := cfg != nil && cfg.TLS.Enabled && u.Scheme == "https" && u.Port() == strconv.Itoa(cfg.TLS.ListenPort()) &&
		(cfg.TLS.Mode == "" || cfg.TLS.Mode == tlscert.ModeSelfSigned)
	if !own && !force {
		return "", nil
	}
	if cfg == nil || !cfg.TLS.Enabled || u.Scheme != "https" {
		return "", errors.New("--pin needs tls.enabled and an https address")
	}
	opts, err := gateway.TLSCertOptions(cfg)
	if err != nil {
		return "", err
	}
	src, err := tlscert.New(opts)
	if err != nil {
		return "", err
	}
	pin := strings.ReplaceAll(strings.TrimPrefix(src.Fingerprint, "SHA256:"), ":", "")
	if raw, err := hex.DecodeString(pin); err != nil || len(raw) != 32 {
		return "", errors.New("this certificate has no fingerprint to pin (tls.mode acme): leave --pin out")
	}
	return pin, nil
}

func memberInviteCmd() *cobra.Command {
	var expiresIn, address string
	var valid time.Duration
	var tailnet, pin, token, noQR, cancel bool
	cmd := &cobra.Command{
		Use:   "invite <name>",
		Short: "Let a member's device in: a link and QR code for Aegis",
		Long: `Print a link, and the same as a QR code, that signs one device of a
member in. Aegis must be installed on it: opening the link, or pointing the
camera at the code, fills in the server's address and its certificate and
asks the person before it connects.

The link works once and for --valid (30 minutes; at most 24 hours). It holds
a code, not the token: the app exchanges it for a token of its own, which
nobody else sees. Whoever opens it first is signed in as the member, so give
it to them directly. Make one for each device.

The address is the first of tls.hosts (or tls.acme.domains) unless --url
says another. --cancel withdraws the links not used yet.

--token prints an app token instead, for a client that opens no links.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := members.IDFromSlug(args[0])
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			root, err := memberDataRoot()
			if err != nil {
				return err
			}
			if cancel {
				n, err := members.DropInvites(root, id)
				if err != nil {
					return err
				}
				fmt.Fprintf(out, "Withdrew %d unused invite(s).\n", n)
				return nil
			}
			if err := checkActiveMember(id); err != nil {
				return err
			}
			if token {
				return printMemberToken(out, id, expiresIn)
			}
			lifetime, err := auth.ParseTokenLifetime(expiresIn)
			if err != nil {
				return err
			}
			cfg := loadConfigIfPresent(cfgFile)
			u, err := inviteAddress(cfg, address, tailnet)
			if err != nil {
				return err
			}
			link := inviteLink{Address: u.String(), Tailnet: tailnet}
			if link.Pin, err = invitePin(cfg, u, pin); err != nil {
				return err
			}
			// The longest link the code can draw, before one is made.
			link.Code = strings.Repeat("x", 22)
			if _, err := qr.Encode(link.String()); err != nil {
				return errors.New("the address is too long for an invite")
			}
			code, inv, err := members.NewInvite(root, id, valid, lifetime, time.Now())
			if err != nil {
				return err
			}
			link.Code = code
			printInvite(out, id, link, inv, !noQR && isTerminal(out))
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVar(&address, "url", "", "The server's address as their device reaches it (default from tls.hosts)")
	f.DurationVar(&valid, "valid", 30*time.Minute, "How long the link works, at most 24h")
	f.StringVar(&expiresIn, "expires-in", "", "How long the device stays signed in (e.g. 30d, 1y); default until revoked")
	f.BoolVar(&tailnet, "tailnet", false, "The app joins your tailnet itself to reach the address")
	f.BoolVar(&pin, "pin", false, "Name this server's certificate in the link even if --url has another port")
	f.BoolVar(&noQR, "no-qr", false, "Print the link only")
	f.BoolVar(&cancel, "cancel", false, "Withdraw the member's unused links")
	f.BoolVar(&token, "token", false, "Print an app token (shown once) instead of a link")
	cmd.MarkFlagsMutuallyExclusive("token", "cancel", "url")
	return cmd
}

func printInvite(out io.Writer, id string, link inviteLink, inv members.Invite, draw bool) {
	s := link.String()
	if draw {
		if code, err := qr.Encode(s); err == nil {
			fmt.Fprintf(out, "%s\n", code.Terminal())
		}
	}
	fmt.Fprintf(out, "Invite for %s: works once, until %s.\n\n%s\n\n", id, inv.Expires.Local().Format("15:04 on 2 January"), s)
	fmt.Fprintf(out, "Address:     %s\n", link.Address)
	if link.Pin != "" {
		fmt.Fprintln(out, "Certificate: this server's own, named in the link")
	} else if strings.HasPrefix(link.Address, "https:") {
		fmt.Fprintln(out, "Certificate: not named; their device must already trust it (else --pin)")
	}
	fmt.Fprintln(out, "\nWith Aegis installed, they point the camera at the code or open the link.\nWhoever opens it first is signed in as them.")
}

// printMemberToken mints a token and shows it once.
func printMemberToken(out io.Writer, id, expiresIn string) error {
	tok, err := auth.CreateMemberToken(tokenCLIConfig, id, expiresIn)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "Member token for %s (shown once; it cannot be retrieved again):\n\n%s\n\n", id, tok.Token)
	fmt.Fprintf(out, "Token ID: %s\n", tok.TokenID)
	if tok.ExpiresAt != nil {
		fmt.Fprintf(out, "Expires: %s\n", tok.ExpiresAt.Format(time.RFC3339))
	}
	fmt.Fprintf(out, "Give the member the gateway URL, this token and, with TLS on, the certificate pin from `conduit tls show`.\n")
	return nil
}

func isTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}
