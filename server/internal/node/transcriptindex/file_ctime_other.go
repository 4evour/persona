//go:build !darwin && !linux

package transcriptindex

import (
	"os"
	"time"
)

// FileChangeTime returns the zero time on platforms without Unix directory change times.
func FileChangeTime(os.FileInfo) time.Time { return time.Time{} }
