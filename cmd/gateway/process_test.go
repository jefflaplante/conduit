package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"conduit/internal/config"
	"conduit/internal/datadir"

	"github.com/spf13/cobra"
)

func TestIsUnderSystemd(t *testing.T) {
	orig, had := os.LookupEnv("INVOCATION_ID")
	t.Cleanup(func() {
		if had {
			os.Setenv("INVOCATION_ID", orig)
		} else {
			os.Unsetenv("INVOCATION_ID")
		}
	})

	tests := []struct {
		name         string
		invocationID string
		unsetVar     bool
		// ppidIs1 can't be reliably faked in-test, so we only assert
		// the INVOCATION_ID branch deterministically.
		wantWhenPPIDNot1 bool
	}{
		{name: "set", invocationID: "abc123", wantWhenPPIDNot1: true},
		{name: "empty", invocationID: "", unsetVar: false, wantWhenPPIDNot1: false},
		{name: "unset", unsetVar: true, wantWhenPPIDNot1: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.unsetVar {
				os.Unsetenv("INVOCATION_ID")
			} else {
				os.Setenv("INVOCATION_ID", tt.invocationID)
			}

			got := isUnderSystemd()
			// If PPID happens to be 1 (unlikely in tests), isUnderSystemd
			// will return true regardless. Only assert the negative case
			// when PPID != 1.
			if os.Getppid() != 1 {
				if got != tt.wantWhenPPIDNot1 {
					t.Errorf("isUnderSystemd() = %v, want %v (INVOCATION_ID=%q, PPID=%d)",
						got, tt.wantWhenPPIDNot1, os.Getenv("INVOCATION_ID"), os.Getppid())
				}
			}
		})
	}
}

func TestIsAncestorPID(t *testing.T) {
	// Our own PID is trivially an ancestor of ourselves.
	if !isAncestorPID(os.Getpid()) {
		t.Errorf("isAncestorPID(self) = false, want true")
	}

	// Our parent is an ancestor.
	if ppid := os.Getppid(); ppid > 1 {
		if !isAncestorPID(ppid) {
			t.Errorf("isAncestorPID(parent=%d) = false, want true", ppid)
		}
	}

	// A PID that cannot be an ancestor (0, 1 when we're not init, and a
	// clearly-out-of-tree PID) must return false.
	if isAncestorPID(0) {
		t.Errorf("isAncestorPID(0) = true, want false")
	}

	// PID 1 is an ancestor only when we're a direct/indirect child of init;
	// that's unusual in the `go test` runner (which is itself launched by
	// the shell/test harness), so don't assert either way.

	// A very large PID that almost certainly doesn't exist should return false.
	if isAncestorPID(1<<22 - 1) {
		t.Errorf("isAncestorPID(huge) = true, want false")
	}
}

// writeTestConfig writes a config file with the given port, using Default()
// so it passes Load-time validation.
func writeTestConfig(t *testing.T, port int) string {
	t.Helper()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	cfg := config.Default()
	cfg.Port = port
	cfg.Database.Path = filepath.Join(dir, "test.db")
	if err := cfg.Save(cfgPath); err != nil {
		t.Fatal(err)
	}
	return cfgPath
}

func TestResolveStatusPort(t *testing.T) {
	origCfgFile := cfgFile
	t.Cleanup(func() { cfgFile = origCfgFile })
	// The sidecar fallback reads {data_dir}/conduit.pid.port; the machine
	// running the tests may have a live gateway's sidecar in ~/.conduit.
	// Point the data dir at a temp dir so the fallback stays testable.
	t.Setenv("RUNTIME_DIRECTORY", "")
	t.Setenv(datadir.EnvVar, t.TempDir())

	newCmd := func() *cobra.Command {
		c := &cobra.Command{}
		c.Flags().Int("port", defaultStatusPort, "")
		return c
	}

	t.Run("explicit flag wins when config empty", func(t *testing.T) {
		cfgFile = ""
		cmd := newCmd()
		if err := cmd.Flags().Set("port", "12345"); err != nil {
			t.Fatal(err)
		}
		if got := resolveStatusPort(cmd); got != 12345 {
			t.Errorf("resolveStatusPort() = %d, want 12345", got)
		}
	})

	t.Run("reads port from config when flag unset", func(t *testing.T) {
		cfgFile = writeTestConfig(t, 19999)
		cmd := newCmd()
		if got := resolveStatusPort(cmd); got != 19999 {
			t.Errorf("resolveStatusPort() = %d, want 19999 (from config)", got)
		}
	})

	t.Run("falls back to default when config unloadable", func(t *testing.T) {
		dir := t.TempDir()
		bad := filepath.Join(dir, "bad.json")
		if err := os.WriteFile(bad, []byte("{not json"), 0o644); err != nil {
			t.Fatal(err)
		}
		cfgFile = bad
		cmd := newCmd()
		if got := resolveStatusPort(cmd); got != defaultStatusPort {
			t.Errorf("resolveStatusPort() = %d, want %d", got, defaultStatusPort)
		}
	})

	t.Run("missing config: default port, no file written", func(t *testing.T) {
		cfgFile = filepath.Join(t.TempDir(), "config.json")
		cmd := newCmd()
		if got := resolveStatusPort(cmd); got != defaultStatusPort {
			t.Errorf("resolveStatusPort() = %d, want %d", got, defaultStatusPort)
		}
		if _, err := os.Stat(cfgFile); err == nil {
			t.Error("status wrote a default config file")
		}
	})

	t.Run("explicit flag overrides config", func(t *testing.T) {
		cfgFile = writeTestConfig(t, 19999)
		cmd := newCmd()
		if err := cmd.Flags().Set("port", "9999"); err != nil {
			t.Fatal(err)
		}
		if got := resolveStatusPort(cmd); got != 9999 {
			t.Errorf("resolveStatusPort() = %d, want 9999 (flag over config)", got)
		}
	})
}

