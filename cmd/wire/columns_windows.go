package main

import (
	"os"

	"golang.org/x/sys/windows"
)

// stderrColumns measures the visible window rather than the console buffer.
func stderrColumns() int {
	var info windows.ConsoleScreenBufferInfo
	if windows.GetConsoleScreenBufferInfo(windows.Handle(os.Stderr.Fd()), &info) != nil {
		return 0
	}
	return int(info.Window.Right-info.Window.Left) + 1
}
