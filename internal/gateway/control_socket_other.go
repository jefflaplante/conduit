//go:build !linux && !darwin

package gateway

import "net"

// controlPeerUID: no peer credentials here; the socket's mode and its
// directory keep other users out.
func controlPeerUID(*net.UnixConn) (int, bool, error) { return 0, false, nil }

// controlPeerIsChild: not known here; the command itself refuses in the
// agent's shell.
func controlPeerIsChild(*net.UnixConn) bool { return false }
