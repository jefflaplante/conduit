//go:build !linux && !darwin

package installinv

import (
	"io/fs"
	"os"
	"time"
)

func accessTime(fs.FileInfo) time.Time { return time.Time{} }

func openQuiet(path string) (*os.File, error) { return os.Open(path) }
