//go:build !windows && !darwin && !linux && !freebsd && !netbsd && !openbsd && !dragonfly

package main

// stderrColumns falls back to COLUMNS on platforms without the Unix window size ioctl.
func stderrColumns() int { return 0 }
