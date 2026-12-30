//go:build linux

package gateway

import (
	"bytes"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// controlPeerUID is the user id of the process at the other end of c
// (SO_PEERCRED).
func controlPeerUID(c *net.UnixConn) (int, bool, error) {
	cred, err := controlPeer(c)
	if err != nil {
		return 0, false, err
	}
	return int(cred.Uid), true, nil
}

func controlPeer(c *net.UnixConn) (*unix.Ucred, error) {
	raw, err := c.SyscallConn()
	if err != nil {
		return nil, err
	}
	var cred *unix.Ucred
	var serr error
	if err := raw.Control(func(fd uintptr) {
		cred, serr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil {
		return nil, err
	}
	return cred, serr
}

// controlPeerIsChild reports whether the process at the other end was
// started by this one, at any distance, or carries the mark of the agent's
// shell. It is a fence, not a wall: a process of the same user can shed
// both. A peer that cannot be read counts as one.
func controlPeerIsChild(c *net.UnixConn) bool {
	cred, err := controlPeer(c)
	if err != nil || cred.Pid <= 0 {
		return true
	}
	pid := int(cred.Pid)
	if pid == os.Getpid() {
		return false
	}
	env, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", pid))
	if err != nil {
		return true
	}
	for _, v := range bytes.Split(env, []byte{0}) {
		if string(v) == "CONDUIT_TOOL_SHELL=1" {
			return true
		}
	}
	for range 64 {
		if pid = parentPID(pid); pid <= 1 {
			return false
		}
		if pid == os.Getpid() {
			return true
		}
	}
	return true
}

func parentPID(pid int) int {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0
	}
	// pid (command) state ppid …: the command may hold anything.
	f := strings.Fields(string(raw[bytes.LastIndexByte(raw, ')')+1:]))
	if len(f) < 2 {
		return 0
	}
	n, _ := strconv.Atoi(f[1])
	return n
}
