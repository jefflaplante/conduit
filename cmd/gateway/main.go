package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"

	"conduit/internal/auth"
	telegram "conduit/internal/channels/telegram"
	"conduit/internal/config"
	"conduit/internal/datadir"
	"conduit/internal/gateway"
	"conduit/internal/redact"
	internalssh "conduit/internal/ssh"
	"conduit/internal/version"

	"github.com/spf13/cobra"
)

var (
	cfgFile string
	dbPath  string
	verbose bool
	port    int

	// tokenCLIConfig is shared with the `token` command tree.
	tokenCLIConfig = &auth.CLIConfig{}

	// pairingCLIConfig is shared with the `pairing` command tree
	// (conduit-31jg.48).
	pairingCLIConfig = &telegram.PairingCLIConfig{}
)

// rootCmd represents the base command when called without any subcommands
var rootCmd = &cobra.Command{
	Use:   "conduit",
	Short: "Conduit Gateway - WebSocket gateway with authentication",
	Long: `Conduit Gateway is a high-performance WebSocket gateway server
that provides secure authentication and message routing for Conduit clients.

The gateway can run as a server or be used as a CLI tool for token management.`,
	Version: version.Full(),
}

// serverCmd represents the server command
var serverCmd = &cobra.Command{
	Use:   "server",
	Short: "Start the Conduit Gateway server",
	Long: `Start the Conduit Gateway WebSocket server. This is the main server mode
that accepts client connections and handles message routing.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		return runServer()
	},
}

// versionCmd represents the version command
var versionCmd = &cobra.Command{
	Use:   "version",
	Short: "Show version information",
	RunE: func(cmd *cobra.Command, args []string) error {
		fmt.Printf("Conduit Gateway %s\n", version.Full())
		buildInfo := version.GetBuildInfo()

		if buildInfo.GitCommit != "unknown" {
			fmt.Printf("Git commit: %s\n", buildInfo.GitCommit)
		}
		if buildInfo.GitTag != "" {
			fmt.Printf("Git tag: %s\n", buildInfo.GitTag)
		}
		if buildInfo.GitDirty {
			fmt.Printf("Git status: dirty (uncommitted changes)\n")
		}
		if buildInfo.BuildDate != "unknown" {
			fmt.Printf("Build date: %s\n", buildInfo.BuildDate)
		}
		fmt.Printf("Go version: %s\n", buildInfo.GoVersion)

		return nil
	},
}

func init() {
	cobra.OnInitialize(initConfig)

	// Global flags
	rootCmd.PersistentFlags().StringVar(&cfgFile, "config", defaultConfigPath(), "config file path (default: $"+configEnvVar+" when set)")
	// conduit-31jg.48: the default is the server's database.path from --config
	// (NOT derived from the config file name). An explicit --database is
	// honoured by the server and by the token/pairing CLIs.
	rootCmd.PersistentFlags().StringVar(&dbPath, "database", "", "database file path (default: database.path from --config)")
	rootCmd.PersistentFlags().BoolVarP(&verbose, "verbose", "v", false, "enable verbose logging")
	rootCmd.PersistentFlags().String("pidfile", "",
		"path to PID file (default: $RUNTIME_DIRECTORY/conduit.pid, else {data_dir}/conduit.pid; "+
			"CLI commands also search /run/conduit and /tmp)")

	// Server command flags
	serverCmd.Flags().IntVarP(&port, "port", "p", 18789, "WebSocket server port")

	// Add server command
	rootCmd.AddCommand(serverCmd)

	// Add version command
	rootCmd.AddCommand(versionCmd)

	// Add token management commands (populated in PersistentPreRunE).
	tokenCmd := auth.TokenRootCmd(tokenCLIConfig)
	tokenCmd.AddCommand(newOwnerPruneCmd("tokens_prune", "Delete tokens revoked or expired more than 90 days ago",
		"Delete client tokens that were revoked (last used, else created) or expired more than 90 days ago (housekeeping task tokens_prune)."))
	rootCmd.AddCommand(tokenCmd)

	// Add pairing management commands
	rootCmd.AddCommand(PairingRootCmd(pairingCLIConfig)) // populated in PersistentPreRunE

	// Add tools discovery commands
	rootCmd.AddCommand(ToolsRootCmd())

	// Add TUI command
	rootCmd.AddCommand(tuiCmd)

	// Add OAuth auth commands
	rootCmd.AddCommand(AuthRootCmd())

	// Add SSH commands
	rootCmd.AddCommand(sshCmd)
	rootCmd.AddCommand(sshKeysCmd)
	rootCmd.AddCommand(BrainRootCmd())
	rootCmd.AddCommand(CronRootCmd())   // conduit-31jg.60
	rootCmd.AddCommand(PolicyRootCmd()) // conduit-25lt.2
	rootCmd.AddCommand(ConfigRootCmd())
	rootCmd.AddCommand(SettingsRootCmd()) // runtime settings in gateway.db
	rootCmd.AddCommand(TLSRootCmd())
	rootCmd.AddCommand(MemberRootCmd()) // multi-user phase 1
	rootCmd.AddCommand(ThreadRootCmd()) // thread sync (docs/rich-client.md, "Threads")
	rootCmd.AddCommand(TopRootCmd())    // live monitor (docs/top.md)
	rootCmd.AddCommand(PushRootCmd())   // Apple push notifications (docs/push.md)
	rootCmd.AddCommand(HouseRootCmd())  // the owner's house plans
	rootCmd.AddCommand(HomeRootCmd())   // home rules (docs/rich-client.md, "Tile sizes, page layouts and rules")
	rootCmd.AddCommand(CamerasRootCmd())

	// If no command is specified, default to server
	rootCmd.RunE = func(cmd *cobra.Command, args []string) error {
		return serverCmd.RunE(cmd, args)
	}
}

func initConfig() {
	// Load .env files early so CLI commands get env vars
	dd, err := datadir.New("")
	if err == nil {
		_ = datadir.LoadEnv(dd.Root())
	}

	if verbose {
		log.SetFlags(log.LstdFlags | log.Lshortfile)
		log.Println("Verbose logging enabled")
	}
}

// configEnvVar names the config file when --config is not given. The
// container image sets it to its config path, so `docker exec` / `kubectl
// exec` CLI commands (token, maintenance, backup, config accept) use the
// gateway's config instead of creating a default config.json in /data.
const configEnvVar = "CONDUIT_CONFIG"

// defaultConfigPath is the --config default: $CONDUIT_CONFIG, else
// config.json in the working directory.
func defaultConfigPath() string {
	if p := os.Getenv(configEnvVar); p != "" {
		return p
	}
	return "config.json"
}

func isContainer() bool {
	if _, err := os.Stat("/.dockerenv"); err == nil {
		return true
	}
	return os.Getenv("KUBERNETES_SERVICE_HOST") != ""
}

// isUnderSystemd reports whether the current process was launched by systemd.
// systemd sets INVOCATION_ID on every unit invocation; it is the canonical
// signal per systemd.exec(5). Falling back to PPID==1 catches the (rare) case
// where the variable was stripped but the parent is still PID 1.
func isUnderSystemd() bool {
	if os.Getenv("INVOCATION_ID") != "" {
		return true
	}
	return os.Getppid() == 1
}

func reExec() {
	exe, err := os.Executable()
	if err != nil {
		log.Fatalf("Failed to resolve executable path: %v", err)
	}
	log.Printf("Re-executing %s", exe)
	if err := syscall.Exec(exe, os.Args, os.Environ()); err != nil {
		log.Fatalf("Failed to re-exec: %v", err)
	}
}

func runServer() error {
	// Initialize data directory and load .env files before config
	// so environment variables are available for ${ENV_VAR} expansion.
	dd, err := datadir.New("")
	if err != nil {
		log.Printf("WARNING: Could not resolve data directory: %v", err)
	} else {
		if err := dd.EnsureDirs(); err != nil {
			log.Printf("WARNING: Could not create data directories: %v", err)
		}

		if err := datadir.LoadEnv(dd.Root()); err != nil {
			log.Printf("WARNING: Failed to load .env files: %v", err)
		}
	}

	// Load and validate configuration. Validation errors are printed directly
	// to stderr and exit 1 so the operator sees an actionable message without
	// cobra wrapping it in an extra "Error: ..." prefix.
	cfg, err := config.Load(cfgFile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
		os.Exit(1)
	}

	// The config must be the one the owner last approved (update_config or
	// `conduit config accept`); anything else refuses to start.
	if err := verifyApprovedConfig(cfgFile, cfg); err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
		os.Exit(1)
	}

	// Runtime settings kept in gateway.db overlay the file: for a
	// registered runtime key the database wins (internal/settings).
	dbOverride := ""
	if rootCmd.PersistentFlags().Changed("database") && dbPath != "" {
		dbOverride = dbPath
	}
	cfg = overlayRuntimeSettings(cfgFile, cfg, dbOverride)

	// Wire data_dir into SSH key resolution
	internalssh.DataDirConfig = cfg.DataDir

	// Override port if specified
	if port != 18789 {
		cfg.Port = port
	}

	// conduit-31jg.48: honour an explicit global --database (previously
	// ignored by the server even though the help text advertised it). Derived
	// paths (brain/vector/search DBs) follow it.
	if rootCmd.PersistentFlags().Changed("database") && dbPath != "" {
		cfg.Database.Path = dbPath
	}

	// Create gateway instance
	gw, err := gateway.New(cfg)
	if err != nil {
		return fmt.Errorf("failed to create gateway: %w", err)
	}
	// conduit-rmho: the Gateway tool's update_config edits this file.
	gw.SetConfigPath(cfgFile)

	// Write pidfile (conduit-1qcg: $RUNTIME_DIRECTORY or {data_dir}, not /tmp,
	// so CLI stop/status/restore can see it despite PrivateTmp=true).
	pidPath := serverPidfilePath(cfg)
	if err := writePidfile(pidPath); err != nil {
		log.Printf("Warning: failed to write pidfile %s: %v", pidPath, err)
	} else {
		// bd-j17v: publish the health-check port next to the pidfile so
		// `conduit status` can find the gateway's real port regardless of
		// which directory the CLI runs from.
		if err := writePortSidecar(pidPath, cfg.Port); err != nil {
			log.Printf("Warning: failed to write port sidecar %s: %v", pidPath+portSidecarSuffix, err)
		}
		defer os.Remove(pidPath)
		defer os.Remove(pidPath + portSidecarSuffix)
		// The control socket beside it: `conduit plugins reload` with no
		// token for this user (internal/gateway/control_socket.go).
		gw.SetControlSocket(pidPath + gateway.ControlSocketSuffix)
		log.Printf("PID %d written to %s (port sidecar %s)", os.Getpid(), pidPath, pidPath+portSidecarSuffix)
	}

	// Setup graceful shutdown
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var gatewayReady atomic.Bool

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sigCh)

	// conduit-31jg.27: SIGTERM/SIGINT go through ShutdownManager's drain
	// (bounded, under systemd's TimeoutStopSec) instead of cancelling
	// immediately; a second one forces exit. See signals.go.
	sm := gw.ShutdownManager()
	sigCtl := newSignalController(sm, cancel, &gatewayReady)
	go func() {
		for sig := range sigCh {
			sigCtl.handle(sig)
		}
	}()

	// Start the gateway
	log.Printf("Starting Conduit Gateway on port %d", cfg.Port)
	gatewayReady.Store(true)
	if err := gw.Start(ctx); err != nil {
		return fmt.Errorf("gateway failed: %w", err)
	}

	// If a drain was in progress, let the shutdown sequence finish (it may
	// re-exec on SIGHUP) before main returns and the process exits.
	if sm.State() != gateway.StateRunning {
		select {
		case <-sm.Done():
		case <-time.After(5 * time.Second):
			log.Println("Timed out waiting for shutdown sequence to finish")
		}
	}

	log.Println("Gateway stopped gracefully")
	return nil
}

