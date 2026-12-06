package main

import (
	"fmt"
	"strings"
	"time"

	"conduit/internal/config"
	"conduit/internal/gateway"
	"conduit/internal/tlscert"

	"github.com/spf13/cobra"
)

// TLSRootCmd is `conduit tls`: inspect and replace the gateway's
// self-signed certificate.
func TLSRootCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "tls",
		Short: "Show or replace the gateway's TLS certificate",
	}
	cmd.AddCommand(tlsShowCmd(), tlsRegenerateCmd())
	return cmd
}

func tlsConfig() (*config.Config, error) {
	cfg := loadConfigIfPresent(cfgFile)
	if cfg == nil {
		return nil, fmt.Errorf("could not load the config file %q", cfgFile)
	}
	return cfg, nil
}

func tlsShowCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "show",
		Short: "Print the certificate fingerprint clients should trust",
		Long: `Print how the HTTPS listener is configured and, for the self-signed
certificate, the fingerprint a client compares before trusting it.

In self_signed mode the certificate is created here if it does not exist
yet, so the fingerprint can be read before the gateway is first started.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := tlsConfig()
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			mode := cfg.TLS.Mode
			if mode == "" {
				mode = tlscert.ModeSelfSigned
			}
			state := "off (set tls.enabled to true)"
			if cfg.TLS.Enabled {
				state = "on"
			}
			fmt.Fprintf(out, "TLS listener: %s\nPort:         %d\nMode:         %s\n", state, cfg.TLS.ListenPort(), mode)
			if mode == tlscert.ModeACME {
				fmt.Fprintf(out, "Domains:      %s\n", strings.Join(cfg.TLS.ACME.Domains, ", "))
				fmt.Fprintln(out, "Certificates are issued on first use and are trusted through their authority, so there is no fingerprint to pin.")
				return nil
			}
			opts, err := gateway.TLSCertOptions(cfg)
			if err != nil {
				return err
			}
			src, err := tlscert.New(opts)
			if err != nil {
				return err
			}
			fmt.Fprintf(out, "Certificate:  %s\nFingerprint:  %s\n", src.Summary, src.Fingerprint)
			return nil
		},
	}
}

func tlsRegenerateCmd() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "regenerate",
		Short: "Replace the self-signed certificate",
		Long: `Create a new self-signed certificate and key, replacing the current
ones. Use it after changing tls.hosts or if the key may have been exposed.

Every client that trusted the old certificate has to trust the new
fingerprint. Restart the gateway afterwards.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := tlsConfig()
			if err != nil {
				return err
			}
			if cfg.TLS.Mode != "" && cfg.TLS.Mode != tlscert.ModeSelfSigned {
				return fmt.Errorf("tls.mode is %q; only the self-signed certificate can be regenerated", cfg.TLS.Mode)
			}
			if !yes {
				return fmt.Errorf("this replaces the certificate every client has trusted; rerun with --yes to proceed")
			}
			opts, err := gateway.TLSCertOptions(cfg)
			if err != nil {
				return err
			}
			cert, err := tlscert.Regenerate(opts.Dir, opts.Hosts, time.Now())
			if err != nil {
				return err
			}
			info := tlscert.Describe(cert.Leaf)
			fmt.Fprintf(cmd.OutOrStdout(), "New certificate for %s\nFingerprint:  %s\nRestart the gateway, then trust the new fingerprint on each client.\n",
				strings.Join(info.Names, ", "), info.Fingerprint)
			return nil
		},
	}
	cmd.Flags().BoolVar(&yes, "yes", false, "Confirm replacing the certificate")
	return cmd
}
