package main

import (
	"bufio"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"conduit/internal/gateway"
)

// fakeControl answers every connection on path with status and body, and
// records the operation asked for.
func fakeControl(t *testing.T, path string, status int, body string) <-chan string {
	t.Helper()
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	ops := make(chan string, 4)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			line, _ := bufio.NewReader(c).ReadBytes('\n')
			var req gateway.ControlRequest
			_ = json.Unmarshal(line, &req)
			ops <- req.Op
			out, _ := json.Marshal(gateway.ControlAnswer{Status: status, Body: json.RawMessage(body)})
			c.Write(append(out, '\n'))
			c.Close()
		}
	}()
	return ops
}

func shortDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("", "cc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

func TestRequestPluginsReloadUsesControlSocket(t *testing.T) {
	dir := shortDir(t)
	pid := filepath.Join(dir, "conduit.pid")
	if err := rootCmd.PersistentFlags().Set("pidfile", pid); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rootCmd.PersistentFlags().Set("pidfile", "") })
	t.Setenv("CONDUIT_TOKEN", "")
	ops := fakeControl(t, pid+gateway.ControlSocketSuffix, 200, `{"loaded":["acme","beta"],"added":["beta"],"tools":3}`)

	ans, err := requestPluginsReload(pluginsReloadCmd(), "")
	if err != nil {
		t.Fatal(err)
	}
	if op := <-ops; op != gateway.ControlOpPluginsReload {
		t.Fatalf("op %q", op)
	}
	if len(ans.Loaded) != 2 || ans.Tools != 3 || !strings.Contains(reloadSummary(ans), "Added: beta") {
		t.Fatalf("answer %+v", ans)
	}
}

func TestRequestPluginsReloadRefusal(t *testing.T) {
	dir := shortDir(t)
	pid := filepath.Join(dir, "conduit.pid")
	rootCmd.PersistentFlags().Set("pidfile", pid)
	t.Cleanup(func() { rootCmd.PersistentFlags().Set("pidfile", "") })
	fakeControl(t, pid+gateway.ControlSocketSuffix, 409, `{"error":"config not approved","code":"not_approved"}`)
	_, err := requestPluginsReload(pluginsReloadCmd(), "")
	if err == nil || !strings.Contains(err.Error(), "409 not_approved") {
		t.Fatalf("err %v", err)
	}
}

func TestRequestPluginsReloadNoGateway(t *testing.T) {
	dir := shortDir(t)
	rootCmd.PersistentFlags().Set("pidfile", filepath.Join(dir, "conduit.pid"))
	t.Cleanup(func() { rootCmd.PersistentFlags().Set("pidfile", "") })
	t.Setenv("CONDUIT_TOKEN", "")
	t.Setenv("HOME", dir) // no TUI token
	_, err := requestPluginsReload(pluginsReloadCmd(), "")
	if err == nil {
		t.Fatal("no error without a gateway")
	}
}

func TestFindControlSocketSkipsOpenDirectories(t *testing.T) {
	dir := shortDir(t)
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "conduit.pid.sock")
	fakeControl(t, p, 200, `{}`)
	if _, err := findControlSocket([]string{p}); err == nil {
		t.Fatal("socket in a world-writable directory used")
	}
}
