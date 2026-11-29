package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
)

// defaultStatusPort is the fallback health-check port used when no --port
// flag is given and the config file cannot be read.
const defaultStatusPort = 18789

// statusPortSource identifies where the health-check port came from.
type statusPortSource int

const (
	statusPortFlag statusPortSource = iota
	statusPortSidecar
	statusPortConfig
	statusPortDefault
)

// resolveStatusPortSource returns the port for the /health check together
// with the source that produced it. verifiedPidfile is the pidfile path the
// caller confirmed names a live gateway ("" skips the sidecar tier).
// Precedence:
//  1. --port flag if explicitly set by the user
//  2. explicit --config: the user named a specific config file, so that
//     instance's port is deliberate and outranks the sidecar
//  3. <verifiedPidfile>.port sidecar written by that gateway (bd-j17v;
//     outranks a default-path config per bd-m696)
//  4. port from a config file found at the default path
//  5. defaultStatusPort
func resolveStatusPortSource(cmd *cobra.Command, verifiedPidfile string) (int, statusPortSource) {
	if cmd.Flags().Changed("port") {
		p, _ := cmd.Flags().GetInt("port")
		return p, statusPortFlag
	}
	// An explicit --config names a deliberately chosen instance; honor it
	// even over the sidecar of a verified process.
	if cmd.Flags().Changed("config") {
		if cfg := loadConfigIfPresent(cfgFile); cfg != nil && cfg.Port > 0 {
			return cfg.Port, statusPortConfig
		}
	}
	// bd-m696: the caller has verified a live gateway process via this
	// pidfile. Its own <pidfile>.port sidecar is authoritative — more so
	// than a config.json resolved from the default relative path, which
	// may describe another instance. This rescues `conduit status` from
	// CWDs holding a stale config.json whose port refuses connections.
	if verifiedPidfile != "" {
		if port, err := readPortSidecar(verifiedPidfile + portSidecarSuffix); err == nil {
			return port, statusPortSidecar
		}
	}
	// loadConfigIfPresent: config.Load would write a default config.json
	// into the working directory when --config does not exist.
	if cfg := loadConfigIfPresent(cfgFile); cfg != nil && cfg.Port > 0 {
		return cfg.Port, statusPortConfig
	}
	return defaultStatusPort, statusPortDefault
}

// resolveStatusPort returns the port for the /health check. Convenience
// wrapper that re-resolves the pidfile instead of taking the caller-
// verified path. Precedence mirrors resolveStatusPortSource:
//  1. --port flag if explicitly set by the user
//  2. explicit --config (specific instance, deliberate choice)
//  3. <pidfile>.port sidecar written by the running gateway (bd-j17v)
//  4. port from a config file found at the default path
//  5. defaultStatusPort
func resolveStatusPort(cmd *cobra.Command) int {
	port, _ := resolveStatusPortSource(cmd, findPidfile())
	return port
}

// isAncestorPID reports whether candidate is this process or one of its
// ancestors, walking parent PIDs via parentPID (/proc on Linux, sysctl on
// macOS). Guards against the footgun where the gateway (or one of its
// tool-subprocess descendants) invokes `conduit restart|stop` and ends up
// signalling its own parent tree, which kills every descendant including
// the signaller. On platforms without a parentPID lookup only the process
// itself matches.
func isAncestorPID(candidate int) bool {
	if candidate <= 1 {
		return false
	}
	pid := os.Getpid()
	for i := 0; i < 64 && pid > 1; i++ {
		if pid == candidate {
			return true
		}
		next := parentPID(pid)
		if next <= 0 || next == pid {
			return false
		}
		pid = next
	}
	return false
}

var restartCmd = &cobra.Command{
	Use:   "restart",
	Short: "Send restart signal to running Conduit process",
	Long:  "Sends SIGHUP to the running Conduit process, triggering a graceful drain and restart.",
	RunE: func(cmd *cobra.Command, args []string) error {
		pid, _, err := readGatewayPidfile()
		if err != nil {
			return err
		}
		if isAncestorPID(pid) {
			return fmt.Errorf("refusing to signal PID %d: target is an ancestor of this process (self-kill); use the in-process gateway_control tool or `systemctl restart conduit`", pid)
		}
		if err := syscall.Kill(pid, syscall.SIGHUP); err != nil {
			return fmt.Errorf("failed to send SIGHUP to PID %d: %w", pid, err)
		}
		fmt.Printf("Restart signal sent to PID %d\n", pid)
		return nil
	},
}

var stopCmd = &cobra.Command{
	Use:   "stop",
	Short: "Send stop signal to running Conduit process",
	Long:  "Sends SIGTERM to the running Conduit process, triggering a graceful shutdown.",
	RunE: func(cmd *cobra.Command, args []string) error {
		pid, _, err := readGatewayPidfile()
		if err != nil {
			return err
		}
		if isAncestorPID(pid) {
			return fmt.Errorf("refusing to signal PID %d: target is an ancestor of this process (self-kill); use `systemctl stop conduit`", pid)
		}
		if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
			return fmt.Errorf("failed to send SIGTERM to PID %d: %w", pid, err)
		}
		fmt.Printf("Stop signal sent to PID %d\n", pid)
		return nil
	},
}

var processStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "Check if Conduit is running",
	RunE: func(cmd *cobra.Command, args []string) error {
		pid, pidpath, err := readGatewayPidfile()
		if err != nil {
			fmt.Printf("Conduit is not running (%v)\n", err)
			os.Exit(1)
			return nil
		}
		if !processAlive(pid) {
			fmt.Printf("Conduit is not running (stale pidfile at %s, PID %d)\n", pidpath, pid)
			os.Exit(1)
			return nil
		}
		fmt.Printf("Conduit is running (PID %d, pidfile %s)\n", pid, pidpath)

		statusPort, portSource := resolveStatusPortSource(cmd, pidpath)
		client := &http.Client{Timeout: 2 * time.Second}
		resp, err := client.Get(fmt.Sprintf("http://localhost:%d/health", statusPort))
		if err != nil {
			fmt.Printf("  Health check failed: %v\n", err)
			return nil
		}
		defer resp.Body.Close()

		var health map[string]interface{}
		if err := json.NewDecoder(resp.Body).Decode(&health); err == nil {
			if s, ok := health["status"].(string); ok {
				fmt.Printf("  Status: %s\n", s)
			}
			if v, ok := health["version"].(string); ok && v != "" {
				fmt.Printf("  Version: %s\n", v)
			}
			if u, ok := health["uptime"].(string); ok && u != "" {
				fmt.Printf("  Uptime: %s\n", u)
			}
		}
		if portSource == statusPortSidecar {
			fmt.Printf("  (port from %s.port sidecar)\n", pidpath)
		}
		return nil
	},
}

func readPidfile(path string) (int, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, fmt.Errorf("cannot read pidfile %s: %w", path, err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return 0, fmt.Errorf("invalid PID in %s", path)
	}
	return pid, nil
}

func init() {
	processStatusCmd.Flags().Int("port", defaultStatusPort, "gateway port for health check (defaults to config.json port)")
	rootCmd.AddCommand(restartCmd)
	rootCmd.AddCommand(stopCmd)
	rootCmd.AddCommand(processStatusCmd)
}
