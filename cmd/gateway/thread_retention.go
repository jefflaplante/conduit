package main

import (
	"errors"
	"fmt"
	"io"
	"time"

	"conduit/internal/threads"

	"github.com/spf13/cobra"
)

// `conduit thread retention status|accept-clock`: the trusted clock that
// retention measures due-ness and grace on (internal/threads
// retention_clock.go), and the deletion mode.
func threadRetentionCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "retention",
		Short: "Show retention's trusted clock and deletion mode, or accept the wall clock",
	}
	c.AddCommand(threadRetentionStatusCmd(), threadRetentionAcceptClockCmd())
	return c
}

func threadRetentionStatusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Print the trusted time, the wall clock, any anomaly and the deletion mode",
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, cfg, err := openMemoStore()
			if err != nil {
				return err
			}
			defer db.Close()
			store := threads.NewStore(db)
			r, err := (&threads.TrustedClock{Store: store, Wall: time.Now, ReadOnly: true}).Read(cmd.Context())
			if err != nil {
				return err
			}
			st, err := store.RetentionStatus(cmd.Context())
			if err != nil {
				return err
			}
			printRetentionStatus(cmd.OutOrStdout(), r, st, threadDeletionMode(cfg))
			return nil
		},
	}
}

func printRetentionStatus(out io.Writer, r threads.ClockReading, st threads.RetentionStatus, configured string) {
	f := func(t time.Time) string {
		if t.IsZero() {
			return "-"
		}
		return t.UTC().Format(time.RFC3339)
	}
	fmt.Fprintf(out, "Wall clock:      %s\n", f(r.Wall))
	fmt.Fprintf(out, "Trusted time:    %s (recorded with wall %s)\n", f(r.Trusted), f(st.Wall))
	switch {
	case st.Anomaly != "":
		fmt.Fprintf(out, "Clock anomaly:   %s: deletion is suspended until the owner checks the system clock and runs `conduit thread retention accept-clock`\n", st.Anomaly)
	case r.Anomaly != "":
		fmt.Fprintf(out, "Clock anomaly:   %s: deletion is suspended until it clears (or `conduit thread retention accept-clock`)\n", r.Anomaly)
	}
	fmt.Fprintf(out, "Deletion mode:   %s (config); last applied by the gateway: %s\n", configured, dash(st.Mode))
	if !st.EnabledAt.IsZero() {
		fmt.Fprintf(out, "Enabled at:      %s (nothing is deleted before %s)\n", f(st.EnabledAt), f(st.EnabledAt.Add(threads.EnableGrace)))
	}
	if !st.SummariesEnabledAt.IsZero() && st.Mode == threads.DeletionOn {
		fmt.Fprintf(out, "Summaries since: %s (no summarised thread is deleted before %s)\n", f(st.SummariesEnabledAt), f(st.SummariesEnabledAt.Add(threads.EnableGrace)))
	}
}

func threadRetentionAcceptClockCmd() *cobra.Command {
	var yes, offline bool
	c := &cobra.Command{
		Use:   "accept-clock",
		Short: "Make the wall clock retention's trusted time (after checking it is right)",
		Long: `Retention measures due-ness and its grace periods on a trusted time that
advances only with the gateway's own monotonic clock, plus at most 36 hours
across a restart. A wall clock found more than 48 hours ahead of it (a
clock set wrong, or a long downtime) suspends deletion until this command:
after checking the system clock, this makes the current wall clock the
trusted time. Every
"first seen due" record is cleared, so nothing is deleted for at least 24
hours after this. Check the system clock first.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if why := agentShellReason(); why != "" {
				return fmt.Errorf("refused (%s): accepting the clock is the owner's step, never the agent's", why)
			}
			if !yes {
				return errors.New("this makes the current wall clock retention's trusted time; pass --yes to confirm")
			}
			if !offline && gatewayRunning() {
				return errors.New("the gateway is running and keeps the trusted clock in memory; stop it first (or pass --offline if it is not running)")
			}
			db, cfg, err := openMemoStore()
			if err != nil {
				return err
			}
			defer db.Close()
			now := time.Now()
			if err := threads.NewStore(db).AcceptClock(cmd.Context(), now); err != nil {
				return err
			}
			if err := auditThread(cfg, map[string]any{"event": "clock_accepted", "by": "cli", "wall": now.UTC().Format(time.RFC3339)}); err != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "Warning: not audited: %v\n", err)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Trusted time set to %s; due records cleared.\n", now.UTC().Format(time.RFC3339))
			return nil
		},
	}
	c.Flags().BoolVar(&yes, "yes", false, "Confirm")
	c.Flags().BoolVar(&offline, "offline", false, "Run even though a gateway pidfile names a live process")
	return c
}
