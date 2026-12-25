//go:build windows

package sysinfo

import (
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// AgentProg is a process an agent CLI started (or the CLI itself), outside any job, with the RAM
// only it holds (its private working set: 40 Chrome processes share most of their pages).
type AgentProg struct {
	Root        int   // the topmost agent CLI above it
	RootCreated int64 // its start (FILETIME): a reused pid is another session
	PID         int
	GB          float64
}

// AgentPrograms lists every process that descends from an agent CLI named in names, and the CLIs
// themselves, from one read of the system's process table (no per-process calls). Parents started
// after their child are reused pids and end the chain.
func AgentPrograms(names []string) []AgentProg {
	type entry struct {
		ppid    int
		created int64
		name    string
		gb      float64
	}
	tab := map[int]entry{}
	size := uint32(1 << 20)
	for try := 0; try < 4; try++ {
		buf := make([]byte, size)
		var need uint32
		if err := windows.NtQuerySystemInformation(windows.SystemProcessInformation, unsafe.Pointer(&buf[0]), size, &need); err != nil {
			if need <= size {
				return nil
			}
			size = need + 1<<16
			continue
		}
		for off := uint32(0); int(off)+int(unsafe.Sizeof(windows.SYSTEM_PROCESS_INFORMATION{})) <= len(buf); {
			p := (*windows.SYSTEM_PROCESS_INFORMATION)(unsafe.Pointer(&buf[off]))
			if pid := int(p.UniqueProcessID); pid > 4 {
				tab[pid] = entry{int(p.InheritedFromUniqueProcessID), p.CreateTime,
					strings.TrimSuffix(strings.ToLower(p.ImageName.String()), ".exe"), gb(uint64(max(0, p.WorkingSetPrivateSize)))}
			}
			if p.NextEntryOffset == 0 {
				break
			}
			off += p.NextEntryOffset
		}
		break
	}
	isAgent := func(n string) bool {
		for _, a := range names {
			if NameIs(n, a) {
				return true
			}
		}
		return false
	}
	root := map[int]int{} // pid -> topmost agent CLI above it (itself included), 0: none
	var find func(pid int, depth int) int
	find = func(pid int, depth int) int {
		if r, ok := root[pid]; ok {
			return r
		}
		e, ok := tab[pid]
		if !ok || depth > 64 {
			return 0
		}
		r := 0
		if pe, ok := tab[e.ppid]; ok && e.ppid != pid && pe.created <= e.created {
			r = find(e.ppid, depth+1)
		}
		if r == 0 && isAgent(e.name) {
			r = pid
		}
		root[pid] = r
		return r
	}
	var out []AgentProg
	for pid, e := range tab {
		if r := find(pid, 0); r != 0 {
			out = append(out, AgentProg{Root: r, RootCreated: tab[r].created, PID: pid, GB: e.gb})
		}
	}
	return out
}
