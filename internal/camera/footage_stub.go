//go:build !with_unifi

package camera

import "io"

func muxInit(_, _ *movieTrack) ([]byte, error)    { return nil, ErrNotBuilt }
func muxPart(_ int, _, _ []frame) ([]byte, error) { return nil, ErrNotBuilt }
func muxClip(_ io.Writer, _ *movie) error         { return ErrNotBuilt }
