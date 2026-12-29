package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"conduit/internal/datadir"
	"conduit/internal/house"
)

// `conduit house import|list|remove` (docs/rich-client.md "House view"):
// the owner's house plans, files in the data directory. A running gateway
// notices a change by itself. import and remove are refused from the
// agent's shell.

const defaultHouse = "home"

// HouseRootCmd is `conduit house`.
func HouseRootCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "house", Short: "House plans for the house view: import, list, remove"}
	cmd.AddCommand(houseImportCmd(), houseListCmd(), houseRemoveCmd())
	return cmd
}

func openHouseFiles() (*house.Files, error) {
	env, err := loadMaintenanceEnv()
	if err != nil {
		return nil, err
	}
	if env.cfg == nil {
		return nil, errors.New("house plans live in the gateway's data directory: this needs its config file (use --config)")
	}
	dd, err := datadir.New(env.cfg.DataDir)
	if err != nil {
		return nil, err
	}
	return house.NewFiles(dd.Root()), nil
}

func houseImportCmd() *cobra.Command {
	var id string
	c := &cobra.Command{
		Use:   "import <file>",
		Short: "Check a parametric floor plan and store it (replaces the house's plan)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if why := agentShellReason(); why != "" {
				return errors.New("house import is not run from the agent's shell: " + why)
			}
			files, err := openHouseFiles()
			if err != nil {
				return err
			}
			p, err := files.Import(id, args[0])
			if err != nil {
				return fmt.Errorf("the plan was not imported: %w", err)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Stored the plan of %q: %d floors, %d rooms, %d parameters.\n", id, len(p.Floors), len(p.Rooms), p.Parameters)
			return nil
		},
	}
	c.Flags().StringVar(&id, "id", defaultHouse, "The house's id")
	return c
}

type houseOut struct {
	ID         string `json:"id"`
	Floors     int    `json:"floors"`
	Rooms      int    `json:"rooms"`
	Parameters int    `json:"parameters"`
	Bytes      int    `json:"bytes"`
	Error      string `json:"error,omitempty"`
}

func houseListCmd() *cobra.Command {
	var asJSON bool
	c := &cobra.Command{
		Use:   "list",
		Short: "List the stored house plans",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			files, err := openHouseFiles()
			if err != nil {
				return err
			}
			return writeHouses(cmd.OutOrStdout(), files, asJSON)
		},
	}
	c.Flags().BoolVar(&asJSON, "json", false, "Print JSON")
	return c
}

func writeHouses(out io.Writer, files *house.Files, asJSON bool) error {
	ids, err := files.IDs()
	if err != nil {
		return err
	}
	rows := make([]houseOut, 0, len(ids))
	for _, id := range ids {
		row := houseOut{ID: id}
		if p, err := files.Plan(id); err != nil {
			row.Error = err.Error()
		} else {
			row.Floors, row.Rooms, row.Parameters, row.Bytes = len(p.Floors), len(p.Rooms), p.Parameters, len(p.Raw)
		}
		rows = append(rows, row)
	}
	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(map[string]any{"houses": rows})
	}
	if len(rows) == 0 {
		fmt.Fprintln(out, "No house plan is stored. Add one with: conduit house import <file>")
		return nil
	}
	tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tFLOORS\tROOMS\tPARAMETERS\tBYTES\tPROBLEM")
	for _, r := range rows {
		fmt.Fprintf(tw, "%s\t%d\t%d\t%d\t%d\t%s\n", r.ID, r.Floors, r.Rooms, r.Parameters, r.Bytes, r.Error)
	}
	return tw.Flush()
}

func houseRemoveCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "remove <id>",
		Short: "Remove a house's plan (where its devices are is kept for a later import)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if why := agentShellReason(); why != "" {
				return errors.New("house remove is not run from the agent's shell: " + why)
			}
			files, err := openHouseFiles()
			if err != nil {
				return err
			}
			if err := files.Remove(args[0]); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Removed the plan of %q. Its device places are kept.\n", args[0])
			return nil
		},
	}
}
