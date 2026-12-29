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
	"conduit/internal/entities"
	"conduit/internal/media"
	"conduit/internal/members"
)

// Member home (multi-user phase 4): `conduit member grant`, `ungrant` and
// `grants`. Grants are default deny: a member sees and controls nothing
// until the owner grants entities or areas here, and locks, alarm panels,
// scenes, scripts and automations are refused (members.ErrNotGrantable).

func memberGrantCmd() *cobra.Command {
	var ents, areas, deny []string
	var maxTier string
	cmd := &cobra.Command{
		Use:   "grant <name>",
		Short: "Grant a member home devices (--entity ID, --area NAME, --max-tier direct|confirm, --deny-entity ID)",
		Long: `Grant a member home devices: entity ids (--entity, repeatable) and areas
(--area, repeatable).

An area grant covers every device in that area, now and later, EXCEPT
security devices: cameras, sirens, trackers, covers that are garage doors,
gates or doors (or of unknown kind), door, window, opening, lock, motion,
occupancy, presence, tamper, safety and vibration sensors (or binary
sensors of unknown kind), and the parts of a lock or alarm device. A
security device can only be granted by its own id (--entity), with
--max-tier confirm where its tier is confirm. Locks, alarm panels, scenes,
scripts and automations can never be granted.

A switch or light relay wired to a door opener or a gate cannot be
recognised as a security device: grant such an area with care, or keep the
device out with --deny-entity, which always wins over area and entity
grants (--undeny-entity on ungrant takes it off the list).

--max-tier caps what the member may control: direct (the default) or
confirm (covers, thermostats, valves; each command confirmed by the
member); with direct, confirm-tier devices in a granted area are not
covered. An area is stored by its stable id (Home Assistant's area_id):
give the id or the area's exact current name; an area without a stable id
cannot be granted. The member needs --home on (member set) to see
anything. Names are resolved and ids checked against the device index the
running gateway writes (<data_dir>/members/home-index.json).`,
		Example: "  conduit member grant ana --area \"Guest room\" --deny-entity switch.guest_door_relay\n  conduit member grant ana --entity cover.garage_door --max-tier confirm",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := members.IDFromSlug(args[0])
			if err != nil {
				return err
			}
			if len(ents) == 0 && len(areas) == 0 && maxTier == "" && len(deny) == 0 {
				return errors.New("give --entity, --area, --max-tier and/or --deny-entity")
			}
			f, path, err := memberRegistry()
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			root, err := memberDataRoot()
			if err != nil {
				return err
			}
			idx, idxErr := members.ReadHomeIndex(root)
			areaIDs, err := resolveAreas(out, idx, idxErr, areas)
			if err != nil {
				return err
			}
			for _, e := range ents {
				switch {
				case idxErr != nil:
					fmt.Fprintf(out, "warning: cannot check %s: %v\n", e, idxErr)
				case !idx.HasEntity(e):
					fmt.Fprintf(out, "warning: %s matches no current device; it is granted anyway and applies if one appears\n", e)
				}
			}
			if len(ents) > 0 || len(areaIDs) > 0 {
				if err := f.Grant(id, ents, areaIDs); err != nil {
					return err
				}
			}
			if maxTier != "" {
				if err := f.SetMaxTier(id, maxTier); err != nil {
					return err
				}
			}
			if len(deny) > 0 {
				if err := f.DenyEntities(id, deny, false); err != nil {
					return err
				}
			}
			if err := members.Save(path, f); err != nil {
				return err
			}
			return printGrants(out, f, id)
		},
	}
	cmd.Flags().StringArrayVar(&ents, "entity", nil, "Entity id to grant (repeatable)")
	cmd.Flags().StringArrayVar(&areas, "area", nil, "Area id or exact current name to grant; covers every device in it but security devices (repeatable)")
	cmd.Flags().StringVar(&maxTier, "max-tier", "", "direct or confirm")
	cmd.Flags().StringArrayVar(&deny, "deny-entity", nil, "Entity id this member never gets, whatever the grants (repeatable)")
	return cmd
}

