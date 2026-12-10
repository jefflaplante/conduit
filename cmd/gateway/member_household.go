package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"conduit/internal/members"
	"conduit/internal/shared"

	"github.com/spf13/cobra"
)

// `conduit member household` and `conduit member published` (multi-user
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
	return cmd
}

func memberPublishedCmd() *cobra.Command {
	var setFile string
	var clear bool
	cmd := &cobra.Command{
		Use:   "published",
		Short: "Show, set or clear the household notes members see",
		Long: `The published household notes (<data_dir>/members/shared/published.md) are
shown read-only to every member with sharing on, in their prompt. Use them
for things everyone should know (trash day, house rules, the guest Wi-Fi
name). They start empty and are never written for you: nothing from your
own memory or conversations is copied into them.

  conduit member published                 show them
  conduit member published --set notes.md  replace them with a file ("-" = stdin)
  conduit member published --clear         remove them`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			root, err := memberDataRoot()
			if err != nil {
				return err
			}
			dir := shared.Dir(members.Dir(root))
			out := cmd.OutOrStdout()
			switch {
			case clear && setFile != "":
				return errors.New("give --set or --clear, not both")
			case clear:
				if _, err := shared.WritePublished(dir, "", members.MaxPublishedBytes); err != nil {
					return err
				}
				fmt.Fprintln(out, "Published household notes cleared.")
				return nil
			case setFile != "":
				var raw []byte
				if setFile == "-" {
					raw, err = io.ReadAll(io.LimitReader(cmd.InOrStdin(), members.MaxPublishedBytes+1))
				} else {
					raw, err = os.ReadFile(filepath.Clean(setFile))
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
			}
			text, err := shared.ReadPublished(dir, members.MaxPublishedBytes)
			if err != nil {
				return err
			}
			if text == "" {
				fmt.Fprintln(out, "No household notes are published.")
				return nil
			}
			fmt.Fprintln(out, text)
			return nil
		},
	}
	cmd.Flags().StringVar(&setFile, "set", "", "Replace the notes with this file (\"-\" = stdin)")
	cmd.Flags().BoolVar(&clear, "clear", false, "Remove the notes")
	return cmd
}
