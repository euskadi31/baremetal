//go:build !darwin && !linux && !windows

package cachetrim

import (
	"io/fs"
	"time"
)

// accessTime is unknown here: the modification time alone orders files.
func accessTime(fs.FileInfo) time.Time { return time.Time{} }
