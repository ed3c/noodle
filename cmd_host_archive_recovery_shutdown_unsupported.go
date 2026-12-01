//go:build !darwin && !linux

package main

import (
	"time"

	loopruntime "github.com/poteto/noodle/runtime"
)

func archiveShutdownSourceBefore(loopruntime.SessionReadbackFileRef, time.Time) bool { return false }
