package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"time"

	"conduit/internal/backup"

	"github.com/spf13/cobra"
)

var backupCmd = &cobra.Command{
	Use:   "backup",
	Short: "Backup and restore gateway data",
	Long: `Create, restore, and inspect portable snapshots of a gateway: databases, config,
workspace, the data directory (token-signing key, OAuth tokens, TLS, media, ...)
and optional skills. Archives contain credentials unless created with --no-secrets.`,
}

// backup create flags
var (
	backupOutput     string
	backupSSHKeys    bool
	backupSkills     bool
	backupNoSecrets  bool
	backupLogs       bool
	backupPluginData bool
	backupJSONOutput bool
)

var backupCreateCmd = &cobra.Command{
	Use:   "create",
	Short: "Create a backup archive",
	Long: `Create a .tar.gz archive (mode 0600) with everything needed to restore a working
install: consistent snapshots of gateway.db and brain.db (safe while the gateway
runs), the config file and its approved snapshot, the workspace, and the data
directory except transient files (pidfile, logs), derived indexes (search.db,
vector index), SQLite sidecars and earlier backups. Credentials the config keeps
outside the data directory (OAuth store, mcp.token_file, tailnet.state_dir,
secrets_file, ssh key paths) are included too.

The archive CONTAINS CREDENTIALS: the token-signing key (without it every client
token stops working), OAuth tokens, TLS/SSH/tailnet private keys and .env. Store
it like a password, or use --no-secrets (then client tokens, OAuth and the TLS
pin do not survive a restore).`,
	RunE: func(cmd *cobra.Command, args []string) error {
		opts := backup.BackupOptions{
			ConfigPath:        cfgFile,
			OutputPath:        backupOutput,
			IncludeSSHKeys:    backupSSHKeys,
			IncludeSkills:     backupSkills,
			NoSecrets:         backupNoSecrets,
			IncludeLogs:       backupLogs,
			IncludePluginData: backupPluginData,
			Verbose:           verbose,
		}

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()

		result, err := backup.CreateBackup(ctx, opts)
		if err != nil {
			return fmt.Errorf("backup failed: %w", err)
		}

		if backupJSONOutput {
			return json.NewEncoder(os.Stdout).Encode(result)
		}

		fmt.Printf("Backup created: %s\n", result.ArchivePath)
		fmt.Printf("Files: %d\n", result.FileCount)
		fmt.Printf("Size: %s\n", formatSize(result.TotalSize))
		fmt.Printf("Components: %s\n", result.Components)
		if result.DataDir != "" {
			fmt.Printf("Data directory: %s\n", result.DataDir)
		}
		fmt.Printf("Duration: %v\n", result.Duration.Round(time.Millisecond))
		if len(result.Excluded) > 0 {
			fmt.Printf("Left out: %d paths (see `conduit backup list %s`)\n", len(result.Excluded), result.ArchivePath)
		}
		if result.ContainsSecrets {
			fmt.Printf("NOTE: this archive contains credentials (%d entries: token-signing key, OAuth tokens and/or private keys).\n", result.SecretPaths)
			fmt.Println("      It is mode 0600; keep it private and encrypt it before copying it off this host.")
		}

		for _, w := range result.Warnings {
			fmt.Printf("WARNING: %s\n", w)
		}
		if n := len(result.Warnings); n > 0 {
			fmt.Printf("Backup completed with %d warning(s): the files named above are not in the archive.\n", n)
		}

		return nil
	},
}

// backup restore flags
var (
	restoreDryRun      bool
	restoreForce       bool
	restoreSkipConfig  bool
	restoreSSHKeys     bool
	restoreConfigPath  string
	restoreDBPath      string
	restoreWSPath      string
	restoreDataDir     string
	restoreExternal    bool
	restoreMaxEntries  int
	restoreMaxTotal    int64
	restoreJSONOutput  bool
	restoreGatewayPort int
)