func memberUngrantCmd() *cobra.Command {
	var ents, areas, undeny []string
	var all bool
	cmd := &cobra.Command{
		Use:     "ungrant <name>",
		Short:   "Take home devices back from a member (--entity, --area, --all; --undeny-entity)",
		Example: "  conduit member ungrant ana --entity light.guest_room\n  conduit member ungrant ana --all",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := members.IDFromSlug(args[0])
			if err != nil {
				return err
			}
			if len(ents) == 0 && len(areas) == 0 && !all && len(undeny) == 0 {
				return errors.New("give --entity, --area, --all or --undeny-entity")
			}
			f, path, err := memberRegistry()
			if err != nil {
				return err
			}
			if err := f.Ungrant(id, ents, areas, all); err != nil {
				return err
			}
			if len(undeny) > 0 {
				if err := f.DenyEntities(id, undeny, true); err != nil {
					return err
				}
			}
			if err := members.Save(path, f); err != nil {
				return err
			}
			return printGrants(cmd.OutOrStdout(), f, id)
		},
	}
	cmd.Flags().StringArrayVar(&ents, "entity", nil, "Entity id to take back (repeatable)")
	cmd.Flags().StringArrayVar(&areas, "area", nil, "Area to take back (repeatable)")
	cmd.Flags().BoolVar(&all, "all", false, "Take back every grant (the deny list stays)")
	cmd.Flags().StringArrayVar(&undeny, "undeny-entity", nil, "Take an entity id off the deny list (repeatable)")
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
	if m.HomeGrants != nil && len(m.HomeGrants.Deny) > 0 {
		fmt.Fprintf(out, "  denied:   %s (always wins)\n", strings.Join(m.HomeGrants.Deny, ", "))
	}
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
	fmt.Fprintf(out, "  areas:    %s (every device but security devices)\n", listOrNone(g.Areas))
	root, err := memberDataRoot()
	if err != nil {
		return err
	}
	idx, err := members.ReadHomeIndex(root)
	if err != nil {
		fmt.Fprintf(out, "  devices covered now: unknown (%v)\n", err)
	} else {
		concerned, unmatched := idx.Resolve(g)
		fmt.Fprintf(out, "  devices granted or in a granted area now (device index of %s):\n", idx.WrittenAt.Format("2006-01-02 15:04:05Z"))
		if len(concerned) == 0 {
			fmt.Fprintln(out, "    none")
		}
		for _, c := range concerned {
			fmt.Fprintf(out, "    %s\t%s\t%s\t%s\n", c.ID, c.Domain, c.Tier, grantReason(c))
		}
		for _, u := range unmatched {
			fmt.Fprintf(out, "  warning: the grant of %s matches no current device (or one whose tier is not allowed)\n", u)
		}
	}
	if !m.HomeOn() {
		fmt.Fprintf(out, "  (home is off: nothing is shown until `conduit member set %s --home on`)\n", strings.TrimPrefix(id, "m_"))
	}
	return nil
}

// grantReason is the last column of `member grants`: covered (and how),
// or why a device granted by id or in a granted area is not.
func grantReason(c members.ResolvedGrant) string {
	switch c.Decision {
	case members.DecisionEntity:
		return "covered (entity)"
	case members.DecisionArea:
		return "covered (area " + c.AreaID + ")"
	case members.DecisionSecurity:
		return "not covered: security (grant it by --entity to give it)"
	case members.DecisionTier:
		return "not covered: tier (above --max-tier)"
	case members.DecisionDenied:
		return "not covered: denied"
	case members.DecisionNever:
		return "not covered: never grantable"
	}
	return string(c.Decision)
}

// resolveAreas turns the --area arguments into stable area ids through the
// device index. Without an index only an argument that is itself a valid
// id is accepted, with a warning that it was not checked.
func resolveAreas(out io.Writer, idx *members.HomeIndex, idxErr error, areas []string) ([]string, error) {
	var ids []string
	for _, a := range areas {
		if idxErr != nil {
			if !entities.ValidAreaID(a) {
				return nil, fmt.Errorf("cannot resolve area %q to its id: %v", a, idxErr)
			}
			fmt.Fprintf(out, "warning: area %s was not checked (%v)\n", a, idxErr)
			ids = append(ids, a)
			continue
		}
		id, err := idx.ResolveArea(a)
		if err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, nil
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
			// Uploads are the owner's (members cannot upload): never
			// deleted by a member purge, whatever the records say.
			if item, err := store.Stat(mid); err == nil && item.Upload {
				continue
			}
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
