package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"

	"conduit/internal/database"
	"conduit/internal/members"
	"conduit/internal/shared"

	"github.com/spf13/cobra"
)

// `conduit member household` (settings) and its publish, show and usage subcommands (multi-user
// phase 3): the owner's household settings, kept in members.json, and
// the published household notes, members/shared/published.md. The
// running gateway reads both at the next call.

func memberHouseholdCmd() *cobra.Command {
	var names, relayMembers, relayOwner, ownerName string
	var perHour int
	cmd := &cobra.Command{
		Use:   "household",
		Short: "Show or change what members see of each other and whom they may message",
		Long: `Show or change the household settings. Defaults: members see each other's
display names and may relay messages to each other and to the owner;
nothing else crosses between people (each person's notes, memory and
conversations stay their own).

  --member-names off   members see only the owner and themselves
                       (other members' items show "a household member")
  --relay-members off  members may not message each other
  --relay-owner off    members may not message the owner
  --owner-name NAME    how members and notices name the owner
  --relay-per-hour N   messages one person may ask to send per hour (0 = default)`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			f, path, err := memberRegistry()
			if err != nil {
				return err
			}
			changed := false
			for _, sw := range []struct{ flag, setting, v string }{
				{"member-names", "member_names_visible", names},
				{"relay-members", "relay_between_members", relayMembers},
				{"relay-owner", "relay_to_owner", relayOwner},
			} {
				if sw.v == "" {
					continue
				}
				on, err := parseOnOff("--"+sw.flag, sw.v)
				if err != nil {
					return err
				}
				if err := f.SetHouseholdSwitch(sw.setting, on); err != nil {
					return err
				}
				changed = true
			}
			if cmd.Flags().Changed("owner-name") {
				if err := f.SetOwnerName(ownerName); err != nil {
					return err
				}
				changed = true
			}
			if cmd.Flags().Changed("relay-per-hour") {
				if err := f.SetRelayPerHour(perHour); err != nil {
					return err
				}
				changed = true
			}
			if changed {
				if err := members.Save(path, f); err != nil {
					return err
				}
			}
			e := f.Household.Effective()
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "member names visible:  %s\n", onOff(e.MemberNamesVisible))
			fmt.Fprintf(out, "relay between members: %s\n", onOff(e.RelayBetweenMembers))
			fmt.Fprintf(out, "relay to the owner:    %s\n", onOff(e.RelayToOwner))
			fmt.Fprintf(out, "owner name:            %s\n", e.OwnerName)
			fmt.Fprintf(out, "relays per hour:       %d\n", e.RelayPerHour)
			return nil
		},
	}
	cmd.Flags().StringVar(&names, "member-names", "", "on or off")
	cmd.Flags().StringVar(&relayMembers, "relay-members", "", "on or off")
	cmd.Flags().StringVar(&relayOwner, "relay-owner", "", "on or off")
	cmd.Flags().StringVar(&ownerName, "owner-name", "", "How members see the owner (\"\" = the default)")
	cmd.Flags().IntVar(&perHour, "relay-per-hour", 0, "Relay requests per person per hour (0 = the default)")
	cmd.AddCommand(memberHouseholdPublishCmd(), memberHouseholdShowCmd(), memberHouseholdUsageCmd())
	return cmd
}

// memberHouseholdPublishCmd is `conduit member household publish`: the
// owner sets the published household notes directly (no agent involved).
func memberHouseholdPublishCmd() *cobra.Command {
	var file string
	var clear bool
	cmd := &cobra.Command{
		Use:   "publish",
		Short: "Set (--file) or remove (--clear) the household notes members see",
		Long: `The published household notes (<data_dir>/members/shared/published.md) are
shown read-only to every member with sharing on, in their prompt. Use them
for things everyone should know (trash day, house rules, the guest Wi-Fi
name). They start empty and are never written for you: nothing from your
own memory or conversations is copied into them. Your agent can only
propose them; you confirm the exact text in your own conversation.

  conduit member household publish --file notes.md   ("-" = stdin)
  conduit member household publish --clear
  conduit member household show`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if clear == (file != "") {
				return errors.New("give --file or --clear")
			}
			root, err := memberDataRoot()
			if err != nil {
				return err
			}
			dir := shared.Dir(members.Dir(root))
			out := cmd.OutOrStdout()
			if clear {
				if _, err := shared.WritePublished(dir, "", members.MaxPublishedBytes); err != nil {
					return err
				}
				fmt.Fprintln(out, "Published household notes removed.")
				return nil
			}
			var raw []byte
			if file == "-" {
				raw, err = io.ReadAll(io.LimitReader(cmd.InOrStdin(), members.MaxPublishedBytes+1))
			} else {
				raw, err = os.ReadFile(filepath.Clean(file))
			}
			if err != nil {
				return err
			}
			n, err := shared.WritePublished(dir, strings.TrimSpace(string(raw)), members.MaxPublishedBytes)
			if err != nil {
				return err
			}
			fmt.Fprintf(out, "Published household notes saved (%d bytes); members with sharing on see them from their next turn.\n", n)
			return nil
		},
	}
	cmd.Flags().StringVar(&file, "file", "", "Replace the notes with this file (\"-\" = stdin)")
	cmd.Flags().BoolVar(&clear, "clear", false, "Remove the notes")
	return cmd
}

// memberHouseholdShowCmd prints the published household notes.
func memberHouseholdShowCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "show",
		Short: "Show the published household notes",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			root, err := memberDataRoot()
			if err != nil {
				return err
			}
			text, err := shared.ReadPublished(shared.Dir(members.Dir(root)), members.MaxPublishedBytes)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if text == "" {
				fmt.Fprintln(out, "No household notes are published.")
				return nil
			}
			fmt.Fprintln(out, text)
			return nil
		},
	}
}

// memberHouseholdUsageCmd prints the household space's use per author:
// item counts and bytes only, never titles or text (review L6).
func memberHouseholdUsageCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "usage",
		Short: "Show how much of the household space each person uses (counts and bytes, no content)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			root, err := memberDataRoot()
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			dir := shared.Dir(members.Dir(root))
			if !shared.Exists(dir) {
				fmt.Fprintln(out, "The household space is empty.")
				return nil
			}
			s, err := shared.Open(dir, database.BuildDSN)
			if err != nil {
				return err
			}
			defer s.Close()
			usage, err := s.Usage(cmd.Context())
			if err != nil {
				return err
			}
			w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "AUTHOR\tITEMS\tBYTES")
			var total int64
			for _, u := range usage {
				fmt.Fprintf(w, "%s\t%d\t%d\n", u.Author, u.Items, u.Bytes)
				total += u.Bytes
			}
			fmt.Fprintf(w, "total\t\t%d of %d\n", total, int64(members.MaxHouseholdBytes))
			return w.Flush()
		},
	}
}
