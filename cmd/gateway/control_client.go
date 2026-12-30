package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"conduit/internal/gateway"
)

// The CLI end of the gateway's control socket
// (internal/gateway/control_socket.go): `<pidfile>.sock` beside the
// running gateway's pidfile, answered for the gateway's own user only.

// errNoControlSocket: no socket was found beside any pidfile searched.
var errNoControlSocket = errors.New("no control socket found")

// errControlOtherUser: the socket belongs to another user.
type errControlOtherUser struct{ path string }

func (e errControlOtherUser) Error() string {
	return fmt.Sprintf("the control socket %s belongs to another user: run this as the user the gateway runs as, or pass --token", e.path)
}

// controlSocketCandidates are `<pidfile>.sock` for every pidfile the CLI
// searches, the one naming a live gateway first.
func controlSocketCandidates() []string {
	cands := cliPidfileCandidates()
	first := locatePidfile(cands)
	out := []string{first + gateway.ControlSocketSuffix}
	for _, p := range cands {
		if p != first {
			out = append(out, p+gateway.ControlSocketSuffix)
		}
	}
	return out
}

// findControlSocket picks the first candidate that is a socket of this
// user in a directory no other user may write.
func findControlSocket(cands []string) (string, error) {
	var other error
	for _, p := range cands {
		fi, err := os.Lstat(p)
		if err != nil || fi.Mode()&os.ModeSocket == 0 {
			continue
		}
		if gateway.ControlSocketUsable(p) != nil {
			continue
		}
		if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Geteuid() {
			if other == nil {
				other = errControlOtherUser{p}
			}
			continue
		}
		return p, nil
	}
	if other != nil {
		return "", other
	}
	return "", fmt.Errorf("%w (searched %s)", errNoControlSocket, strings.Join(cands, ", "))
}

// askControl sends one operation over the socket at path and returns the
// gateway's answer.
func askControl(path, op string, timeout time.Duration) (gateway.ControlAnswer, error) {
	return askControlFor(path, gateway.ControlRequest{Op: op}, timeout)
}

// controlAnswerMax bounds an answer: a snapshot of a busy gateway is the
// largest, a few hundred KiB.
const controlAnswerMax = 4 << 20

func askControlFor(path string, creq gateway.ControlRequest, timeout time.Duration) (gateway.ControlAnswer, error) {
	var ans gateway.ControlAnswer
	c, err := net.DialTimeout("unix", path, 5*time.Second)
	if err != nil {
		if errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ENOENT) {
			// A socket left by a gateway that died.
			return ans, fmt.Errorf("%w (%s is stale: is the gateway running?)", errNoControlSocket, path)
		}
		if errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM) {
			return ans, errControlOtherUser{path}
		}
		return ans, err
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(timeout))
	req, _ := json.Marshal(creq)
	if _, err := c.Write(append(req, '\n')); err != nil {
		return ans, err
	}
	line, err := bufio.NewReader(io.LimitReader(c, controlAnswerMax)).ReadBytes('\n')
	if err != nil && !(errors.Is(err, io.EOF) && len(line) > 0) {
		if errors.Is(err, io.EOF) {
			return ans, errors.New("the gateway closed the control socket without an answer")
		}
		return ans, err
	}
	if err := json.Unmarshal(line, &ans); err != nil {
		return ans, fmt.Errorf("unreadable answer on the control socket: %w", err)
	}
	return ans, nil
}

// requestPluginsReload asks the running gateway to reload its plugins:
// over the control socket, no token, unless a token is given with
// --token; with no socket to use, over HTTP with $CONDUIT_TOKEN or the
// TUI's saved token when there is one.
func requestPluginsReload(cmd *cobra.Command, tokenFlag string) (pluginsReloadAnswer, error) {
	if tokenFlag != "" {
		return askPluginsReload(cmd, tokenFlag)
	}
	path, sockErr := findControlSocket(controlSocketCandidates())
	if sockErr == nil {
		var ans gateway.ControlAnswer
		ans, sockErr = askControl(path, gateway.ControlOpPluginsReload, pluginsReloadTimeout)
		if sockErr == nil {
			return decodeReloadAnswer(ans.Status, ans.Body)
		}
	}
	if !errors.Is(sockErr, errNoControlSocket) {
		var other errControlOtherUser
		if !errors.As(sockErr, &other) {
			return pluginsReloadAnswer{}, sockErr
		}
	}
	tok, tokErr := redrawToken("")
	if tokErr != nil && errors.Is(sockErr, errNoControlSocket) && !gatewayRunning() {
		return pluginsReloadAnswer{}, fmt.Errorf("%w: no running gateway found", errGatewayNotAnswering)
	}
	if tokErr != nil {
		return pluginsReloadAnswer{}, fmt.Errorf("%v; and no token for the HTTP endpoint (pass --token or set CONDUIT_TOKEN)", sockErr)
	}
	return askPluginsReload(cmd, tok)
}
