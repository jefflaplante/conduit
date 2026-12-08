//go:build !linux

package hoststat

// Only Linux hosts are read in detail; elsewhere the reading holds what the
// Go runtime knows and the checks that need more are left out.
func readPlatform(s *Stats, diskPath string) {}
