package gateway

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"conduit/internal/plugins"
	"conduit/internal/top"
)

// The control socket: a unix socket the gateway listens on beside its
// pidfile (`<pidfile>.sock`), so `conduit plugins reload` and the reload
// `conduit config accept` asks for work without a token for whoever runs
// the CLI as the gateway's own user (docs/plugins.md, "Reloading
// plugins").
//
// Who may connect is decided by the operating system: the socket is 0600
// in a directory no other user may write, and on Linux and macOS the
// peer's user id must be the gateway's (controlPeerUID). It answers
// ControlOpPluginsReload, which applies the approved config's plugins
// section and nothing else: approval, not the caller, is what lets a
// plugin in, so the agent's shell (same user) asking for it gains nothing
// it could not have by waiting for a restart. And it answers `conduit
// top` (top_api.go): a snapshot, the stop of one named turn, the
// changes to one named job (top_jobs.go) or one of its failures
// (top_failures.go), and those to the core files
// (top_files.go), the providers and aliases (top_ai.go) and the skills
// (top_skills.go).
//
// Protocol: one JSON line {"op": "..."} in, one JSON line out:
// {"status": <HTTP status>, "body": <the HTTP endpoint's body>}, then the
// connection is closed.

// ControlOpPluginsReload reloads the plugins.
const ControlOpPluginsReload = "plugins.reload"

// ControlSocketSuffix names the socket after the pidfile, like the
// `.port` sidecar.
const ControlSocketSuffix = ".sock"

// controlPathMax is the shortest sun_path limit of the platforms built for
// (macOS 104 bytes, with the terminating NUL).
const controlPathMax = 103

const (
	controlReadTimeout  = 5 * time.Second
	controlWriteTimeout = 5 * time.Second
	controlMaxRequest   = 2 << 20 // a core file is the longest (top.MaxFileBytes, escaped)
	// controlOpTimeout bounds one reload (manifests, stop of the tile
	// loop and timers, the swap).
	controlOpTimeout = 2 * time.Minute
)

// ControlRequest is what a client sends.
type ControlRequest struct {
	Op string `json:"op"`
	// Session and Turn name the turn of ControlOpTopStop.
	Session string `json:"session,omitempty"`
	Turn    string `json:"turn,omitempty"`
	// Job is what ControlOpTopJob is asked.
	Job *top.JobRequest `json:"job,omitempty"`
	// Failure is what ControlOpTopFailure is asked.
	Failure *top.FailureRequest `json:"failure,omitempty"`
	// File and AI are what ControlOpTopFile and ControlOpTopAI are asked.
	File *top.FileRequest `json:"file,omitempty"`
	AI   *top.AIRequest   `json:"ai,omitempty"`
	// Skill is what ControlOpTopSkill is asked.
	Skill *top.SkillRequest `json:"skill,omitempty"`
	// Fix is what ControlOpTopFix is asked.
	Fix *top.FixRequest `json:"fix,omitempty"`
}

// ControlAnswer is what the gateway answers.
type ControlAnswer struct {
	Status int             `json:"status"`
	Body   json.RawMessage `json:"body"`
}

type controlSocket struct {
	path string
	ln   net.Listener
	wg   sync.WaitGroup
}

// SetControlSocket names the socket Start listens on; "" (the default)
// opens none. Call before Start.
func (g *Gateway) SetControlSocket(path string) {
	g.controlPath = path
	plugins.SetControlSocket(path)
}

// ControlSocketUsable reports why path cannot hold the control socket, or
// nil: its directory must exist, be a directory and be writable by no one
// but its owner (so no other user can put a socket in its place), and the
// path must fit a unix socket address. The CLI applies the same test
// before it connects.
func ControlSocketUsable(path string) error {
	if path == "" {
		return errors.New("no path")
	}
	if len(path) > controlPathMax {
		return fmt.Errorf("path longer than %d bytes", controlPathMax)
	}
	fi, err := os.Stat(filepath.Dir(path))
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return errors.New("parent is not a directory")
	}
	if fi.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("directory %s is writable by other users", filepath.Dir(path))
	}
	return nil
}

// startControlSocket opens the socket, if one is named. A failure is
// logged and the gateway runs without it: the HTTP endpoint with an owner
// token still reloads.
func (g *Gateway) startControlSocket() {
	if g.controlPath == "" {
		return
	}
	cs, err := listenControl(g.controlPath)
	if err != nil {
		g.logger.Warn("control socket not opened; `conduit plugins reload` needs a token",
			"component", "control", "path", g.controlPath, "error", err)
		return
	}
	g.control = cs
	g.logger.Info("control socket open", "component", "control", "path", cs.path)
	cs.wg.Add(1)
	go func() {
		defer cs.wg.Done()
		g.serveControl(cs)
	}()
}

