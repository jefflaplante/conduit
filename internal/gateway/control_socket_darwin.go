//go:build darwin

package gateway

import (
	"net"

	"golang.org/x/sys/unix"
)

// controlPeerUID is the user id of the process at the other end of c
// (LOCAL_PEERCRED).
func controlPeerUID(c *net.UnixConn) (int, bool, error) {
	raw, err := c.SyscallConn()
	if err != nil {
		return 0, false, err
	}
	var cred *unix.Xucred
	var serr error
	if err := raw.Control(func(fd uintptr) {
		cred, serr = unix.GetsockoptXucred(int(fd), unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
	}); err != nil {
		return 0, false, err
	}
	if serr != nil {
		return 0, false, serr
	}
	return int(cred.Uid), true, nil
}

// controlPeerIsChild: not known here; the command itself refuses in the
// agent's shell.
func controlPeerIsChild(*net.UnixConn) bool { return false }