func main() {
	// conduit-31jg.83: every std-logger line (and slog's default handler,
	// which writes through it) is scrubbed of Telegram bot tokens and any
	// secret registered with redact.RegisterSecret. This is the backstop for
	// third-party code that log.Printf's raw errors containing request URLs.
	log.SetOutput(redact.NewWriter(os.Stderr))

	// Update CLI config with actual values after flags are parsed
	rootCmd.PersistentPreRunE = func(cmd *cobra.Command, args []string) error {
		// conduit-31jg.3: token commands load the server's config (--config)
		// and use its database.path + token secret via auth.ResolveTokenStore.
		// Only an explicit --database overrides the path; the filename-derived
		// auto-detection below does not match what the server opens.
		tokenCLIConfig.ConfigPath = cfgFile
		tokenCLIConfig.Verbose = verbose
		if rootCmd.PersistentFlags().Changed("database") {
			tokenCLIConfig.DatabasePath = dbPath
		}

		// conduit-31jg.48: pairing commands resolve the database the same way
		// (config's database.path unless --database is given) instead of the
		// old filename-derived path passed via CONDUIT_DB_PATH.
		pairingCLIConfig.ConfigPath = cfgFile
		pairingCLIConfig.Verbose = verbose
		pairingCLIConfig.CheckMember = checkActiveMember
		if rootCmd.PersistentFlags().Changed("database") {
			pairingCLIConfig.DatabasePath = dbPath
		}
		return nil
	}

	if err := rootCmd.Execute(); err != nil {
		// exitError carries an explicit status (eval regression check: 2 for
		// usage/setup failure, 1 for detected regression); everything else is
		// a plain error and exits 1.
		code := 1
		if xe, ok := err.(exitError); ok {
			code = xe.code
			if xe.err == nil {
				// A regression detection result, not a failure: report
				// without the "Error:" framing. The count is the number of
				// issues in the report, which is not the exit code.
				fmt.Fprintf(os.Stderr, "eval regression check: %d regression(s) detected\n", xe.count)
				os.Exit(code)
			}
		}
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(code)
	}
}