var backupRestoreCmd = &cobra.Command{
	Use:   "restore <backup-file>",
	Short: "Restore from a backup archive",
	Long: `Restore gateway data from a previously created backup archive.

The restore plan (every destination, every file and directory, modes, stale
SQLite files deleted) is printed before anything is written, also with --force;
--dry-run prints it and stops. External credentials and SSH authorized_keys
are restored only with --restore-external and --restore-ssh-keys.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		opts := backup.RestoreOptions{
			BackupPath:      args[0],
			DryRun:          restoreDryRun,
			Force:           restoreForce,
			SkipConfig:      restoreSkipConfig,
			RestoreSSHKeys:  restoreSSHKeys,
			ConfigPath:      restoreConfigPath,
			DatabasePath:    restoreDBPath,
			WorkspacePath:   restoreWSPath,
			DataDirPath:     restoreDataDir,
			RestoreExternal: restoreExternal,
			MaxEntries:      restoreMaxEntries,
			MaxTotalBytes:   restoreMaxTotal,
			PlanOutput:      os.Stdout,
			Verbose:         verbose,
			// conduit-31jg.9: refuse to restore under a running gateway.
			// conduit-31jg.73: --pidfile (global) / --gateway-port point
			// the check at a non-default gateway.
			// conduit-1qcg: same pidfile search as stop/status.
			PidfilePath: findPidfile(),
			GatewayAddr: restoreGatewayAddr(restoreGatewayPort, restoreConfigPath, cfgFile),
		}

		if restoreJSONOutput {
			opts.PlanOutput = os.Stderr // keep stdout for the JSON result
		}
		result, err := backup.RestoreBackup(opts)
		if err != nil {
			return fmt.Errorf("restore failed: %w", err)
		}

		if restoreJSONOutput {
			return json.NewEncoder(os.Stdout).Encode(result)
		}

		if !opts.DryRun {
			fmt.Printf("Restore complete.\n")
			fmt.Printf("Files restored: %d\n", result.FilesRestored)
			fmt.Printf("Files skipped: %d\n", result.FilesSkipped)
			fmt.Printf("Components: %s\n", result.Components)
		}

		for _, w := range result.Warnings {
			fmt.Printf("WARNING: %s\n", w)
		}

		return nil
	},
}

// backup list flags
var (
	listJSONOutput bool
	listVerbose    bool
)

var backupListCmd = &cobra.Command{
	Use:   "list <backup-file>",
	Short: "Inspect a backup archive",
	Long:  `Display the contents and metadata of a backup archive.`,
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		opts := backup.ListOptions{
			BackupPath: args[0],
			JSONOutput: listJSONOutput,
			Verbose:    listVerbose || verbose,
		}

		result, err := backup.ListBackup(opts)
		if err != nil {
			return fmt.Errorf("list failed: %w", err)
		}

		return backup.PrintListResult(result, opts)
	},
}

func init() {
	// Create subcommand flags
	backupCreateCmd.Flags().StringVarP(&backupOutput, "output", "o", "", "Output file path (default: conduit-backup-YYYYMMDD-HHMMSS.tar.gz)")
	backupCreateCmd.Flags().BoolVar(&backupSSHKeys, "include-ssh-keys", false,
		"Kept for compatibility: SSH keys are now included by default (conflicts with --no-secrets)")
	backupCreateCmd.Flags().BoolVar(&backupSkills, "include-skills", false, "Include custom skills directories")
	backupCreateCmd.Flags().BoolVar(&backupNoSecrets, "no-secrets", false,
		"Leave credential files out (auth/, auth.json, tls/, tailnet/, ssh keys, authorized_keys, .env, tui.json, and every "+
			"credential file the config names); gateway.db and brain.db (token hashes, pairings, conversations) and the config file stay in the archive")
	backupCreateCmd.Flags().BoolVar(&backupPluginData, "include-plugin-data", false, "Also archive all of <data_dir>/plugin-data (the private directories of plugins with private_data; an entry with backup is archived without this)")
	backupCreateCmd.Flags().BoolVar(&backupLogs, "include-logs", false, "Also archive <data_dir>/logs (policy decisions, LLM call log)")
	backupCreateCmd.Flags().BoolVar(&backupJSONOutput, "json", false, "Output results in JSON format")

	// Restore subcommand flags
	backupRestoreCmd.Flags().BoolVar(&restoreDryRun, "dry-run", false, "Preview restore without writing files")
	backupRestoreCmd.Flags().BoolVar(&restoreForce, "force", false, "Skip confirmation prompt (does not bypass the running-gateway check)")
	backupRestoreCmd.Flags().BoolVar(&restoreSkipConfig, "skip-config", false, "Don't restore config file")
	backupRestoreCmd.Flags().BoolVar(&restoreSSHKeys, "restore-ssh-keys", false,
		"Restore SSH keys the config placed outside the data directory and any authorized_keys file (restoring it grants SSH access)")
	backupRestoreCmd.Flags().BoolVar(&restoreExternal, "restore-external", false,
		"Restore credentials the config kept outside the data directory (OAuth store, mcp.token_file, tailnet.state_dir, secrets_file) to the absolute paths recorded in the archive")
	backupRestoreCmd.Flags().IntVar(&restoreMaxEntries, "max-entries", 0, "Refuse archives with more entries than this (default 1000000)")
	backupRestoreCmd.Flags().Int64Var(&restoreMaxTotal, "max-total-size", 0, "Refuse archives that would write more bytes than this (default 256 GiB)")
	backupRestoreCmd.Flags().StringVar(&restoreConfigPath, "config-path", "", "Override config destination path")
	backupRestoreCmd.Flags().StringVar(&restoreDBPath, "database-path", "", "Override database destination path")
	backupRestoreCmd.Flags().StringVar(&restoreWSPath, "workspace-path", "", "Override workspace destination path")
	backupRestoreCmd.Flags().StringVar(&restoreDataDir, "data-dir", "",
		"Restore the data directory here instead of its archived location (databases, config and workspace that were inside it move along)")
	backupRestoreCmd.Flags().BoolVar(&restoreJSONOutput, "json", false, "Output results in JSON format")
	backupRestoreCmd.Flags().IntVar(&restoreGatewayPort, "gateway-port", 0,
		"Port of the running-gateway check (default: \"port\" from --config-path, then --config, else 18789); "+
			"use the global --pidfile if the gateway writes a non-default pidfile")

	// List subcommand flags
	backupListCmd.Flags().BoolVar(&listJSONOutput, "json", false, "Output in JSON format")
	backupListCmd.Flags().BoolVar(&listVerbose, "verbose", false, "Show all files in archive")

	// Wire subcommands
	backupCmd.AddCommand(backupCreateCmd)
	backupCmd.AddCommand(backupRestoreCmd)
	backupCmd.AddCommand(backupListCmd)

	// Add to root
	rootCmd.AddCommand(backupCmd)
}

func formatSize(b int64) string {
	switch {
	case b >= 1024*1024*1024:
		return fmt.Sprintf("%.1f GB", float64(b)/(1024*1024*1024))
	case b >= 1024*1024:
		return fmt.Sprintf("%.1f MB", float64(b)/(1024*1024))
	case b >= 1024:
		return fmt.Sprintf("%.1f KB", float64(b)/1024)
	default:
		return fmt.Sprintf("%d B", b)
	}
}

// restoreGatewayAddr returns the loopback address probed by the restore
// liveness check (conduit-31jg.9). Port precedence (conduit-31jg.73):
//  1. --gateway-port (e.g. the gateway was started with --port);
//  2. "port" in the first readable config among configPaths (the
//     --config-path restore destination, i.e. the live config, then
//     --config);
//  3. the default 18789.
//
// The port is read straight from the JSON instead of config.Load, which
// fails (and used to silently fall back to 18789) on validation errors or
// unset ${ENV} credentials — common on a box being restored.
func restoreGatewayAddr(portOverride int, configPaths ...string) string {
	port := defaultStatusPort
	if portOverride > 0 {
		port = portOverride
	} else {
		for _, p := range configPaths {
			if cp, ok := configuredPort(p); ok {
				port = cp
				break
			}
		}
	}
	return fmt.Sprintf("127.0.0.1:%d", port)
}

// configuredPort reads the top-level "port" from a JSON config file.
func configuredPort(path string) (int, bool) {
	if path == "" {
		return 0, false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	var partial struct {
		Port int `json:"port"`
	}
	if err := json.Unmarshal(data, &partial); err != nil || partial.Port <= 0 || partial.Port > 65535 {
		return 0, false
	}
	return partial.Port, true
}
