package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"conduit/internal/auth"
	"conduit/internal/config"
	"conduit/internal/datadir"
	"conduit/internal/logrotate"
	"conduit/internal/push"
	"conduit/internal/push/apns"
)

// `conduit push status|devices|test|remove` (docs/push.md): the APNs
// provider's configuration and the registered devices, read from the
// config and gateway.db without the gateway. test sends one notification
// with the configured key; remove forgets a device. Both are refused from
// the agent's shell.

// PushRootCmd is `conduit push`.
func PushRootCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "push",
		Short: "Apple push notifications: keys, devices and a test send",
	}
	cmd.AddCommand(pushStatusCmd(), pushDevicesCmd(), pushTestCmd(), pushRemoveCmd())
	return cmd
}

func pushStatusCmd() *cobra.Command {
	var asJSON bool
	c := &cobra.Command{
		Use:   "status",
		Short: "Show whether push is configured and each APNs key loads",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			db, cfg, err := openMemoStore()
			if err != nil {
				return err
			}
			defer db.Close()
			devs, err := push.NewStore(db).List(cmd.Context(), "")
			if err != nil {
				devs = nil
			}
			live, err := push.NewStore(db).ActivityTokens(cmd.Context(), "")
			if err != nil {
				live = nil
			}
			return writePushStatus(cmd.OutOrStdout(), cfg, len(devs), len(live), asJSON)
		},
	}
	c.Flags().BoolVar(&asJSON, "json", false, "Print JSON")
	return c
}

type pushKeyStatus struct {
	Environment string `json:"environment"`
	KeyID       string `json:"key_id"`
	Loads       bool   `json:"loads"`
	Error       string `json:"error,omitempty"`
}

type pushStatusOut struct {
	Enabled bool            `json:"enabled"`
	TeamID  string          `json:"team_id,omitempty"`
	Topics  []string        `json:"topics"`
	Keys    []pushKeyStatus `json:"keys"`
	Devices int             `json:"devices"`
	// LiveActivityTokens start and update the focus timer's Live Activity.
	LiveActivityTokens int `json:"live_activity_tokens"`
}

func pushKeys(cfg *config.Config) []pushKeyStatus {
	var out []pushKeyStatus
	for _, e := range []struct {
		env apns.Environment
		key *config.PushAPNsKey
	}{{apns.Sandbox, cfg.Push.APNs.Sandbox}, {apns.Production, cfg.Push.APNs.Production}} {
		if e.key == nil {
			continue
		}
		ks := pushKeyStatus{Environment: string(e.env), KeyID: e.key.KeyID}
		if _, err := apns.LoadKey(e.key.KeyFile, e.key.KeyID, cfg.Push.APNs.TeamID); err != nil {
			ks.Error = err.Error()
		} else {
			ks.Loads = true
		}
		out = append(out, ks)
	}
	return out
}

func writePushStatus(out io.Writer, cfg *config.Config, devices, live int, asJSON bool) error {
	st := pushStatusOut{Enabled: cfg.Push.Enabled, TeamID: cfg.Push.APNs.TeamID, Topics: cfg.Push.APNs.Topics,
		Keys: pushKeys(cfg), Devices: devices, LiveActivityTokens: live}
	if st.Topics == nil {
		st.Topics = []string{}
	}
	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(st)
	}
	fmt.Fprintf(out, "Push: %s\n", map[bool]string{true: "enabled", false: "off"}[st.Enabled])
	if st.TeamID != "" {
		fmt.Fprintf(out, "Team ID: %s\n", st.TeamID)
	}
	for _, t := range st.Topics {
		fmt.Fprintf(out, "App: %s\n", t)
	}
	if len(st.Keys) == 0 {
		fmt.Fprintln(out, "No APNs key is configured.")
	}
	for _, k := range st.Keys {
		state := "loads"
		if !k.Loads {
			state = "does not load: " + k.Error
		}
		fmt.Fprintf(out, "%s key %s: %s\n", k.Environment, k.KeyID, state)
	}
	fmt.Fprintf(out, "Devices: %d\n", st.Devices)
	fmt.Fprintf(out, "Live Activity tokens (focus timer): %d\n", st.LiveActivityTokens)
	return nil
}

func pushDevicesCmd() *cobra.Command {
	var asJSON bool
	var who string
	c := &cobra.Command{
		Use:   "devices",
		Short: "List the registered devices",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			db, _, err := openMemoStore()
			if err != nil {
				return err
			}
			defer db.Close()
			devs, err := push.NewStore(db).List(cmd.Context(), who)
			if err != nil {
				return err
			}
			return writePushDevices(cmd.OutOrStdout(), devs, asJSON)
		},
	}
	c.Flags().BoolVar(&asJSON, "json", false, "Print JSON")
	c.Flags().StringVar(&who, "principal", "", "Only this principal's devices")
	return c
}

