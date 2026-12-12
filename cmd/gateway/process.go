package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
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

// resolveStatusPort returns the first candidate status port. See
// statusPortCandidates for the precedence; the probe path iterates all of
// them (bd-fhld).
func resolveStatusPort(cmd *cobra.Command) int {
	cands := statusPortCandidates(cmd)
	if len(cands) == 0 {
		return defaultStatusPort
	}
	return cands[0]
}

// statusPortCandidates lists the ports the status health probe may try, in
// preference order and without duplicates:
//  1. --port flag if explicitly set by the user (authoritative: the only
//     candidate, no silent fallback to other ports)
//  2. port from the loaded config file (--config / cfgFile)
//  3. <pidfile>.port sidecar written by the running gateway (bd-j17v: lets
//     `conduit status` from any CWD find the gateway's real port when the
//     config file is not reachable from the current directory)
//  4. defaultStatusPort
func statusPortCandidates(cmd *cobra.Command) []int {
	if cmd != nil && cmd.Flags().Changed("port") {
		p, _ := cmd.Flags().GetInt("port")
		return []int{p}
	}
	// loadConfigIfPresent: config.Load would write a default config.json
	// into the working directory when --config does not exist.
	var out []int
	seen := map[int]bool{}
	add := func(p int) {
		if p <= 0 || seen[p] {
			return
		}
		seen[p] = true
		out = append(out, p)
	}
	if cfg := loadConfigIfPresent(cfgFile); cfg != nil {
		add(cfg.Port)
	}
	// bd-j17v: the <pidfile>.port sidecar published by the running gateway.
	// This rescues `conduit status` from a CWD where the relative config.json
	// default cannot be resolved to the gateway's actual config (e.g. run
	// from $HOME). bd-fhld: a stale config.json in the CWD must not hide
	// this candidate from the probe.
	if pidPath := findPidfile(); pidPath != "" {
		if port, err := readPortSidecar(pidPath + portSidecarSuffix); err == nil {
			add(port)
		}
	}
	add(defaultStatusPort)
	return out
}

// isDialFailure reports whether err is a transport-level failure (connection
// refused, timeout, unreachable) — the cases where probing the next port
// candidate can still succeed. An HTTP error status (e.g. 503 degraded) is a
// real answer from a real gateway and must not trigger fallback.
func isDialFailure(err error) bool {
	if err == nil {
		return false
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return true
	}
	var sysErr *os.SyscallError
	if errors.As(err, &sysErr) {
		return true
	}
	if errors.Is(err, syscall.ECONNREFUSED) {
		return true
	}
	// A wrapped net/url error carries the dial error as its Err; the string
	// fallbacks catch the http.Client Timeout wrapper and obfuscated forms.
	msg := err.Error()
	return strings.Contains(msg, "connection refused") ||
		strings.Contains(msg, "context deadline exceeded") ||
		strings.Contains(msg, "Client.Timeout exceeded")
}

// probeFailureMessage renders the health-check failure honestly: when more
// than one port was tried, name them all (bd-fhld) so the report cannot
// blame a single port for a multi-port probe.
func probeFailureMessage(err error, tried []int) string {
	if len(tried) > 1 {
		ports := make([]string, len(tried))
		for i, p := range tried {
			ports[i] = strconv.Itoa(p)
		}
		return fmt.Sprintf("  Health check failed (tried ports %s): %v", strings.Join(ports, ", "), err)
	}
	return fmt.Sprintf("  Health check failed: %v", err)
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

// probeStatusPorts health-checks /health on each candidate port in order
// (bd-fhld). The first port whose /health answers (any HTTP status — a 503
// from a draining gateway is a real answer, reported as-is) wins; a
// transport-level dial failure on one candidate falls through to the rest,
// so a stale config.json port cannot mask a healthy gateway on its sidecar
// port. Returns the winning port (0 if every probe failed), its decoded
// health body, the last probe error, and every port that was tried.
func probeStatusPorts(cmd *cobra.Command) (port int, health map[string]interface{}, lastErr error, tried []int) {
	cands := statusPortCandidates(cmd)
	client := &http.Client{Timeout: 2 * time.Second}
	for _, p := range cands {
		tried = append(tried, p)
		resp, err := client.Get(fmt.Sprintf("http://localhost:%d/health", p))
		if err != nil {
			lastErr = err
			if isDialFailure(err) {
				continue // transport failure: the next candidate may answer
			}
			return 0, nil, err, tried // unexpected client error: do not spin through ports
		}
		var h map[string]interface{}
		decodeErr := json.NewDecoder(resp.Body).Decode(&h)
		resp.Body.Close()
		if decodeErr != nil {
			lastErr = fmt.Errorf("health endpoint on port %d returned invalid JSON: %w", p, decodeErr)
			continue
		}
		return p, h, nil, tried
	}
	return 0, nil, lastErr, tried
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

		statusPort, health, lastErr, tried := probeStatusPorts(cmd)
		if statusPort == 0 {
			fmt.Println(probeFailureMessage(lastErr, tried))
			return nil
		}
		if s, ok := health["status"].(string); ok {
			fmt.Printf("  Status: %s\n", s)
		}
		if v, ok := health["version"].(string); ok && v != "" {
			fmt.Printf("  Version: %s\n", v)
		}
		if u, ok := health["uptime"].(string); ok && u != "" {
			fmt.Printf("  Uptime: %s\n", u)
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
