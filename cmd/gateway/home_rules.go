package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"conduit/internal/surface"
)

// `conduit home rules list|explain`: the owner's home rules and where a
// tile's place and size come from (surface/home_rules*.go), read from
// gateway.db without the gateway. Read-only: rules are changed by the
// agent (Widget rule_set, rule_remove) and drags in a client.

// HomeRootCmd is `conduit home`.
func HomeRootCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "home",
		Short: "The rich clients' home screen (read-only)",
	}
	rules := &cobra.Command{
		Use:   "rules",
		Short: "Home rules: where tiles go and how they are sized",
		Long: `Home rules are standing wishes the agent keeps about the home screen
("Acme tiles on page Music, 2 wide", "lay out page Energy as columns").
They apply in order; a later rule overrides a property an earlier one set.
A tile the user placed by hand keeps their choice over any rule until it is
reset in a client or by the agent. These commands read gateway.db and
change nothing.`,
	}
	rules.AddCommand(homeRulesListCmd(), homeRulesExplainCmd())
	cmd.AddCommand(rules)
	return cmd
}

func homeRulesListCmd() *cobra.Command {
	var asJSON bool
	c := &cobra.Command{
		Use:   "list",
		Short: "List the home rules in order",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			db, _, err := openMemoStore()
			if err != nil {
				return err
			}
			defer db.Close()
			return runHomeRulesList(db, asJSON, cmd.OutOrStdout())
		},
	}
	c.Flags().BoolVar(&asJSON, "json", false, "Print JSON")
	return c
}

func homeRulesExplainCmd() *cobra.Command {
	var asJSON bool
	c := &cobra.Command{
		Use:   "explain <tile id>",
		Short: "Say where each of a home tile's properties comes from",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			db, _, err := openMemoStore()
			if err != nil {
				return err
			}
			defer db.Close()
			return runHomeRulesExplain(db, args[0], asJSON, cmd.OutOrStdout())
		},
	}
	c.Flags().BoolVar(&asJSON, "json", false, "Print JSON")
	return c
}

// readHomeRules reads the saved rules; a row that cannot be used is
// reported in skipped and left out, as the gateway does.
func readHomeRules(db *sql.DB) (rules []surface.HomeRule, skipped []string, err error) {
	rows, err := db.Query(`SELECT id, match, "set" FROM home_rules ORDER BY pos, id`)
	if err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return nil, nil, nil // before migration 32: no rules
		}
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, match, set string
		if err := rows.Scan(&id, &match, &set); err != nil {
			return nil, nil, err
		}
		r, err := surface.DecodeHomeRule(id, match, set)
		if err != nil {
			skipped = append(skipped, fmt.Sprintf("%s: %v", id, err))
			continue
		}
		rules = append(rules, r)
	}
	return rules, skipped, rows.Err()
}

func runHomeRulesList(db *sql.DB, asJSON bool, out io.Writer) error {
	rules, skipped, err := readHomeRules(db)
	if err != nil {
		return err
	}
	if asJSON {
		if rules == nil {
			rules = []surface.HomeRule{}
		}
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(map[string]any{"rules": rules, "skipped": skipped})
	}
	if len(rules) == 0 {
		fmt.Fprintln(out, "No home rules.")
	}
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	for i, r := range rules {
		raw, _ := json.Marshal(r)
		fmt.Fprintf(tw, "%d\t%s\t%s\n", i+1, r.ID, raw)
	}
	_ = tw.Flush()
	for _, s := range skipped {
		fmt.Fprintf(out, "left out (cannot be used): %s\n", s)
	}
	return nil
}

func runHomeRulesExplain(db *sql.DB, id string, asJSON bool, out io.Writer) error {
	rules, _, err := readHomeRules(db)
	if err != nil {
		return err
	}
	pages, err := readHomePagesForCLI(db)
	if err != nil {
		return err
	}
	tile, err := readHomeTileForCLI(db, id)
	if err != nil {
		return err
	}
	ex := surface.ExplainHomeRules(tile, rules, pages)
	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(ex)
	}
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "PROPERTY\tVALUE\tFROM")
	for _, p := range ex.Props {
		from := p.Source
		if p.Base != "" {
			from += " (otherwise " + p.Base + ")"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\n", p.Prop, p.Value, from)
	}
	return tw.Flush()
}

func readHomePagesForCLI(db *sql.DB) ([]surface.Page, error) {
	rows, err := db.Query(`SELECT id, name FROM surface_home_pages ORDER BY pos, id`)
	if err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return nil, nil
		}
		return nil, err
	}
	defer rows.Close()
	var pages []surface.Page
	for rows.Next() {
		var p surface.Page
		if err := rows.Scan(&p.ID, &p.Name); err != nil {
			return nil, err
		}
		pages = append(pages, p)
	}
	return pages, rows.Err()
}

// readHomeTileForCLI reads the owner's tile id; a built-in tile with no
// row is explained as unplaced.
func readHomeTileForCLI(db *sql.DB, id string) (*surface.Widget, error) {
	var (
		page             sql.NullString
		order, col, span int
		size, overrides  string
	)
	err := db.QueryRow(`SELECT page, ord, col, span, size, overrides FROM surface_home_widgets
		WHERE id = ? AND principal = 'owner'`, id).Scan(&page, &order, &col, &span, &size, &overrides)
	if err == sql.ErrNoRows {
		if surface.IsHomeBuiltIn(id) {
			return &surface.Widget{ID: id, Slot: surface.HomeScope}, nil
		}
		return nil, fmt.Errorf("no home tile %q", id)
	}
	if err != nil {
		return nil, err
	}
	w := &surface.Widget{ID: id, Slot: surface.HomeScope, Page: page.String, Order: order, Column: col, Span: span}
	if ts, err := surface.DecodeTileSize(size); err == nil {
		w.Size = ts
	}
	if o, err := surface.DecodeOverrides(overrides); err == nil {
		w.Overrides = o
	}
	return w, nil
}
