package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"conduit/internal/database"
	"conduit/internal/media"
	"conduit/internal/members"
)

// Member home (multi-user phase 4): `conduit member grant`, `ungrant` and
// `grants`. Grants are default deny: a member sees and controls nothing
// until the owner grants entities or areas here, and locks, alarm panels,
// scenes and scripts are refused (members.ErrNotGrantable).

func memberGrantCmd() *cobra.Command {
	var ents, areas []string
	var maxTier string
	cmd := &cobra.Command{
		Use:   "grant <name>",
		Short: "Grant a member home devices (--entity ID, --area NAME, --max-tier direct|confirm)",
		Long: `Grant a member home devices: entity ids (--entity, repeatable) and areas
(--area, repeatable; every entity the registry places in that area, now
and later). Locks, alarm panels, scenes and scripts can never be granted.
--max-tier caps what the member may control: direct (lights, switches,
fans, media; the default) or confirm (covers, thermostats, valves, each
command confirmed by the member). The member needs --home on (member
set) to see anything.`,
		Example: "  conduit member grant ana --entity light.guest_room --area \"Guest room\"\n  conduit member grant ana --max-tier confirm",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := members.IDFromSlug(args[0])
			if err != nil {
				return err
			}
			if len(ents) == 0 && len(areas) == 0 && maxTier == "" {
				return errors.New("give --entity, --area and/or --max-tier")
			}
			f, path, err := memberRegistry()
			if err != nil {
				return err
			}
			if len(ents) > 0 || len(areas) > 0 {
				if err := f.Grant(id, ents, areas); err != nil {
					return err
				}
			}
			if maxTier != "" {
				if err := f.SetMaxTier(id, maxTier); err != nil {
					return err
				}
			}
			if err := members.Save(path, f); err != nil {
				return err
			}
			return printGrants(cmd.OutOrStdout(), f, id)
		},
	}
	cmd.Flags().StringArrayVar(&ents, "entity", nil, "Entity id to grant (repeatable)")
	cmd.Flags().StringArrayVar(&areas, "area", nil, "Area to grant (repeatable)")
	cmd.Flags().StringVar(&maxTier, "max-tier", "", "direct or confirm")
	return cmd
}

func memberUngrantCmd() *cobra.Command {
	var ents, areas []string
	var all bool
	cmd := &cobra.Command{
		Use:     "ungrant <name>",
		Short:   "Take home devices back from a member (--entity, --area, --all)",
		Example: "  conduit member ungrant ana --entity light.guest_room\n  conduit member ungrant ana --all",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := members.IDFromSlug(args[0])
			if err != nil {
				return err
			}
			if len(ents) == 0 && len(areas) == 0 && !all {
				return errors.New("give --entity, --area or --all")
			}
			f, path, err := memberRegistry()
			if err != nil {
				return err
			}
			if err := f.Ungrant(id, ents, areas, all); err != nil {
				return err
			}
			if err := members.Save(path, f); err != nil {
				return err
			}
			return printGrants(cmd.OutOrStdout(), f, id)
		},
	}
	cmd.Flags().StringArrayVar(&ents, "entity", nil, "Entity id to take back (repeatable)")
	cmd.Flags().StringArrayVar(&areas, "area", nil, "Area to take back (repeatable)")
	cmd.Flags().BoolVar(&all, "all", false, "Take back every grant")
	return cmd
}

func memberGrantsCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "grants <name>",
		Short: "Show a member's home switch and granted devices",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := members.IDFromSlug(args[0])
			if err != nil {
				return err
			}
			f, _, err := memberRegistry()
			if err != nil {
				return err
			}
			return printGrants(cmd.OutOrStdout(), f, id)
		},
	}
}

func printGrants(out io.Writer, f *members.File, id string) error {
	m, ok := f.Get(id)
	if !ok {
		return fmt.Errorf("no member %s", id)
	}
	fmt.Fprintf(out, "%s: home %s\n", id, onOff(m.HomeOn()))
	g := m.Grants()
	if g == nil {
		fmt.Fprintln(out, "  no devices granted")
		return nil
	}
	tier := g.MaxTier
	if tier == "" {
		tier = "direct"
	}
	fmt.Fprintf(out, "  max tier: %s\n", tier)
	fmt.Fprintf(out, "  entities: %s\n", listOrNone(g.Entities))
	fmt.Fprintf(out, "  areas:    %s\n", listOrNone(g.Areas))
	if !m.HomeOn() {
		fmt.Fprintf(out, "  (home is off: nothing is shown until `conduit member set %s --home on`)\n", strings.TrimPrefix(id, "m_"))
	}
	return nil
}

func listOrNone(l []string) string {
	if len(l) == 0 {
		return "none"
	}
	return strings.Join(l, ", ")
}

// homeSummary is the HOME column of `member list`.
func homeSummary(m members.Member) string {
	if !m.HomeOn() {
		return "off"
	}
	g := m.Grants()
	if g == nil {
		return "on, no devices"
	}
	return fmt.Sprintf("on, %d entities, %d areas", len(g.Entities), len(g.Areas))
}

// printHomeSwitch explains a --home change.
func printHomeSwitch(out io.Writer, f *members.File, id string, on bool) {
	if !on {
		fmt.Fprintf(out, "Home off for %s: their home screen, the shared tiles and every device are gone from their next frame; grants and tiles are kept.\n", id)
		return
	}
	fmt.Fprintf(out, "Home on for %s: their own home screen and the tiles you share.\n", id)
	if m, ok := f.Get(id); ok && m.Grants() == nil {
		fmt.Fprintf(out, "No devices are granted yet: `conduit member grant %s --entity <id>`.\n", strings.TrimPrefix(id, "m_"))
	}
}

// purgeMemberHome deletes member id's home tiles and the images only they
// stored (`member remove --purge`, phase 4). Run after their conversations
// are purged, so no surface of theirs still lists an image. Files go
// first, then the rows, so an interrupted purge finds the same images
// when it runs again.
func purgeMemberHome(ctx context.Context, out io.Writer, id string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	env, err := loadMaintenanceEnv()
	if err != nil {
		return err
	}
	db, err := initDatabase(env.dbPath)
	if err != nil {
		return err
	}
	defer db.Close()
	// A database the gateway has not migrated to phase 4 yet holds no
	// member home or media record.
	var n int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'media_owner'`).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		fmt.Fprintln(out, "No home tiles or image records (the gateway database predates member homes).")
		return nil
	}
	ids, err := database.MediaOnlyOwnedBy(ctx, db, id)
	if err != nil {
		return err
	}
	root, err := memberDataRoot()
	if err != nil {
		return err
	}
	deleted := 0
	if len(ids) > 0 {
		store, err := media.NewStore(filepath.Join(root, "media"), 0)
		if err != nil {
			return err
		}
		for _, mid := range ids {
			if err := store.Delete(mid); err != nil {
				return fmt.Errorf("delete image %s: %w", mid, err)
			}
			deleted++
		}
	}
	tiles, rows, err := database.PurgePrincipalHome(ctx, db, id)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "Deleted %d home tile(s), %d image(s) only they stored, %d image ownership record(s).\n", tiles, deleted, rows)
	return nil
}
