package plugins

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"conduit/internal/activity"
	"conduit/internal/config"
	"conduit/internal/procutil"
	"conduit/internal/redact"
)

// passEnv are the gateway's variables a plugin inherits. Everything else
// (API keys, tokens) stays in the gateway.
var passEnv = []string{"PATH", "HOME", "USER", "LOGNAME", "LANG", "LC_ALL", "TZ", "TMPDIR"}

// Error is a protocol failure: the plugin could not be run, timed out,
// exited non-zero or printed something that is not the protocol.
type Error struct {
	Plugin string
	Verb   string
	Msg    string
	// Stderr is the end of what the plugin wrote to stderr, scrubbed.
	Stderr string
	// tooLarge and timedOut say which bound a run broke, for the callers
	// that answer with a code (peers.go).
	tooLarge, timedOut bool
}

func (e *Error) Error() string {
	s := fmt.Sprintf("plugin %s %s: %s", e.Plugin, e.Verb, e.Msg)
	if e.Stderr != "" {
		s += ": " + e.Stderr
	}
	return s
}

// TimedOut reports whether err is a plugin run that was stopped because it
// took longer than its entry's timeout_seconds.
func TimedOut(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.timedOut
}

// runner runs one plugin's executable.
type runner struct {
	entry config.PluginEntry
	// dataDir is the plugin's private directory ("" = none), passed to it
	// as CONDUIT_PLUGIN_DATA.
	dataDir string
	// member is whose instance this is ("" = the owner's), and tmpDir its
	// TMPDIR. A member's instance gets a smaller environment (memberEnv).
	member, tmpDir string
}

// EnvDataDir names the private directory of a plugin whose entry sets
// private_data.
const EnvDataDir = "CONDUIT_PLUGIN_DATA"

// EnvMember names the household member a plugin's instance belongs to. It
// is set for a member's own instance only, never for the owner's.
const EnvMember = "CONDUIT_PLUGIN_MEMBER"

// memberPassEnv are the gateway's variables a member's own instance
// inherits: nothing that says who the owner is or where their files are.
var memberPassEnv = []string{"PATH", "LANG", "LC_ALL", "TZ"}

// EnvControlSocket names the gateway's control socket to a plugin that is
// the gateway's own binary (`conduit top plugin`). Others are not told.
const EnvControlSocket = "CONDUIT_CONTROL_SOCKET"

var controlSocket atomic.Value

// SetControlSocket records this process's control socket, "" = none.
func SetControlSocket(path string) { controlSocket.Store(path) }

// ownBinary reports whether path is the running program. An upgrade may
// replace the file under a running gateway, so an equal path is enough.
func ownBinary(path string) bool {
	self, err := os.Executable()
	if err != nil {
		return false
	}
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	}
	if real, err := filepath.EvalSymlinks(self); err == nil {
		self = real
	}
	return filepath.Clean(path) == filepath.Clean(self)
}

// checkExecutable refuses a path that is not a regular executable file, or
// that someone other than its owner may write: whoever can replace the file
// can run code as the gateway.
func checkExecutable(path string) error {
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", path)
	}
	if fi.Mode().Perm()&0o111 == 0 {
		return fmt.Errorf("%s is not executable", path)
	}
	if fi.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%s may be written by group or others (mode %04o); run chmod go-w on it", path, fi.Mode().Perm())
	}
	return nil
}

// env builds the plugin's environment.
func (r *runner) env() []string {
	pass := passEnv
	if r.member != "" {
		pass = memberPassEnv
	}
	out := make([]string, 0, len(pass)+len(r.entry.Env)+7)
	for _, k := range pass {
		if v, ok := os.LookupEnv(k); ok {
			out = append(out, k+"="+v)
		}
	}
	for k, v := range r.entry.Env {
		out = append(out, k+"="+v)
	}
	if r.dataDir != "" {
		out = append(out, EnvDataDir+"="+r.dataDir)
	}
	if r.member != "" {
		// A program that falls back to a place under the home directory
		// stays inside the member's own.
		out = append(out, EnvMember+"="+r.member, "HOME="+r.dataDir, "TMPDIR="+r.tmpDir)
	} else if sock, _ := controlSocket.Load().(string); sock != "" && ownBinary(r.entry.Path) {
		// Never for a member: the socket shows and stops everything.
		out = append(out, EnvControlSocket+"="+sock)
	}
	return append(out,
		"CONDUIT_PLUGIN="+r.entry.Name,
		fmt.Sprintf("CONDUIT_PLUGIN_PROTOCOL=%d", ProtocolVersion),
		// Conduit's own owner-only commands refuse to run under this,
		// as they do in the agent's shell.
		config.ToolShellEnv+"=1",
	)
}

// run executes <path> <args...> <verb...>, writing stdin, and returns the
// plugin's stdout. A run that times out, exits non-zero or prints more
// than limit bytes is an *Error.
func (r *runner) run(ctx context.Context, timeout time.Duration, stdin []byte, limit int, verb ...string) ([]byte, error) {
	fail := func(msg string, stderr *procutil.CappedBuffer) *Error {
		e := &Error{Plugin: r.entry.Name, Verb: verb[0], Msg: msg}
		if stderr != nil {
			e.Stderr = tail(redact.String(stderr.String()), 500)
		}
		return e
	}
	if err := checkExecutable(r.entry.Path); err != nil {
		return nil, fail(err.Error(), nil)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	args := append(append([]string{}, r.entry.CommandArgs()...), verb...)
	cmd := exec.CommandContext(ctx, r.entry.Path, args...)
	cmd.Dir = r.entry.Dir
	if cmd.Dir == "" {
		cmd.Dir = filepath.Dir(r.entry.Path)
	}
	if r.member != "" {
		cmd.Dir = r.dataDir
	}
	cmd.Env = r.env()
	cmd.Stdin = bytes.NewReader(stdin)
	stdout := procutil.NewCappedBuffer(limit + 1)
	stderr := procutil.NewCappedBuffer(MaxStderrBytes)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	procutil.ConfigureGroupKill(cmd, 0, 0)

	err := activity.Run(ctx, cmd, "plugin "+r.entry.Name)
	if err != nil && procutil.IsWaitDelayOnly(err) && ctx.Err() == nil {
		err = nil
	}
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		e := fail(fmt.Sprintf("timed out after %s", timeout), stderr)
		e.timedOut = true
		return nil, e
	case ctx.Err() != nil:
		return nil, fail("cancelled", stderr)
	case err != nil:
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return nil, fail(fmt.Sprintf("exited with status %d", ee.ExitCode()), stderr)
		}
		return nil, fail(err.Error(), stderr)
	}
	if stdout.Truncated() || stdout.Total() > int64(limit) {
		e := fail(fmt.Sprintf("printed more than %d bytes", limit), stderr)
		e.tooLarge = true
		return nil, e
	}
	return stdout.Bytes(), nil
}

// tail returns the last n characters of s on one line.
func tail(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		return "…" + string(r[len(r)-n:])
	}
	return s
}