// TestResolveStatusPortSidecarFallback covers the bd-j17v tier: when no
// --port flag is set and config.json is unreachable from the CWD,
// resolveStatusPort reads the <pidfile>.port sidecar published by the
// running gateway instead of probing the compile-time default.
func TestResolveStatusPortSidecarFallback(t *testing.T) {
	withPidfileLocations(t)
	t.Setenv("RUNTIME_DIRECTORY", "")
	t.Setenv(datadir.EnvVar, t.TempDir())
	origCfg := cfgFile
	cfgFile = ""
	t.Cleanup(func() { cfgFile = origCfg })

	run, _ := withPidfileLocations(t) //nolint:dogsled // legacy path unused
	pf := run
	if err := writePortSidecar(pf, 24890); err != nil {
		t.Fatal(err)
	}

	cmd := &cobra.Command{}
	cmd.Flags().Int("port", defaultStatusPort, "")
	if got := resolveStatusPort(cmd); got != 24890 {
		t.Errorf("resolveStatusPort() = %d, want 24890 (from sidecar)", got)
	}

	// Precedence: a loadable config still beats the sidecar.
	cfgFile = writeTestConfig(t, 17777)
	if got := resolveStatusPort(cmd); got != 17777 {
		t.Errorf("resolveStatusPort() = %d, want 17777 (config beats sidecar)", got)
	}
	cfgFile = ""

	// Garbage sidecar must not poison resolution: falls through to default.
	if err := os.WriteFile(pf+".port", []byte("bogus"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := resolveStatusPort(cmd); got != defaultStatusPort {
		t.Errorf("resolveStatusPort() = %d, want default %d (bad sidecar)", got, defaultStatusPort)
	}
}

// runStatusAgainst runs processStatusCmd's RunE with stdout captured, after
// installing --port flag state on a fresh command (port < 0 leaves the flag
// unchanged, i.e. unset). RunE calls os.Exit on the not-running paths, so
// only the health-probe paths may reach it; those return normally.
func runStatusAgainst(t *testing.T, port int) string {
	t.Helper()
	cmd := &cobra.Command{}
	cmd.Flags().Int("port", defaultStatusPort, "gateway port for health check")
	if port >= 0 {
		if err := cmd.Flags().Set("port", strconv.Itoa(port)); err != nil {
			t.Fatal(err)
		}
	}

	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	done := make(chan string, 1)
	go func() {
		var buf bytes.Buffer
		_, _ = io.Copy(&buf, r)
		done <- buf.String()
	}()

	runErr := processStatusCmd.RunE(cmd, nil)

	w.Close()
	os.Stdout = old
	out := <-done
	if runErr != nil {
		t.Fatalf("status RunE returned error: %v (output: %q)", runErr, out)
	}
	return out
}

// statusPortEnv pins pidfile + sidecar location and the --config flag into a
// temp sandbox so a test's CLI-level status check cannot see the host's real
// pidfile, sidecar, or config.
func statusPortEnv(t *testing.T) string {
	t.Helper()
	t.Setenv("RUNTIME_DIRECTORY", "")
	t.Setenv(datadir.EnvVar, t.TempDir())
	origCfg := cfgFile
	cfgFile = ""
	t.Cleanup(func() { cfgFile = origCfg })
	run, _ := withPidfileLocations(t)
	writePID(t, run, os.Getpid())
	return run
}

// deadPorts grabs count ports with no listener, so the probe sees dial
// failures instead of an unrelated live service.
func deadPorts(t *testing.T, count int) []int {
	t.Helper()
	var out []int
	for len(out) < count {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := l.Addr().(*net.TCPAddr).Port
		if err := l.Close(); err != nil {
			t.Fatal(err)
		}
		out = append(out, port)
	}
	return out
}

// liveHealthServer serves a gateway-shaped /health JSON on an ephemeral port
// and returns the port to probe.
func liveHealthServer(t *testing.T, status string) int {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"status": status, "version": "test", "uptime": "1s"})
	}))
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	p, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// TestStatusProbePortFallback covers bd-fhld: a stale config.json in the CWD
// must not produce a false "Health check failed" while the gateway is healthy
// on the port its sidecar advertises.
func TestStatusProbePortFallback(t *testing.T) {
	run := statusPortEnv(t)

	t.Run("config port dead, sidecar port live: healthy", func(t *testing.T) {
		dead := deadPorts(t, 2)[0]
		live := liveHealthServer(t, "healthy")
		cfgFile = writeTestConfig(t, dead)
		if err := writePortSidecar(run, live); err != nil {
			t.Fatal(err)
		}
		out := runStatusAgainst(t, -1)
		if !strings.Contains(out, "Status: healthy") {
			t.Errorf("status output %q, want healthy status (config %d dead, sidecar %d live)", out, dead, live)
		}
		if strings.Contains(out, "Health check failed") {
			t.Errorf("status output %q, want no health failure line", out)
		}
	})

	t.Run("all candidates dead: failure lists every tried port", func(t *testing.T) {
		ports := deadPorts(t, 3)
		cfgFile = writeTestConfig(t, ports[0])
		if err := writePortSidecar(run, ports[1]); err != nil {
			t.Fatal(err)
		}
		out := runStatusAgainst(t, -1)
		if !strings.Contains(out, "Health check failed") {
			t.Fatalf("status output %q, want health failure", out)
		}
		for i, p := range ports[:2] { // config and sidecar ports must appear
			if !strings.Contains(out, strconv.Itoa(p)) {
				t.Errorf("output %q missing tried port %d (candidate %d)", out, p, i)
			}
		}
	})

	t.Run("explicit --port is authoritative: no fallback", func(t *testing.T) {
		dead := deadPorts(t, 1)[0]
		live := liveHealthServer(t, "healthy")
		cfgFile = writeTestConfig(t, dead)
		if err := writePortSidecar(run, live); err != nil {
			t.Fatal(err)
		}
		out := runStatusAgainst(t, dead)
		if !strings.Contains(out, "Health check failed") {
			t.Errorf("status output %q, want health failure for explicit port %d", out, dead)
		}
		if strings.Contains(out, strconv.Itoa(live)) {
			t.Errorf("output %q mentions sidecar port %d; explicit --port must not fall back", out, live)
		}
	})

	// bd-j17v must keep working: no config, sidecar points at the real port.
	t.Run("no config, sidecar live: healthy (bd-j17v intact)", func(t *testing.T) {
		live := liveHealthServer(t, "healthy")
		cfgFile = ""
		if err := writePortSidecar(run, live); err != nil {
			t.Fatal(err)
		}
		out := runStatusAgainst(t, -1)
		if !strings.Contains(out, "Status: healthy") {
			t.Errorf("status output %q, want healthy via sidecar", out)
		}
	})

	t.Run("fallback order: sidecar before default", func(t *testing.T) {
		cfgFile = writeTestConfig(t, deadPorts(t, 1)[0])
		live := liveHealthServer(t, "healthy")
		if err := writePortSidecar(run, live); err != nil {
			t.Fatal(err)
		}
		out := runStatusAgainst(t, -1)
		if !strings.Contains(out, "Status: healthy") {
			t.Errorf("status output %q, want healthy via sidecar before default", out)
		}
	})
}

