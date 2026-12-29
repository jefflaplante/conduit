package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"conduit/internal/auth"
	telegram "conduit/internal/channels/telegram"
	"conduit/internal/config"
	"conduit/internal/datadir"
	"conduit/internal/members"
	internalssh "conduit/internal/ssh"

	"github.com/spf13/cobra"
)

// `conduit member` manages household members (multi-user design, phase 1).
// It is the only writer of <data_dir>/members/members.json; the agent has
// no tool that touches it. The running gateway re-reads the registry when
// it changes, so add/disable/enable/remove take effect without a restart.

// memberDataRoot resolves the data directory the server uses: the loaded
// config's data_dir (a config that exists must load), else the default.
func memberDataRoot() (string, error) {
	dataDir := ""
	if cfgFile != "" {
		if _, err := os.Stat(cfgFile); err == nil {
			cfg, err := config.Load(cfgFile)
			if err != nil {
				return "", fmt.Errorf("load gateway config %q: %w", cfgFile, err)
			}
			dataDir = cfg.DataDir
		}
	}
	dd, err := datadir.New(dataDir)
	if err != nil {
		return "", fmt.Errorf("resolve data dir: %w", err)
	}
	return dd.Root(), nil
}

// memberRegistry loads the registry and returns it with its path.
func memberRegistry() (*members.File, string, error) {
	root, err := memberDataRoot()
	if err != nil {
		return nil, "", err
	}
	path := members.Path(root)
	f, err := members.Load(path)
	return f, path, err
}

// checkActiveMember is the pairing CLI's member check.
func checkActiveMember(id string) error {
	f, _, err := memberRegistry()
	if err != nil {
		return err
	}
	m, ok := f.Get(id)
	if !ok {
		return fmt.Errorf("no member %s (add one with `conduit member add`)", id)
	}
	if !m.Active(time.Now()) {
		return fmt.Errorf("member %s is disabled or expired", id)
	}
	return nil
}

// MemberRootCmd is `conduit member`.
func MemberRootCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "member",
		Short: "Manage household members (people other than the owner)",
		Long: `Manage household members: people who may talk to the assistant without
any of the owner's access. A member sees none of the owner's messages,
memory, files, accounts or devices, and gets a small fixed tool set
(web search and fetch, status updates, their own canvas and widgets, and
their own private notes, profile and memory, kept in
<data_dir>/members/<id>/ and searchable only by them, and, with sharing
on, the household space (shared notes and lists) and confirmed messages
to the owner and other members).

Members are kept in <data_dir>/members/members.json. Before adding the
first member, review SOUL.md: it is shown to members.`,
	}
	cmd.AddCommand(memberAddCmd(), memberListCmd(), memberShowCmd(), memberSetDisabledCmd(true), memberSetDisabledCmd(false),
		memberSetCmd(), memberRemoveCmd(), memberInviteCmd(), memberAuditCmd(), memberHouseholdCmd(),
		memberGrantCmd(), memberUngrantCmd(), memberGrantsCmd())
	return cmd
}

func memberAddCmd() *cobra.Command {
	var name, kind, expiresIn string
	var noMemory, noSharing bool
	cmd := &cobra.Command{
		Use:     "add <name>",
		Short:   "Register a member (id m_<name>)",
		Example: `  conduit member add ana --name "Ana"`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := members.IDFromSlug(args[0])
			if err != nil {
				return err
			}
			var expires *time.Time
			if expiresIn != "" {
				d, err := time.ParseDuration(expiresIn)
				if err != nil || d <= 0 {
					return fmt.Errorf("invalid --expires-in %q (e.g. 72h)", expiresIn)
				}
				t := time.Now().Add(d).UTC()
				expires = &t
			}
			if name == "" {
				name = strings.TrimPrefix(id, "m_")
			}
			f, path, err := memberRegistry()
			if err != nil {
				return err
			}
			m, err := f.Add(id, name, kind, time.Now(), expires)
			if err != nil {
				return err
			}
			// A guest never has memory (design 6.4).
			memory := !noMemory && kind != members.KindGuest
			if err := f.SetMemory(id, memory); err != nil {
				return err
			}
			if err := f.SetSharing(id, !noSharing); err != nil {
				return err
			}
			if err := members.Save(path, f); err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "Added member %s (%s), memory %s, sharing %s, home off.\n", m.ID, m.DisplayName, onOff(memory), onOff(!noSharing))
			fmt.Fprintf(out, "Next: `conduit member invite %s` for an app token, or\n", strings.TrimPrefix(m.ID, "m_"))
			fmt.Fprintf(out, "      `conduit pairing telegram approve <code> --principal %s` for Telegram.\n", m.ID)
			return nil
		},
	}
	cmd.Flags().StringVar(&name, "name", "", "Display name shown to the assistant (default: the name)")
	cmd.Flags().StringVar(&kind, "kind", members.KindMember, "member or guest (a guest needs --expires-in and never has memory)")
	cmd.Flags().StringVar(&expiresIn, "expires-in", "", "Expire the member after this long (e.g. 72h)")
	cmd.Flags().BoolVar(&noMemory, "no-memory", false, "Add without their own notes, profile and memory (turn on later with `member set --memory on`)")
	cmd.Flags().BoolVar(&noSharing, "no-sharing", false, "Add without the household space and messages (turn on later with `member set --sharing on`)")
	return cmd
}