type pushDeviceOut struct {
	ID          string `json:"id"`
	Principal   string `json:"principal"`
	Platform    string `json:"platform"`
	Environment string `json:"environment"`
	Topic       string `json:"topic"`
	Name        string `json:"name,omitempty"`
	AppVersion  string `json:"app_version,omitempty"`
	Client      string `json:"client,omitempty"`
	Token       string `json:"token"` // first 8 hex only
	UpdatedAt   string `json:"updated_at"`
	LastPushAt  string `json:"last_push_at,omitempty"`
	LastStatus  string `json:"last_status,omitempty"`
	Failures    int    `json:"failures"`
}

func pushTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func writePushDevices(out io.Writer, devs []push.Device, asJSON bool) error {
	rows := make([]pushDeviceOut, 0, len(devs))
	for _, d := range devs {
		tok := d.Token
		if len(tok) > 8 {
			tok = tok[:8] + "…"
		}
		rows = append(rows, pushDeviceOut{ID: d.ID, Principal: d.Principal, Platform: d.Platform, Environment: string(d.Environment),
			Topic: d.Topic, Name: d.DeviceName, AppVersion: d.AppVersion, Client: d.Client, Token: tok,
			UpdatedAt: pushTime(d.UpdatedAt), LastPushAt: pushTime(d.LastPushAt), LastStatus: d.LastStatus, Failures: d.FailCount})
	}
	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(map[string]any{"devices": rows})
	}
	if len(rows) == 0 {
		fmt.Fprintln(out, "No devices are registered.")
		return nil
	}
	tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tPRINCIPAL\tDEVICE\tAPP\tENV\tLAST PUSH\tSTATUS")
	for _, r := range rows {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", r.ID, r.Principal, r.Name, r.AppVersion, r.Environment, r.LastPushAt, r.LastStatus)
	}
	return tw.Flush()
}

func pushTestCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "test <device id>",
		Short: "Send a test notification to one device (id from push devices)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if why := agentShellReason(); why != "" {
				return errors.New("push test is not run from the agent's shell: " + why)
			}
			db, cfg, err := openMemoStore()
			if err != nil {
				return err
			}
			defer db.Close()
			d, err := cliPushDispatcher(cfg, push.NewStore(db))
			if err != nil {
				return err
			}
			defer d.Close()
			ctx, cancel := context.WithTimeout(cmd.Context(), 20*time.Second)
			defer cancel()
			res, err := d.Test(ctx, args[0])
			if err != nil {
				return fmt.Errorf("test push: %w", err)
			}
			out := cmd.OutOrStdout()
			if apns.Classify(res) == apns.Accepted {
				fmt.Fprintf(out, "Apple accepted the test notification (apns-id %s).\n", res.APNsID)
				return nil
			}
			fmt.Fprintf(out, "Apple refused it: %d %s\n", res.Status, res.Reason)
			return errors.New("test push refused")
		},
	}
}

// cliPushDispatcher is a dispatcher with the configured keys, for a test
// send from the CLI. It writes to the same audit log as the gateway.
func cliPushDispatcher(cfg *config.Config, store *push.Store) (*push.Dispatcher, error) {
	if !cfg.Push.Enabled {
		return nil, errors.New("push is not enabled in the config")
	}
	var senders []push.Sender
	for _, ks := range pushKeys(cfg) {
		if !ks.Loads {
			continue
		}
		key := cfg.Push.APNs.Sandbox
		if ks.Environment == string(apns.Production) {
			key = cfg.Push.APNs.Production
		}
		k, err := apns.LoadKey(key.KeyFile, key.KeyID, cfg.Push.APNs.TeamID)
		if err != nil {
			continue
		}
		senders = append(senders, apns.NewClient(apns.Environment(ks.Environment), k))
	}
	if len(senders) == 0 {
		return nil, errors.New("no APNs key loads; see conduit push status")
	}
	s, err := auth.ResolveTokenStore(cfg)
	if err != nil || s.Secret == "" {
		return nil, errors.New("the gateway's token secret cannot be read")
	}
	o := push.Options{Store: store, Senders: senders,
		CollapseKey: auth.NewTokenStorage(nil, s.Secret).DeriveKey("push.collapse.v1")}
	if dd, err := datadir.New(cfg.DataDir); err == nil {
		w := logrotate.New(filepath.Join(dd.Root(), "logs", "push.jsonl"), 10<<20, 5)
		o.Audit = func(line []byte) { _ = w.Append(line) }
	}
	return push.New(o), nil
}

func pushRemoveCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "remove <device id>",
		Short: "Forget a device; it registers again the next time its app connects",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if why := agentShellReason(); why != "" {
				return errors.New("push remove is not run from the agent's shell: " + why)
			}
			db, _, err := openMemoStore()
			if err != nil {
				return err
			}
			defer db.Close()
			ok, err := push.NewStore(db).Delete(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("no device %s", args[0])
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Removed %s.\n", args[0])
			return nil
		},
	}
}