// TestStatusProbePortListFormat pins the honest-failure message shape.
func TestStatusProbePortListFormat(t *testing.T) {
	err := fmt.Errorf("Get \"http://localhost:28001/health\": dial tcp 127.0.0.1:28001: connect: connection refused")
	if got := probeFailureMessage(err, []int{28001, 28002}); !strings.Contains(got, "tried ports 28001, 28002") {
		t.Errorf("probeFailureMessage = %q, want it to name tried ports", got)
	}
	if got := probeFailureMessage(err, []int{28001}); strings.Contains(got, "tried ports") {
		t.Errorf("probeFailureMessage = %q, want no port list for a single candidate", got)
	}
}

// TestStatusProbeDialErrorClassification pins which probe failures allow
// falling through to the next candidate.
func TestStatusProbeDialErrorClassification(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		wantFall bool
	}{
		{"nil error is not a dial failure", nil, false},
		{"connection refused falls back", fmt.Errorf(`Get "http://localhost:18789/health": dial tcp 127.0.0.1:18789: connect: connection refused`), true},
		{"timeout falls back", fmt.Errorf(`Get "http://localhost:18789/health": context deadline exceeded (Client.Timeout exceeded while awaiting headers)`), true},
		{"wrapped refused falls back", fmt.Errorf("health probe: %w", fmt.Errorf("dial tcp: connection refused")), true},
		{"http error status does not fall back", fmt.Errorf("health endpoint returned status 503"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isDialFailure(tt.err); got != tt.wantFall {
				t.Errorf("isDialFailure(%v) = %v, want %v", tt.err, got, tt.wantFall)
			}
		})
	}
}