func onOff(b bool) string {
	if b {
		return "on"
	}
	return "off"
}

// memberSetCmd is `conduit member set <name>`: the on/off switches here and
// the limits (member_limits.go).
func memberSetCmd() *cobra.Command {
	var memory, sharing, home, cameras, recordings, plugins string
	var limits memberLimitFlags
	cmd := &cobra.Command{
		Use:   "set <name>",
		Short: "Change a member's settings and limits",
		Long: `Change a member's settings (--memory, --sharing, --home, --cameras,
--recordings, --plugins) and limits (--model, --models, --daily-usd, --monthly-usd, --turns-per-hour,
--web-searches). A limit set to "default" follows Conduit's default again.
Everything given is checked before anything is saved, and the running
gateway uses it from the member's next turn. "conduit member show <name>"
prints the limits and what the member has used.

--model is the one model the member's turns run on. It needs a configured
provider and a price. When it cannot be used, their turns are refused; the
gateway never answers them on another model instead.

--recordings lets a member who has the cameras also look back at what they
detected; without --cameras it does nothing.

--plugins replaces the list of plugins they may use, from those whose
config entry lets members in ("members": "shared" or "own"; docs/plugins.md,
"Household members"). A plugin with "member_consent" starts for them only
after they have accepted its notice themselves, by sending /plugins in
their own chat. Taking a plugin off stops it and deletes nothing.`,
		Example: "  conduit member set ana --memory off\n  conduit member set ana --sharing on\n  conduit member set ana --home on\n  conduit member set ana --cameras on --recordings on\n  conduit member set ana --plugins fuel,weather\n  conduit member set ana --model anthropic/claude-haiku-4-5 --daily-usd 1\n  conduit member set ana --model default --daily-usd default",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := members.IDFromSlug(args[0])
			if err != nil {
				return err
			}
			if memory == "" && sharing == "" && home == "" && cameras == "" && recordings == "" && !cmd.Flags().Changed("plugins") && !limits.given() {
				return errNoMemberSetting
			}
			camOn, err := parseOnOff("--cameras", cameras)
			if err != nil {
				return err
			}
			recOn, err := parseOnOff("--recordings", recordings)
			if err != nil {
				return err
			}
			homeOn, err := parseOnOff("--home", home)
			if err != nil {
				return err
			}
			memOn, err := parseOnOff("--memory", memory)
			if err != nil {
				return err
			}
			shareOn, err := parseOnOff("--sharing", sharing)
			if err != nil {
				return err
			}
			f, path, err := memberRegistry()
			if err != nil {
				return err
			}
			if memory != "" {
				if err := f.SetMemory(id, memOn); err != nil {
					return err
				}
			}
			if sharing != "" {
				if err := f.SetSharing(id, shareOn); err != nil {
					return err
				}
			}
			if home != "" {
				if err := f.SetHome(id, homeOn); err != nil {
					return err
				}
			}
			if cameras != "" {
				if err := f.SetCameras(id, camOn); err != nil {
					return err
				}
			}
			out := cmd.OutOrStdout()
			var pluginNotes []string
			if cmd.Flags().Changed("plugins") {
				if pluginNotes, err = setMemberPlugins(f, id, plugins); err != nil {
					return err
				}
			}
			if limits.given() {
				if err := setMemberLimits(f, id, &limits, out); err != nil {
					return err
				}
			}
			if recordings != "" {
				if err := f.SetRecordings(id, recOn); err != nil {
					return err
				}
			}
			if err := members.Save(path, f); err != nil {
				return err
			}
			if limits.given() {
				fmt.Fprintf(out, "Limits of %s changed, from their next turn on. `conduit member show %s` prints them.\n", id, strings.TrimPrefix(id, "m_"))
			}
			for _, n := range pluginNotes {
				fmt.Fprintln(out, n)
			}
			if recordings != "" {
				m, _ := f.Get(id)
				switch {
				case m.RecordingsOn():
					fmt.Fprintf(out, "Recordings on for %s: they can look back at what the cameras detected, with a still of each.\n", id)
				case recOn:
					fmt.Fprintf(out, "Recordings on for %s, but their cameras are off, so they see neither: `conduit member set %s --cameras on`.\n", id, strings.TrimPrefix(id, "m_"))
				default:
					fmt.Fprintf(out, "Recordings off for %s: their next look back is refused. What the cameras switch allows is unchanged.\n", id)
				}
			}
			if cameras != "" {
				if camOn {
					fmt.Fprintf(out, "Cameras on for %s: they can see every camera the gateway relays (stills and live view, with sound) in their app.\n", id)
				} else {
					fmt.Fprintf(out, "Cameras off for %s: their next camera request is refused, a running live view included.\n", id)
				}
			}
			if memory != "" {
				if memOn {
					fmt.Fprintf(out, "Memory on for %s: from their next turn they have their own notes, profile and memory.\n", id)
				} else {
					fmt.Fprintf(out, "Memory off for %s: from their next call the assistant no longer reads or writes their notes, profile or memory.\n", id)
					fmt.Fprintf(out, "Nothing was deleted: the files stay in %s; `conduit member remove %s --purge` deletes them.\n",
						filepath.Join(filepath.Dir(path), id), strings.TrimPrefix(id, "m_"))
				}
			}
			if sharing != "" {
				if shareOn {
					fmt.Fprintf(out, "Sharing on for %s: from their next turn they have the household space and messages.\n", id)
				} else {
					fmt.Fprintf(out, "Sharing off for %s: from their next call they no longer see the household space, published notes or messages, and nobody can share with or message them.\n", id)
					fmt.Fprintf(out, "Nothing was deleted: their shared items stay; `conduit member remove %s --purge` deletes them.\n", strings.TrimPrefix(id, "m_"))
				}
			}
			if home != "" {
				printHomeSwitch(out, f, id, homeOn)
			}
			return nil
		},
	}
	limits.register(cmd)
	cmd.Flags().StringVar(&memory, "memory", "", "on or off")
	cmd.Flags().StringVar(&sharing, "sharing", "", "on or off")
	cmd.Flags().StringVar(&cameras, "cameras", "", "on or off: the owner's cameras (stills and live view) in their app; never for a guest")
	cmd.Flags().StringVar(&plugins, "plugins", "", "the plugins they may use, comma separated, or none; never for a guest")
	cmd.Flags().StringVar(&recordings, "recordings", "", "on or off: looking back at what the cameras detected, on top of --cameras; never for a guest")
	cmd.Flags().StringVar(&home, "home", "", "on or off: their own home screen, the owner's shared tiles and the devices granted to them")
	return cmd
}

