package main

import (
	"time"

	"golang.org/x/sys/unix"
)

func archiveShutdownCutoff() time.Time {
	// The VFS can stamp ctime from the coarse clock. A same-tick change
	// cannot establish that both approval files existed before shutdown.
	var now unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_REALTIME_COARSE, &now); err != nil {
		return time.Time{}
	}
	return time.Unix(now.Unix())
}
