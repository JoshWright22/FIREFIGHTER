package sysinfo

import (
	"os"

	"golang.org/x/sys/windows"
)

// EmptyStdin: this process was given no input (NUL, or no handle at all): not a console, a pipe or a
// file.
func EmptyStdin() bool {
	h := windows.Handle(os.Stdin.Fd())
	if h == 0 || h == windows.InvalidHandle {
		return true
	}
	var mode uint32
	t, err := windows.GetFileType(h)
	return err == nil && t == windows.FILE_TYPE_CHAR && windows.GetConsoleMode(h, &mode) != nil
}