// parseOnOff reads an on/off flag value ("" = not given).
func parseOnOff(flag, v string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "on":
		return true, nil
	case "off", "":
		return false, nil
	}
	return false, fmt.Errorf("%s must be on or off (got %q)", flag, v)
}

func memberListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List members",
		RunE: func(cmd *cobra.Command, args []string) error {
			f, path, err := memberRegistry()
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if len(f.Members) == 0 {
				fmt.Fprintf(out, "No members (%s does not list any).\n", path)
				return nil
			}
			w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "ID\tNAME\tKIND\tSTATUS\tMEMORY\tSHARING\tHOME\tCAMERAS\tRECORDINGS\tPLUGINS\tCREATED")
			now := time.Now()
			for _, m := range f.Members {
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", m.ID, m.DisplayName, m.Kind, memberStatus(m, now), onOff(m.MemoryOn()),
					onOff(m.Limits.Sharing), homeSummary(m), onOff(m.CamerasOn()), onOff(m.RecordingsOn()), pluginSummary(m), m.CreatedAt.Format("2006-01-02"))
			}
			return w.Flush()
		},
	}
}

// memberSetDisabledCmd is `member disable` (disabled=true) or `member enable`.
func memberSetDisabledCmd(disabled bool) *cobra.Command {
	use, short := "enable <name>", "Re-enable a disabled member (tokens and pairings must be issued again)"
	if disabled {
		use, short = "disable <name>", "Disable a member now: refuse their turns, revoke their tokens, unpair their chats"
	}
	return &cobra.Command{
		Use:   use,
		Short: short,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := members.IDFromSlug(args[0])
			if err != nil {
				return err
			}
			f, path, err := memberRegistry()
			if err != nil {
				return err
			}
			if err := f.SetDisabled(id, disabled, time.Now()); err != nil {
				return err
			}
			if err := members.Save(path, f); err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if !disabled {
				fmt.Fprintf(out, "Member %s enabled.\n", id)
				return nil
			}
			fmt.Fprintf(out, "Member %s disabled: the gateway refuses their turns from now on.\n", id)
			return revokeMemberAccess(cmd.OutOrStdout(), id)
		},
	}
}

