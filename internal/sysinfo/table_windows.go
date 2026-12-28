package sysinfo

import (
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

// tableBufs keeps the process table's buffer (up to 1 MB) between reads: some callers read it twice a
// second. A pool, so it goes when nobody reads.
var tableBufs = sync.Pool{New: func() any { b := make([]byte, 1<<19); return &b }}

// processTable calls f for every process in one read of the system's table; false if it can't be
// read. The entry is only valid during the call.
func processTable(f func(p *windows.SYSTEM_PROCESS_INFORMATION)) bool {
	b := tableBufs.Get().(*[]byte)
	defer tableBufs.Put(b)
	for try := 0; try < 4; try++ {
		buf := *b
		var need uint32
		if err := windows.NtQuerySystemInformation(windows.SystemProcessInformation, unsafe.Pointer(&buf[0]), uint32(len(buf)), &need); err != nil {
			if int(need) <= len(buf) {
				return false
			}
			*b = make([]byte, need+1<<16) // the list may grow meanwhile
			continue
		}
		for off := uint32(0); int(off)+int(unsafe.Sizeof(windows.SYSTEM_PROCESS_INFORMATION{})) <= len(buf); {
			p := (*windows.SYSTEM_PROCESS_INFORMATION)(unsafe.Pointer(&buf[off]))
			f(p)
			if p.NextEntryOffset == 0 {
				break
			}
			off += p.NextEntryOffset
		}
		return true
	}
	return false
}
