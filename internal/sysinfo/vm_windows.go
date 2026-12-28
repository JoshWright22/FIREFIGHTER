//go:build windows

package sysinfo

import (
	"context"
	"errors"
	"fmt"
	"github.com/shirou/gopsutil/v4/mem"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// CanTrim: a suspended process's memory can be moved out of RAM here (see Trim).
const CanTrim = true

var setProcessWorkingSetSizeEx = kernel32.NewProc("SetProcessWorkingSetSizeEx")

// Trim empties a process's working set: its pages leave RAM for the pagefile and come back when it
// touches them again. On a suspended process that frees its RAM for as long as it stays suspended,
// without losing anything it has computed. VRAM is not touched.
func Trim(pid int) error {
	if err := guard(pid); err != nil {
		return err
	}
	h, err := open(pid, windows.PROCESS_SET_QUOTA|windows.PROCESS_QUERY_INFORMATION)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	if r, _, e := setProcessWorkingSetSizeEx.Call(uintptr(h), ^uintptr(0), ^uintptr(0), 0); r == 0 {
		return e
	}
	return nil
}

// vmHost sums the working sets of the WSL2 / Hyper-V VM worker processes (vmmem, vmmemWSL). They
// are protected processes: only the system-wide process list shows their memory.
func vmHost() float64 {
	size := uint32(1 << 20)
	for try := 0; try < 4; try++ {
		buf := make([]byte, size)
		var need uint32
		err := windows.NtQuerySystemInformation(windows.SystemProcessInformation, unsafe.Pointer(&buf[0]), size, &need)
		if err != nil {
			if need <= size {
				return 0
			}
			size = need + 1<<16 // the list grew meanwhile
			continue
		}
		var total uint64
		for off := uint32(0); int(off)+int(unsafe.Sizeof(windows.SYSTEM_PROCESS_INFORMATION{})) <= len(buf); {
			p := (*windows.SYSTEM_PROCESS_INFORMATION)(unsafe.Pointer(&buf[off]))
			if strings.HasPrefix(strings.ToLower(p.ImageName.String()), "vmmem") {
				total += uint64(p.WorkingSetSize)
			}
			if p.NextEntryOffset == 0 {
				break
			}
			off += p.NextEntryOffset
		}
		return gb(total)
	}
	return 0
}

// wsl runs the system's own wsl.exe (never one found on the PATH).
func wsl(timeout time.Duration, args ...string) (string, error) {
	exe := filepath.Join(os.Getenv("SystemRoot"), "System32", "wsl.exe")
	if _, err := os.Stat(exe); err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.Env = append(os.Environ(), "WSL_UTF8=1")
	hideWindow(cmd)
	out, err := cmd.Output()
	// Older WSL builds ignore WSL_UTF8 and print UTF-16: the names are ASCII either way.
	return strings.ReplaceAll(string(out), "\x00", ""), err
}

// vmDistro names a distro that is already running (asking a stopped one would start it). Every
// WSL2 distro shares one VM and one kernel, so any of them reads and reclaims the same memory;
// Docker Desktop's is preferred because it stays up as long as Docker does.
func vmDistro() string {
	out, err := wsl(5*time.Second, "--list", "--running", "--quiet")
	if err != nil {
		return ""
	}
	first := ""
	for _, n := range strings.Fields(out) {
		if n == "docker-desktop" {
			return n
		}
		if first == "" {
			first = n
		}
	}
	return first
}

func vmGuest() (name, meminfo string, ok bool) {
	if name = vmDistro(); name == "" {
		return "", "", false
	}
	out, err := wsl(5*time.Second, "-d", name, "-u", "root", "-e", "cat", "/proc/meminfo")
	return name, out, err == nil && strings.Contains(out, "MemTotal")
}

func vmReclaim(name string) error {
	if name == "" {
		name = vmDistro() // the guest's numbers weren't read: any running distro reaches the same VM
	}
	if name == "" {
		return errors.New("no running WSL distro")
	}
	// Page cache only (1): dropping dentries and inodes too would cost a running build more than
	// it returns. Compaction gathers the freed pages into blocks WSL hands back to Windows.
	_, err := wsl(90*time.Second, "-d", name, "-u", "root", "-e", "sh", "-c",
		"echo 1 > /proc/sys/vm/drop_caches && { echo 1 > /proc/sys/vm/compact_memory; } 2>/dev/null; true")
	return err
}

// volume is the drive a path is on ("C:\").
func volume(abs string) string {
	// The volume the path is really on: a second disk mounted as a folder (C:\AgentStorage) is
	// its own volume, not C: (review 11/20). Asked for the nearest folder that exists.
	p := abs
	for {
		if _, err := os.Stat(p); err == nil || filepath.Dir(p) == p {
			break
		}
		p = filepath.Dir(p)
	}
	if name, err := windows.UTF16PtrFromString(p); err == nil {
		buf := make([]uint16, windows.MAX_LONG_PATH)
		if windows.GetVolumePathName(name, &buf[0], uint32(len(buf))) == nil {
			if v := windows.UTF16ToString(buf); len(v) >= 2 {
				return strings.ToUpper(v[:1]) + v[1:] // "C:\" as before for a plain drive
			}
		}
	}
	return strings.ToUpper(filepath.VolumeName(abs)) + `\`
}

// VMCPUSeconds is the CPU time (user + kernel, seconds) the WSL2 / Hyper-V VM worker processes have
// used: the work running inside the VM, which no Windows process tree shows.
func VMCPUSeconds() float64 {
	size := uint32(1 << 20)
	for try := 0; try < 4; try++ {
		buf := make([]byte, size)
		var need uint32
		err := windows.NtQuerySystemInformation(windows.SystemProcessInformation, unsafe.Pointer(&buf[0]), size, &need)
		if err != nil {
			if need <= size {
				return 0
			}
			size = need + 1<<16
			continue
		}
		var total int64
		for off := uint32(0); int(off)+int(unsafe.Sizeof(windows.SYSTEM_PROCESS_INFORMATION{})) <= len(buf); {
			p := (*windows.SYSTEM_PROCESS_INFORMATION)(unsafe.Pointer(&buf[off]))
			if strings.HasPrefix(strings.ToLower(p.ImageName.String()), "vmmem") {
				total += p.UserTime + p.KernelTime
			}
			if p.NextEntryOffset == 0 {
				break
			}
			off += p.NextEntryOffset
		}
		return float64(total) / 1e7 // 100 ns units
	}
	return 0
}

// WSLJob stops, continues, kills or pins the Linux processes of job id in every running WSL
// distro (Docker Desktop's own excepted: containers are handled through docker). It takes about a
// second per distro: call it from a background worker, never under the daemon's lock.
func WSLJob(id string, action WSLAction, cpus int) error {
	script, err := wslJobScript(id, action, cpus)
	if err != nil {
		return err
	}
	out, err := wsl(5*time.Second, "--list", "--running", "--quiet")
	if err != nil {
		return err
	}
	var last error
	for _, d := range strings.Fields(out) {
		if strings.HasPrefix(d, "docker-desktop") {
			continue
		}
		if _, err := wsl(20*time.Second, "-d", d, "-u", "root", "-e", "sh", "-c", script); err != nil {
			last = err
		}
	}
	return last
}

// PageReads is the pages Windows has read from disk to resolve hard faults since boot
// (SYSTEM_PERFORMANCE_INFORMATION.PageReadCount, "Memory\\Pages Input/sec" as a counter).
func PageReads() (uint64, bool) {
	if faked() {
		return 0, false // a scripted machine: a busy test runner's own paging isn't part of the script
	}
	buf := make([]byte, 1024)
	var need uint32
	if err := windows.NtQuerySystemInformation(2, unsafe.Pointer(&buf[0]), uint32(len(buf)), &need); err != nil { // SystemPerformanceInformation
		return 0, false
	}
	return uint64(*(*uint32)(unsafe.Pointer(&buf[80]))), true // PageReadCount
}

var (
	getProcessMemoryInfo = windows.NewLazySystemDLL("psapi.dll").NewProc("GetProcessMemoryInfo")
	isHungAppWindow      = user32.NewProc("IsHungAppWindow")
)

const (
	quotaHardMaxEnable  = 0x4 // QUOTA_LIMITS_HARDWS_MAX_ENABLE
	quotaHardMinDisable = 0x2 // QUOTA_LIMITS_HARDWS_MIN_DISABLE
	quotaHardMaxDisable = 0x8 // QUOTA_LIMITS_HARDWS_MAX_DISABLE
	squeezeFloorBytes   = 256 << 20
)

// Squeeze caps a running process's working set (a hard maximum) at factor of what it holds now,
// never under 256 MB. It keeps running: Windows pages its own memory in and out instead of the
// human's programs' (12/20, Josh: "it shouldn't be stopping what an agent is trying to do"). It
// returns the new cap in bytes.
func Squeeze(pid int, factor float64) (uint64, error) {
	if err := guard(pid); err != nil {
		return 0, err
	}
	h, err := open(pid, windows.PROCESS_SET_QUOTA|windows.PROCESS_QUERY_INFORMATION|windows.PROCESS_VM_READ)
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(h)
	pmc := processMemoryCounters(h)
	if pmc == nil {
		return 0, fmt.Errorf("can't read pid %d's memory", pid)
	}
	ws := uint64(pmc[pmcWorkingSet])
	limit := max(uint64(squeezeFloorBytes), uint64(float64(ws)*factor))
	if limit >= ws && ws > squeezeFloorBytes {
		limit = ws
	}
	if r, _, e := setProcessWorkingSetSizeEx.Call(uintptr(h), 1<<20, uintptr(limit), quotaHardMaxEnable|quotaHardMinDisable); r == 0 {
		return 0, e
	}
	return limit, nil
}

// Unsqueeze lifts a Squeeze cap: the process may grow again.
func Unsqueeze(pid int) error {
	if err := guard(pid); err != nil {
		return err
	}
	h, err := open(pid, windows.PROCESS_SET_QUOTA|windows.PROCESS_QUERY_INFORMATION)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	// A large soft maximum: a small one (Windows' default 1.4 MB) would trim the whole process.
	most := uintptr(16 << 30)
	if v, err := mem.VirtualMemory(); err == nil && v.Total > 0 {
		most = uintptr(v.Total)
	}
	if r, _, e := setProcessWorkingSetSizeEx.Call(uintptr(h), 200<<10, most, quotaHardMaxDisable|quotaHardMinDisable); r == 0 {
		return e
	}
	return nil
}

// ForegroundHung: the window the human is using has stopped responding (IsHungAppWindow: no input
// handled for 5 s). The sign that their programs, not only jobs, are stalling.
func ForegroundHung() bool {
	w, _, _ := getForegroundWindow.Call()
	if w == 0 {
		return false
	}
	r, _, _ := isHungAppWindow.Call(w)
	return r != 0
}

var isProcessInJob = kernel32.NewProc("IsProcessInJob")

// InJob says whether process pid is in any Job Object. A guard in one dies when whoever owns it
// closes it (an agent's shell, a finished job's runner), and takes every runner it started along
// (12/20 17:33-17:38: three queued detached jobs vanished with their guard).
func InJob(pid int) bool {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	var in int32
	if r, _, _ := isProcessInJob.Call(uintptr(h), 0, uintptr(unsafe.Pointer(&in))); r == 0 {
		return false
	}
	return in != 0
}

// StartOutsideJobs starts a command line through WMI (Win32_Process.Create): its parent is the
// WMI host, outside every Job Object, and it gets a hidden console of its own (ShowWindow 0). It
// starts with the user's default environment and dir as its folder.
func StartOutsideJobs(cmdline, dir string) error {
	script := `$si = New-CimInstance -ClassName Win32_ProcessStartup -ClientOnly -Property @{ShowWindow=[uint16]0}; ` +
		`$r = Invoke-CimMethod -ClassName Win32_Process -MethodName Create -Arguments @{CommandLine=$env:FF_WMI_CMD; CurrentDirectory=$env:FF_WMI_DIR; ProcessStartupInformation=$si}; ` +
		`exit [int]$r.ReturnValue`
	cmd := exec.Command(filepath.Join(os.Getenv("SystemRoot"), "System32", "WindowsPowerShell", "v1.0", "powershell.exe"),
		"-NoProfile", "-NonInteractive", "-Command", script)
	cmd.Env = append(os.Environ(), "FF_WMI_CMD="+cmdline, "FF_WMI_DIR="+dir)
	hideWindow(cmd)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("WMI start: %v %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// PrivateGB is the private commit (PrivateUsage) of the given processes, in GB: what they hold
// against Windows' commit limit, paged out or not. A suspended job's working set is ~0 while this
// stays (12/20 18:50: 8.05 GB).
func PrivateGB(pids []int) float64 {
	total := 0.0
	for _, pid := range pids {
		if guard(pid) != nil {
			continue
		}
		h, err := open(pid, windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.PROCESS_VM_READ)
		if err != nil {
			continue
		}
		if pmc := processMemoryCounters(h); pmc != nil {
			total += float64(pmc[pmcPrivate]) / (1 << 30)
		}
		windows.CloseHandle(h)
	}
	return total
}

// PROCESS_MEMORY_COUNTERS_EX on 64-bit Windows as 10 words: cb and PageFaultCount (two DWORDs) share
// word 0, then PeakWorkingSetSize, WorkingSetSize, the four pool quotas, PagefileUsage,
// PeakPagefileUsage, PrivateUsage. (12/20: reading word 3 as the working set capped every squeezed
// process at the 256 MB floor; a 11-word buffer made the call fail.)
const (
	pmcWorkingSet = 2
	pmcPrivate    = 9
)

func processMemoryCounters(h windows.Handle) *[10]uintptr {
	var pmc [10]uintptr
	if unsafe.Sizeof(pmc) != 80 {
		return nil // 32-bit: a different layout, not supported here
	}
	pmc[0] = 80 // cb (low DWORD); PageFaultCount (high) is written by the call
	if r, _, _ := getProcessMemoryInfo.Call(uintptr(h), uintptr(unsafe.Pointer(&pmc[0])), 80); r == 0 {
		return nil
	}
	return &pmc
}

// TrimSelf empties this process's own working set (an idle helper, such as an agent's MCP server,
// gives its pages back; they return if it is used again).
func TrimSelf() {
	_, _, _ = setProcessWorkingSetSizeEx.Call(uintptr(windows.CurrentProcess()), ^uintptr(0), ^uintptr(0), 0)
}
