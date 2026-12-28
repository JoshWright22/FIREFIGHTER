package sysinfo

import (
	"path/filepath"

	"github.com/shirou/gopsutil/v4/process"
	"golang.org/x/sys/windows"
)

// nameOf is a process's program name, as gopsutil's Name gives it. That one makes a 64 KB buffer for
// each process asked about, and the guard asks about every process every few seconds: over half of
// all the memory it went through (12/28).
func nameOf(p *process.Process) (string, error) {
	switch p.Pid {
	case 0:
		return "System Idle Process", nil
	case 4:
		return "System", nil
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(p.Pid))
	if err != nil {
		return "", err
	}
	defer windows.CloseHandle(h)
	buf := make([]uint16, 512)
	n := uint32(len(buf))
	err = windows.QueryFullProcessImageName(h, 0, &buf[0], &n)
	if err == windows.ERROR_INSUFFICIENT_BUFFER {
		buf = make([]uint16, windows.MAX_LONG_PATH)
		n = uint32(len(buf))
		err = windows.QueryFullProcessImageName(h, 0, &buf[0], &n)
	}
	if err != nil {
		return "", err
	}
	return filepath.Base(windows.UTF16ToString(buf[:n])), nil
}