// listenControl binds path, replacing a stale socket left by a gateway
// that died, never a file of another kind or a socket someone answers on.
func listenControl(path string) (*controlSocket, error) {
	if err := ControlSocketUsable(path); err != nil {
		return nil, err
	}
	if fi, err := os.Lstat(path); err == nil {
		if fi.Mode()&os.ModeSocket == 0 {
			return nil, errors.New("a file that is not a socket is in the way")
		}
		if c, err := net.DialTimeout("unix", path, time.Second); err == nil {
			c.Close()
			return nil, errors.New("another process answers on it")
		}
		if err := os.Remove(path); err != nil {
			return nil, fmt.Errorf("remove stale socket: %w", err)
		}
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	// The directory keeps others out while the mode is set; the peer
	// check covers the rest.
	if err := os.Chmod(path, 0o600); err != nil {
		ln.Close()
		return nil, err
	}
	if ul, ok := ln.(*net.UnixListener); ok {
		ul.SetUnlinkOnClose(true)
	}
	return &controlSocket{path: path, ln: ln}, nil
}

// stopControlSocket closes the socket (removing its file) and waits for
// the connections being answered, bounded by ctx.
func (g *Gateway) stopControlSocket(ctx context.Context) {
	cs := g.control
	if cs == nil {
		return
	}
	cs.ln.Close()
	done := make(chan struct{})
	go func() { cs.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

func (g *Gateway) serveControl(cs *controlSocket) {
	for {
		c, err := cs.ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			g.logger.Warn("control socket accept failed", "component", "control", "error", err)
			time.Sleep(100 * time.Millisecond)
			continue
		}
		cs.wg.Add(1)
		go func() {
			defer cs.wg.Done()
			defer c.Close()
			g.answerControl(c)
		}()
	}
}

// answerControl reads one request from c and answers it.
func (g *Gateway) answerControl(c net.Conn) {
	reply := func(status int, body any) {
		raw, err := json.Marshal(body)
		if err != nil {
			status, raw = http.StatusInternalServerError, []byte(`{"error":"encode","code":"failed"}`)
		}
		out, _ := json.Marshal(ControlAnswer{Status: status, Body: raw})
		_ = c.SetWriteDeadline(time.Now().Add(controlWriteTimeout))
		_, _ = c.Write(append(out, '\n'))
	}
	if uc, ok := c.(*net.UnixConn); ok {
		if uid, known, err := controlPeerUID(uc); err != nil {
			g.logger.Warn("control socket: peer not identified", "component", "control", "error", err)
			return
		} else if known && uid != os.Geteuid() {
			g.logger.Warn("control socket: peer of another user refused", "component", "control", "uid", uid)
			reply(http.StatusForbidden, pluginReloadRefusal{"another user", ingestCodeNotAllowed})
			return
		}
	}
	_ = c.SetReadDeadline(time.Now().Add(controlReadTimeout))
	line, err := bufio.NewReader(io.LimitReader(c, controlMaxRequest)).ReadBytes('\n')
	if err != nil && !(errors.Is(err, io.EOF) && len(line) > 0) {
		reply(http.StatusBadRequest, pluginReloadRefusal{"no request", "invalid_request"})
		return
	}
	var req ControlRequest
	if err := json.Unmarshal(line, &req); err != nil {
		reply(http.StatusBadRequest, pluginReloadRefusal{"request is not JSON", "invalid_request"})
		return
	}
	_ = c.SetReadDeadline(time.Time{})
	// Config, prompt files and skills are the owner's: what the gateway itself
	// started (the agent's shell, a plugin) does not change them here. The
	// agent has its own ways to ask, which the owner approves.
	refuseChild := func() bool {
		uc, ok := c.(*net.UnixConn)
		if !ok || !controlPeerIsChild(uc) {
			return false
		}
		g.logger.Warn("control socket: change refused to a process of the gateway", "component", "control", "op", req.Op)
		reply(http.StatusForbidden, topRefusal{"not from a program the gateway started", "not_allowed"})
		return true
	}
	switch req.Op {
	case ControlOpPluginsReload:
		// Bounded, and not tied to the caller: once begun it finishes.
		ctx, cancel := context.WithTimeout(context.Background(), controlOpTimeout)
		defer cancel()
		status, body := g.answerPluginReload(ctx, "control socket")
		reply(status, body)
	case ControlOpTopSnapshot:
		reply(http.StatusOK, g.TopSnapshot())
	case ControlOpTopStop:
		status, body := g.answerTopStop(TopStopRequest{Session: req.Session, Turn: req.Turn}, "control socket")
		reply(status, body)
	case ControlOpTopJob:
		if req.Job == nil {
			req.Job = &top.JobRequest{}
		}
		status, body := g.answerTopJob(*req.Job, "control socket")
		reply(status, body)
	case ControlOpTopFailure:
		if req.Failure == nil {
			req.Failure = &top.FailureRequest{}
		}
		status, body := g.answerTopFailure(*req.Failure, "control socket")
		reply(status, body)
	case ControlOpTopFile:
		if req.File == nil {
			req.File = &top.FileRequest{}
		}
		if req.File.Action == top.EditSave && refuseChild() {
			return
		}
		status, body := g.answerTopFile(*req.File, "control socket")
		reply(status, body)
	case ControlOpTopAI:
		if req.AI == nil {
			req.AI = &top.AIRequest{}
		}
		if (req.AI.Action == top.EditSave || req.AI.Action == top.EditRemove) && refuseChild() {
			return
		}
		status, body := g.answerTopAI(*req.AI, "control socket")
		reply(status, body)
	case ControlOpTopSkill:
		if req.Skill == nil {
			req.Skill = &top.SkillRequest{}
		}
		if req.Skill.Changes() && refuseChild() {
			return
		}
		status, body := g.answerTopSkill(*req.Skill, "control socket")
		reply(status, body)
	case ControlOpTopFix:
		if refuseChild() {
			return
		}
		if req.Fix == nil {
			req.Fix = &top.FixRequest{}
		}
		status, body := g.answerTopFix(*req.Fix, "control socket")
		reply(status, body)
	default:
		reply(http.StatusBadRequest, pluginReloadRefusal{"unknown operation", "unknown_op"})
	}
}
