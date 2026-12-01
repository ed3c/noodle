//go:build !linux

package main

import "time"

func archiveShutdownCutoff() time.Time { return time.Now() }
