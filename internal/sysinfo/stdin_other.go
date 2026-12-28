//go:build !windows

package sysinfo

// EmptyStdin is only asked on Windows, where the guard can run a job for its command.
func EmptyStdin() bool { return false }
