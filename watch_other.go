//go:build !linux && !darwin

package goplz

import (
	"os"
	"time"
)

// changeTime is zero where goplz does not read the change time: the kept
// state and the time of the last event decide alone.
func changeTime(os.FileInfo) time.Time { return time.Time{} }
