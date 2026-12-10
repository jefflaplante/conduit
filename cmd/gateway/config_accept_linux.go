//go:build linux

package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// gatewayAncestor reports whether a parent process (up to init) runs the
// same executable as this one: the gateway, which started the agent's shell.
func gatewayAncestor() bool {
	self, err := os.Executable()
	if err != nil {
		return false
	}
	self, _ = filepath.EvalSymlinks(self)
	selfInfo, _ := os.Stat(self)
	for _, pid := range ancestorPIDs(os.Getppid(), parentPID) {
		exe, err := os.Readlink("/proc/" + strconv.Itoa(pid) + "/exe")
		if err == nil {
			// A rebuilt binary shows as "<path> (deleted)" for the old process.
			if strings.TrimSuffix(exe, " (deleted)") == self {
				return true
			}
			if fi, err := os.Stat("/proc/" + strconv.Itoa(pid) + "/exe"); err == nil && selfInfo != nil && os.SameFile(fi, selfInfo) {
				return true
			}
		}
	}
	return false
}

// ancestorPIDs lists pid and its ancestors up to and including PID 1, at
// most 64 of them. PID 1 is included because in a container started
// without an init process the gateway itself is PID 1, and the agent's
// Bash tool children are its direct children. A parent of 0 (a process
// entered with `docker exec` / `kubectl exec`, whose parent lives outside
// the PID namespace) ends the walk.
func ancestorPIDs(pid int, parent func(int) int) []int {
	var out []int
	for i := 0; i < 64 && pid >= 1; i++ {
		out = append(out, pid)
		if pid == 1 {
			break
		}
		pid = parent(pid)
	}
	return out
}
