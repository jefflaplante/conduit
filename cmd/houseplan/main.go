// Command houseplan turns Polycam floor plan exports into a plan for the
// house view: docs/house-plan.md. It runs on its own: no gateway, no config,
// no network.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"

	"conduit/internal/houseplan"
)

func main() {
	if err := root().Execute(); err != nil {
		fmt.Fprintln(os.Stderr, "houseplan:", err)
		os.Exit(1)
	}
}

func root() *cobra.Command {
	c := &cobra.Command{
		Use:   "houseplan",
		Short: "Turn Polycam floor plan exports into a house plan for Conduit",
		Long: `Turn Polycam floor plan exports into a house plan for Conduit.

  houseplan init first.zip upstairs.zip        a fixes file with every floor and room, to edit
  houseplan convert first.zip upstairs.zip     house.json, and house.html to check it by
  conduit house import house.json              on the gateway

Name the exports from the lowest floor up. Each is the zip Polycam makes, a
folder with its files, or a DXF with its CSV beside it.`,
		SilenceUsage: true, SilenceErrors: true,
	}
	c.AddCommand(initCmd(), convertCmd())
	return c
}

const fixesName = "house-fixes.json"

func initCmd() *cobra.Command {
	var out string
	c := &cobra.Command{
		Use:   "init <export>...",
		Short: "Write a fixes file with every floor and room under its scanned name",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			scans, _, err := houseplan.Read(args)
			if err != nil {
				return err
			}
			var buf bytes.Buffer
			e := json.NewEncoder(&buf)
			e.SetEscapeHTML(false)
			e.SetIndent("", "  ")
			if err := e.Encode(houseplan.Starter(scans)); err != nil {
				return err
			}
			// Never over one the owner has worked on.
			f, err := os.OpenFile(out, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
			if errors.Is(err, os.ErrExist) {
				return fmt.Errorf("%s is there already; remove it or use -o", out)
			}
			if err != nil {
				return err
			}
			_, err = f.Write(buf.Bytes())
			if err = errors.Join(err, f.Close()); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Wrote %s. Edit it, then run houseplan convert with --fixes %s.\n", out, out)
			return nil
		},
	}
	c.Flags().StringVarP(&out, "output", "o", fixesName, "the fixes file to write")
	return c
}

func convertCmd() *cobra.Command {
	var out, preview, fixes string
	c := &cobra.Command{
		Use:   "convert <export>...",
		Short: "Write the house plan and a page to check it by",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			fix := &houseplan.Fixes{}
			if fixes != "" {
				raw, err := os.ReadFile(fixes)
				if err != nil {
					return err
				}
				if fix, err = houseplan.ReadFixes(raw); err != nil {
					return fmt.Errorf("%s: %w", filepath.Base(fixes), err)
				}
			}
			scans, notes, err := houseplan.Read(args)
			if err != nil {
				return err
			}
			r, err := houseplan.Convert(scans, notes, fix)
			if err != nil {
				return err
			}
			if err := write(out, r.JSON); err != nil {
				return err
			}
			if preview != "" {
				if err := write(preview, r.Preview); err != nil {
					return err
				}
			}
			report(cmd.OutOrStdout(), r, out, preview)
			return nil
		},
	}
	c.Flags().StringVarP(&out, "output", "o", "house.json", "the plan to write")
	c.Flags().StringVar(&preview, "preview", "house.html", `the page to check it by; "" writes none`)
	c.Flags().StringVar(&fixes, "fixes", "", "a fixes file (houseplan init)")
	return c
}

func report(w io.Writer, r *houseplan.Result, out, preview string) {
	for _, s := range r.Summary {
		fmt.Fprintln(w, s)
	}
	if len(r.Notes) > 0 {
		fmt.Fprintln(w, "\nTo check:")
		for _, n := range r.Notes {
			fmt.Fprintln(w, "  -", n)
		}
	}
	fmt.Fprintf(w, "\nWrote %s.", out)
	if preview != "" {
		fmt.Fprintf(w, " Open %s in a browser to check it.", preview)
	}
	fmt.Fprintf(w, "\nThen, on the gateway: conduit house import %s\n", out)
}

// write replaces the file in one go. A floor plan is for its owner only.
func write(path string, raw []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".houseplan-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name()) // gone already when all went well
	_, err = f.Write(raw)
	if err = errors.Join(err, f.Chmod(0o600), f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