// revokeMemberAccess revokes a member's tokens (live connections close at
// the gateway's next token re-check) and supersedes their pairings.
func revokeMemberAccess(out io.Writer, id string) error {
	var errs []error
	if n, err := auth.RevokePrincipalTokens(tokenCLIConfig, id); err != nil {
		errs = append(errs, fmt.Errorf("revoke tokens: %w", err))
	} else {
		fmt.Fprintf(out, "Revoked %d token(s).\n", n)
	}
	if n, err := telegram.SupersedeMemberPairings(pairingCLIConfig, id); err != nil {
		errs = append(errs, fmt.Errorf("unpair telegram chats: %w", err))
	} else {
		fmt.Fprintf(out, "Unpaired %d Telegram chat(s).\n", n)
	}
	if path, err := memberKeysPath(); err != nil {
		errs = append(errs, fmt.Errorf("remove SSH keys: %w", err))
	} else if n, err := internalssh.RemoveMemberKeys(path, func(k internalssh.MemberKey) bool { return k.Principal == id }); err != nil {
		errs = append(errs, fmt.Errorf("remove SSH keys: %w", err))
	} else if n > 0 {
		fmt.Fprintf(out, "Removed %d SSH key(s).\n", n)
	}
	return errors.Join(errs...)
}

func memberRemoveCmd() *cobra.Command {
	var purge, yes bool
	cmd := &cobra.Command{
		Use:   "remove <name>",
		Short: "Remove a member: revoke their access and delete their registry entry",
		Long: `Remove a member: revoke their tokens, unpair their chats, remove their SSH
keys and delete the registry entry. The registry keeps a tombstone: the id is never given to
another member.

Without --purge their conversations stay in the gateway database, still
marked as theirs and hidden from the owner's tools, and their notes,
profile and memory stay in <data_dir>/members/<id>/.

With --purge (after you type the member id to confirm) their data is
deleted: their sessions and messages from the gateway database in one
transaction (with the session surfaces and dead-lettered messages), their
messages from the search index, their part of the household space
(every item they wrote, a list of theirs with all its entries, their
place in every audience, their mutes and every relayed message to or
from them; items others shared with them stay, without them), and
<data_dir>/members/<id>/ (notes, profile, memory database, usage ledger, and
what plugins of their own keep). Running remove --purge again on a
removed member finishes a purge that was interrupted. A running gateway
stops using the member's memory at once (the registry says they are gone)
and never recreates the directory.

With --purge their home screen tiles are deleted too, with the images
only they stored (an image someone else also stored, or that any other
saved surface still shows, is kept).

What --purge does not delete: backups made before (conduit backup
archives), images they stored before the media ownership index existed
(phase 4; such images have no record and count as the owner's), and the
metadata lines of the member audit log (logs/principals.jsonl) and the
tool policy log, which hold no message content.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := members.IDFromSlug(args[0])
			if err != nil {
				return err
			}
			f, path, err := memberRegistry()
			if err != nil {
				return err
			}
			_, listed := f.Get(id)
			if !listed && !(purge && f.WasRemoved(id)) {
				return fmt.Errorf("no member %s", id)
			}
			out := cmd.OutOrStdout()
			dir := filepath.Join(filepath.Dir(path), id)
			if purge && !yes {
				fmt.Fprintf(out, "This deletes %s and all of %s's conversations permanently. Type %s to confirm: ", dir, id, id)
				line, _ := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
				if strings.TrimSpace(line) != id {
					return errors.New("not confirmed; nothing was changed")
				}
			}
			if listed {
				if err := revokeMemberAccess(out, id); err != nil {
					return fmt.Errorf("%w; the registry entry was kept", err)
				}
				if err := f.Remove(id, time.Now()); err != nil {
					return err
				}
				if err := members.Save(path, f); err != nil {
					return err
				}
				fmt.Fprintf(out, "Member %s removed.\n", id)
			}
			if !purge {
				return nil
			}
			if err := purgeMemberShared(cmd.Context(), out, filepath.Dir(path), id); err != nil {
				return fmt.Errorf("%w; run `conduit member remove %s --purge` again to finish", err, strings.TrimPrefix(id, "m_"))
			}
			if err := purgeMemberConversations(cmd.Context(), out, id); err != nil {
				return fmt.Errorf("%w; run `conduit member remove %s --purge` again to finish", err, strings.TrimPrefix(id, "m_"))
			}
			if err := purgeMemberHome(cmd.Context(), out, id); err != nil {
				return fmt.Errorf("%w; run `conduit member remove %s --purge` again to finish", err, strings.TrimPrefix(id, "m_"))
			}
			if err := removeMemberDir(dir); err != nil {
				return err
			}
			fmt.Fprintf(out, "Deleted %s.\n", dir)
			return nil
		},
	}
	cmd.Flags().BoolVar(&purge, "purge", false, "Also delete the member's conversations, notes, profile, memory and plugin records")
	cmd.Flags().BoolVar(&yes, "yes", false, "Do not ask for confirmation")
	return cmd
}

func memberInviteCmd() *cobra.Command {
	var expiresIn string
	cmd := &cobra.Command{
		Use:   "invite <name>",
		Short: "Create an app token for a member (shown once)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := members.IDFromSlug(args[0])
			if err != nil {
				return err
			}
			if err := checkActiveMember(id); err != nil {
				return err
			}
			tok, err := auth.CreateMemberToken(tokenCLIConfig, id, expiresIn)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "Member token for %s (shown once; it cannot be retrieved again):\n\n%s\n\n", id, tok.Token)
			fmt.Fprintf(out, "Token ID: %s\n", tok.TokenID)
			if tok.ExpiresAt != nil {
				fmt.Fprintf(out, "Expires: %s\n", tok.ExpiresAt.Format(time.RFC3339))
			}
			fmt.Fprintf(out, "Give the member the gateway URL, this token and, with TLS on, the certificate pin from `conduit tls show`.\n")
			return nil
		},
	}
	cmd.Flags().StringVar(&expiresIn, "expires-in", "", "Token lifetime (e.g. 30d, 1y); default never")
	return cmd
}

func memberAuditCmd() *cobra.Command {
	var since time.Duration
	cmd := &cobra.Command{
		Use:   "audit [name]",
		Short: "Show member activity (metadata only: turns, tools, refusals, spend)",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := ""
			if len(args) == 1 {
				var err error
				if id, err = members.IDFromSlug(args[0]); err != nil {
					return err
				}
			}
			root, err := memberDataRoot()
			if err != nil {
				return err
			}
			evs, err := members.ReadAudit(filepath.Join(root, "logs", members.AuditFile), id)
			if err != nil {
				return err
			}
			from := time.Now().Add(-since)
			w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "TIME\tPRINCIPAL\tEVENT\tTOOL\tOK\tCOST\tREASON")
			for _, e := range evs {
				if since > 0 && e.Time.Before(from) {
					continue
				}
				ok := ""
				if e.OK != nil {
					ok = fmt.Sprint(*e.OK)
				}
				cost := ""
				if e.CostUSD > 0 {
					cost = fmt.Sprintf("$%.4f", e.CostUSD)
				}
				what := e.Tool
				if e.Event == members.EventPluginConsent {
					what = e.Item + " " + e.Action // which plugin they accepted, withdrew or deleted
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", e.Time.Local().Format("2006-01-02 15:04:05"),
					e.Principal, e.Event, what, ok, cost, e.Reason)
			}
			return w.Flush()
		},
	}
	cmd.Flags().DurationVar(&since, "since", 7*24*time.Hour, "How far back (0 = everything)")
	return cmd
}
