//go:build darwin || linux

package main

import (
	"time"

	loopruntime "github.com/poteto/noodle/runtime"
	"golang.org/x/sys/unix"
)

// The disposition is published with a hard link. A temp file's mtime may
// predate publication, but the link changes the inode's ctime.
func archiveShutdownSourceBefore(ref loopruntime.SessionReadbackFileRef, before time.Time) bool {
	var first, last unix.Stat_t
	if unix.Lstat(ref.Path, &first) != nil || first.Mode&unix.S_IFMT != unix.S_IFREG ||
		!time.Unix(first.Ctim.Unix()).Before(before) {
		return false
	}
	return readArchiveCleanupRef(ref, nil) == nil && unix.Lstat(ref.Path, &last) == nil &&
		first.Dev == last.Dev && first.Ino == last.Ino && first.Ctim == last.Ctim
}
