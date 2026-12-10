package sandbox

import (
	"errors"
	"fmt"
	"path/filepath"
	"sync"
)

// Denied trees are directories no file tool may read, list or write,
// whatever tools.sandbox.allowed_paths says: today <data_dir>/members,
// which holds household members' own notes, profiles and memory
// (multi-user design, phase 2). Resolve (Read, Write, Edit, Glob, List,
// Image, SCP, the Bash working directory) and CheckWrite refuse any path
// inside one, through symlinks and relative paths too. For Bash this is
// a best-effort tripwire (bash_protect_members.go), and the owner as the
// host's administrator can always read the files.

// ErrDenied is returned for a path inside a denied tree.
var ErrDenied = errors.New("path is not available to the agent's file tools")

var denied struct {
	mu    sync.RWMutex
	trees []string // canonical (or absolute, when the tree does not exist yet)
}

// DenyTree adds dir to the denied trees. The directory need not exist.
func DenyTree(dir string) {
	if dir == "" {
		return
	}
	real, err := Canonicalize(dir)
	if err != nil {
		if real, err = filepath.Abs(dir); err != nil {
			return
		}
	}
	denied.mu.Lock()
	defer denied.mu.Unlock()
	for _, d := range denied.trees {
		if d == real {
			return
		}
	}
	denied.trees = append(denied.trees, real)
}

// DeniedTrees returns the denied trees.
func DeniedTrees() []string {
	denied.mu.RLock()
	defer denied.mu.RUnlock()
	return append([]string(nil), denied.trees...)
}

// ResetDenied clears the denied trees. Tests only.
func ResetDenied() {
	denied.mu.Lock()
	denied.trees = nil
	denied.mu.Unlock()
}

// IsDenied reports whether path lies inside a denied tree, compared both
// canonically (symlinks resolved) and lexically. A path that cannot be
// canonicalized is judged by its absolute form.
func IsDenied(path string) bool {
	trees := DeniedTrees()
	if len(trees) == 0 || path == "" {
		return false
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return true
	}
	real, err := Canonicalize(path)
	if err != nil {
		real = abs
	}
	for _, t := range trees {
		if Within(t, real) || Within(t, abs) {
			return true
		}
		// The tree may itself be reached through a symlink created after
		// DenyTree; compare its canonical form now too.
		if rt, err := Canonicalize(t); err == nil && rt != t && (Within(rt, real) || Within(rt, abs)) {
			return true
		}
	}
	return false
}

// CheckDenied returns an ErrDenied error for a path inside a denied tree.
func CheckDenied(path string) error {
	if IsDenied(path) {
		return fmt.Errorf("%w: %s", ErrDenied, path)
	}
	return nil
}
