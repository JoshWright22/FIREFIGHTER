package sysinfo

import (
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Children takes the process list once, for any number of questions. Windows keeps no list of a
// process's children: each question to the OS copies the whole process table (12/27: 17 jobs asked
// about 200 times a second, 80% of a CPU in the kernel and 200,000 page faults/s).
func Children() Kids {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return Kids{of: childrenNow}
	}
	defer windows.CloseHandle(snap)
	taken := time.Now().UnixMilli()
	kids := map[int][]int{}
	var e windows.ProcessEntry32
	e.Size = uint32(unsafe.Sizeof(e))
	for err = windows.Process32First(snap, &e); err == nil; err = windows.Process32Next(snap, &e) {
		if pid, parent := int(e.ProcessID), int(e.ParentProcessID); pid > 0 && pid != parent {
			kids[parent] = append(kids[parent], pid)
		}
	}
	return Kids{of: func(pid int) []int { return kids[pid] }, takenMS: taken}
}
