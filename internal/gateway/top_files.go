package gateway

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"conduit/internal/config"
	"conduit/internal/sandbox"
	"conduit/internal/top"
)

// The core markdown files in `conduit top` (docs/top.md, "Core files"). A
// caller names a file of the configured list, never a path. A save replaces
// the text the caller has seen and no other: the agent writes these files
// too.

var (
	errTopFileUnknown = errors.New("that is not one of the core files")
	errTopNoWorkspace = errors.New("this gateway has no workspace")
)

// topFileUses says who reads a core file (agent/prompt_workspace.go,
// workspace/security.go).
var topFileUses = map[string]string{
	"SOUL.md":      "every conversation, also with household members",
	"USER.md":      "every conversation of yours",
	"AGENTS.md":    "every conversation of yours",
	"TOOLS.md":     "every conversation of yours",
	"IDENTITY.md":  "every conversation of yours",
	"MEMORY.md":    "your conversations outside group chats",
	"HEARTBEAT.md": "only the heartbeat and scheduled jobs",
	"BOOTSTRAP.md": "your conversations outside group chats",
}

func fileRev(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:12])
}

// topCoreFiles are the configured names that are markdown.
func (g *Gateway) topCoreFiles() []string {
	if g.workspaceContext == nil {
		return nil
	}
	var out []string
	for _, n := range g.workspaceContext.CoreFiles() {
		if strings.EqualFold(filepath.Ext(n), ".md") {
			out = append(out, n)
		}
	}
	return out
}

// topFilePath is where the file is, if that is a place the gateway's own
// file tools may write.
func (g *Gateway) topFilePath(name string) (string, error) {
	var allowed []string
	if cfg := g.currentConfig(); cfg != nil {
		allowed = cfg.Tools.Sandbox.AllowedPaths
	}
	dir := g.workspaceContext.GetWorkspaceDir()
	path, err := sandbox.New(dir, allowed).Resolve(filepath.Join(dir, name))
	if err != nil {
		return "", errors.New("it leads out of the workspace")
	}
	if err := sandbox.CheckWrite(path); err != nil {
		return "", errors.New("it leads to a protected file")
	}
	return path, nil
}

// readTopFile describes the file and returns its text.
func (g *Gateway) readTopFile(name string, whole bool) (top.File, []byte) {
	f := top.File{Name: name, Use: topFileUses[name]}
	if f.Use == "" {
		f.Use = "your conversations"
	}
	if g.workspaceContext.StateFile() == name {
		f.Use = "the session state section of the prompt"
	}
	path, err := g.topFilePath(name)
	if err != nil {
		f.Problem = err.Error()
		return f, nil
	}
	st, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		f.Missing = true
		return f, nil
	}
	if err != nil {
		f.Problem = "it cannot be read"
		return f, nil
	}
	at := st.ModTime()
	f.Size, f.Changed = st.Size(), &at
	switch {
	case !st.Mode().IsRegular():
		f.Problem = "it is not a file"
	case st.Size() > top.MaxFileBytes:
		f.Problem = fmt.Sprintf("it is longer than %d KiB: edit it on the host", top.MaxFileBytes>>10)
	}
	if !whole || f.Problem != "" {
		return f, nil
	}
	b, err := os.ReadFile(path)
	switch {
	case err != nil:
		f.Problem = "it cannot be read"
		return f, nil
	case len(b) > top.MaxFileBytes || !utf8.Valid(b) || bytes.IndexByte(b, 0) >= 0:
		f.Problem = "it is not plain text"
		return f, nil
	}
	f.Size, f.Text, f.Rev = int64(len(b)), string(b), fileRev(b)
	return f, b
}

// TopFile does one thing about the core files. by says who asked.
func (g *Gateway) TopFile(req top.FileRequest, by string) ([]top.File, error) {
	if g.workspaceContext == nil {
		return nil, errTopNoWorkspace
	}
	names := g.topCoreFiles()
	if req.Action == top.EditList {
		out := make([]top.File, 0, len(names))
		for _, n := range names {
			f, _ := g.readTopFile(n, false)
			out = append(out, f)
		}
		return out, nil
	}
	known := false
	for _, n := range names {
		known = known || n == req.Name
	}
	if !known {
		return nil, errTopFileUnknown
	}
	g.topSvc.editMu.Lock()
	defer g.topSvc.editMu.Unlock()
	f, old := g.readTopFile(req.Name, true)
	switch req.Action {
	case top.EditGet:
		return []top.File{f}, nil
	case top.EditSave:
	default:
		return nil, errors.New("unknown action")
	}
	switch {
	case f.Problem != "":
		return nil, errors.New(f.Problem)
	case len(req.Text) > top.MaxFileBytes:
		return nil, fmt.Errorf("a core file holds at most %d KiB", top.MaxFileBytes>>10)
	case !utf8.ValidString(req.Text) || strings.ContainsRune(req.Text, 0):
		return nil, errors.New("that is not plain text")
	case f.Rev != req.Rev:
		f.Conflict, f.Text = true, ""
		return []top.File{f}, nil
	}
	path, err := g.topFilePath(req.Name)
	if err != nil {
		return nil, err
	}
	if old == nil {
		old = []byte{} // "there is no file" is what must still be true
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, errors.New("its directory cannot be made")
		}
	}
	if _, err := config.ReplaceFile(path, []byte(req.Text), old); err != nil {
		if errors.Is(err, config.ErrConfigChangedOnDisk) {
			f, _ = g.readTopFile(req.Name, true)
			f.Conflict, f.Text = true, ""
			return []top.File{f}, nil
		}
		g.logger.Warn("core file not saved from conduit top", "component", "top", "file", req.Name, "by", by, "error", err)
		return nil, errors.New("the file could not be written")
	}
	g.workspaceContext.InvalidateCache(req.Name)
	if g.agentSystem != nil {
		g.agentSystem.InvalidatePromptCache()
	}
	g.logger.Info("core file saved from conduit top", "component", "top", "file", req.Name, "bytes", len(req.Text), "was_bytes", len(old), "by", by)
	f, _ = g.readTopFile(req.Name, true)
	return []top.File{f}, nil
}

func (g *Gateway) answerTopFile(req top.FileRequest, by string) (int, any) {
	fs, err := g.TopFile(req, by)
	switch {
	case errors.Is(err, errTopFileUnknown):
		return http.StatusConflict, topRefusal{err.Error(), "file_unknown"}
	case err != nil:
		return http.StatusBadRequest, topRefusal{err.Error(), "refused"}
	}
	return http.StatusOK, fs
}
