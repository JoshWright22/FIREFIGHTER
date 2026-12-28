// Package sysinfo reads the machine (CPU, RAM, GPU, the human's input and foreground) and applies
// controls to job processes, on Windows, macOS and Linux. Everything not launched by firefighter,
// including Docker containers, Kubernetes pods, games and the user's own apps, shows up here as
// non-job load and is protected by the reserve.
package sysinfo

import (
	"context"
	"encoding/csv"
	"fmt"
	psnet "github.com/shirou/gopsutil/v4/net"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/mem"
	"github.com/shirou/gopsutil/v4/process"
)

type GPU struct {
	Index   int     `json:"index"`
	Name    string  `json:"name"`
	Util    float64 `json:"util"`
	VRAMGB  float64 `json:"vram_gb"`
	UsedGB  float64 `json:"used_gb"`
	Vendor  string  `json:"vendor"`
	PerProc bool    `json:"-"`
	Watts   float64 `json:"watts,omitempty"`       // board power draw (NVIDIA), 0 if unknown
	LimitW  float64 `json:"power_limit,omitempty"` // board power limit (NVIDIA), 0 if unknown
}

type ProcGPU struct {
	Util   float64 // percent of the GPU this process's engines used
	Util3D float64 // of that, the 3D (graphics) engine: games and video, not CUDA compute
	// UtilMedia: of Util, the video encode/decode/processing engines (NVENC, NVDEC, Quick Sync):
	// separate hardware blocks that don't compete with CUDA. A recorder or a video call uses them.
	UtilMedia float64
	VRAMGB    float64 // dedicated VRAM held
	// compete: engines that share what a GPU job needs (3D, compute, copy, ...), capped at 100.
	compete    float64
	competeSet bool
}

// Compete is the share of the GPU this process takes from compute work: every engine but the
// media ones. Readings that don't split engines (Linux, scripted) count all of Util.
func (g ProcGPU) Compete() float64 {
	if g.competeSet {
		return g.compete
	}
	return math.Max(0, g.Util-g.UtilMedia)
}

// AddEngine adds one engine's utilization (a Windows "GPU Engine" counter instance such as
// pid_1_luid_..._eng_5_engtype_VideoEncode) to the process's totals.
func (g *ProcGPU) AddEngine(instance string, v float64) {
	eng := strings.ToLower(instance)
	if k := strings.LastIndex(eng, "engtype_"); k >= 0 {
		eng = eng[k+8:]
	} else {
		eng = ""
	}
	g.Util = min(100, g.Util+v)
	switch {
	case eng == "3d":
		g.Util3D = min(100, g.Util3D+v)
	case MediaEngine(eng):
		g.UtilMedia = min(100, g.UtilMedia+v)
		g.competeSet = true
		return
	}
	g.compete = min(100, g.compete+v)
	g.competeSet = true
}

// MediaEngine says whether a GPU engine type is a fixed-function video block (encode, decode,
// processing, JPEG): work on it doesn't slow CUDA or 3D.
func MediaEngine(engtype string) bool {
	e := strings.ToLower(engtype)
	for _, m := range []string{"video", "codec", "encode", "decode", "jpeg", "nvenc", "nvdec", "ofa", "opticalflow"} {
		if strings.Contains(e, m) {
			return true
		}
	}
	return false
}

type Snapshot struct {
	Time       time.Time
	CPUs       int
	CPUBusy    float64   // logical CPUs busy, machine-wide
	CoreBusy   []float64 // each logical CPU's busy fraction (0-1), by number; nil where unknown
	RAMTotalGB float64
	RAMAvailGB float64
	// Windows commit: what programs have been promised (RAM + pagefile). 0 where unknown. Near the
	// limit, Windows grows the pagefile and pages; past it, allocations fail.
	CommitLimitGB float64
	CommitUsedGB  float64
	CommitMaxGB   float64 // the most the limit can grow to (RAM + the page files' maximum); 0 unknown
	NetMbps       float64 // network throughput, received + sent, all non-loopback interfaces (megabits/s)
	GPUs          []GPU
	ProcGPU       map[int]ProcGPU
	Idle          float64 // seconds since the human's last input; -1 unknown
	Foreground    string  // process name of a fullscreen foreground window, "" if none
	// ForegroundApp is the process that owns the focused window ("" where unknown).
	ForegroundApp string
	// ProcUtilKnown: per-process GPU utilization is measured (Windows GPU counters). Without it
	// (Linux nvidia-smi gives VRAM only) VRAM held is the only sign of foreign GPU work.
	ProcUtilKnown bool
}

// MaxFreeVRAM is the most VRAM free on any single GPU (a job can't span cards), and that card's size.
func (s Snapshot) MaxFreeVRAM() (free, total float64) {
	for i, g := range s.GPUs {
		if f := g.VRAMGB - g.UsedGB; i == 0 || f > free {
			free, total = f, g.VRAMGB
		}
	}
	return
}

func (s Snapshot) VRAMTotal() (total, used float64) {
	for _, g := range s.GPUs {
		total += g.VRAMGB
		used += g.UsedGB
	}
	return
}

func (s Snapshot) GPUUtil() float64 {
	m := 0.0
	for _, g := range s.GPUs {
		if g.Util > m {
			m = g.Util
		}
	}
	return m
}

// Reader keeps state between samples (CPU deltas, Windows PDH queries).
type Reader struct {
	gpu      []GPU
	gpuAt    time.Time
	procGPU  map[int]ProcGPU
	procAt   time.Time
	idle     float64
	idleAt   time.Time
	netBytes uint64
	netAt    time.Time
	platform *platformReader
}

func NewReader() *Reader { return &Reader{platform: newPlatformReader()} }

// Read samples the machine. GPU vendor tools are slow, so they refresh at most every 2 s.
func (r *Reader) Read() Snapshot {
	s := Snapshot{Time: time.Now(), CPUs: logicalCPUs(), Idle: -1}
	if p, err := cpu.Percent(0, true); err == nil && len(p) > 0 {
		for _, v := range p {
			// A first sample (no interval yet) can be NaN on macOS: a NaN here reached the CPU
			// reserve and the bill, and no reply could be encoded (CI 2026-11-22).
			if math.IsNaN(v) || math.IsInf(v, 0) {
				v = 0
			}
			v = math.Max(0, math.Min(100, v))
			s.CoreBusy = append(s.CoreBusy, v/100)
			s.CPUBusy += v / 100
		}
	} else if p, err := cpu.Percent(0, false); err == nil && len(p) > 0 {
		s.CPUBusy = p[0] / 100 * float64(s.CPUs)
	}
	if v, err := mem.VirtualMemory(); err == nil {
		s.RAMTotalGB = gb(v.Total)
		s.RAMAvailGB = gb(v.Available)
	}
	s.CommitLimitGB, s.CommitUsedGB, s.CommitMaxGB = commit()
	if c, err := psnet.IOCounters(true); err == nil {
		var total uint64
		for _, n := range c {
			if virtualIface(n.Name) {
				continue
			}
			total += n.BytesRecv + n.BytesSent
		}
		if dt := time.Since(r.netAt).Seconds(); !r.netAt.IsZero() && dt > 0 && total >= r.netBytes {
			s.NetMbps = float64(total-r.netBytes) * 8 / 1e6 / dt
		}
		r.netBytes, r.netAt = total, time.Now()
	}
	if time.Since(r.gpuAt) > 2*time.Second {
		r.gpu = r.readGPUs()
		r.gpuAt = time.Now()
	}
	s.GPUs = r.gpu
	s.ProcGPU = r.platform.procGPU()
	s.ProcUtilKnown = len(s.ProcGPU) > 0
	if !s.ProcUtilKnown {
		// nvidia-smi is a process spawn: refresh it with the GPU list, not every tick.
		if time.Since(r.procAt) > 2*time.Second {
			r.procGPU, r.procAt = nvidiaProcs(), time.Now()
		}
		s.ProcGPU = r.procGPU
	}
	// Idle time spawns helpers on Linux (gdbus, xprintidle): once a second is plenty; between
	// samples it advances with the clock.
	if since := time.Since(r.idleAt); since > time.Second {
		r.idle, r.idleAt = idleSeconds(), time.Now()
		s.Idle = r.idle
	} else if r.idle >= 0 {
		s.Idle = r.idle + since.Seconds()
	} else {
		s.Idle = r.idle
	}
	s.Foreground = foregroundFullscreen()
	s.ForegroundApp = foregroundApp()
	applyFake(&s)
	return s
}

// applyFake overlays FIREFIGHTER_FAKE_FILE (JSON) on a sample, so tests on headless VMs can
// script the human (idle time, a fullscreen game), memory pressure and a GPU.
func applyFake(s *Snapshot) {
	f := readFake()
	if f == nil {
		return
	}
	if f.Idle != nil {
		s.Idle = *f.Idle
	}
	if f.Foreground != nil {
		s.Foreground = *f.Foreground
	}
	if f.RAMAvailGB != nil {
		s.RAMAvailGB = *f.RAMAvailGB
	}
	if f.CommitFree != nil {
		s.CommitLimitGB, s.CommitUsedGB, s.CommitMaxGB = 100, 100-*f.CommitFree, 100
		if f.CommitGrow != nil {
			s.CommitMaxGB += *f.CommitGrow
		}
	}
	if f.NetMbps != nil {
		s.NetMbps = *f.NetMbps
	}
	if f.GPUs != nil {
		s.GPUs = f.GPUs
		s.ProcGPU = map[int]ProcGPU{} // a scripted GPU has no real processes on it
		s.ProcUtilKnown = true
	}
	if f.Foreground != nil {
		s.ForegroundApp = *f.Foreground
	}
}

func gb(b uint64) float64 { return float64(b) / (1 << 30) }

func run(timeout time.Duration, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	hideWindow(cmd)
	out, err := cmd.Output()
	return string(out), err
}

// readGPUs lists every GPU from every vendor: NVIDIA (nvidia-smi), AMD (rocm-smi, or the amdgpu
// driver's sysfs files on Linux), and on Windows any other discrete adapter (DXGI). Index is the
// vendor's own device number (what CUDA_VISIBLE_DEVICES / HIP_VISIBLE_DEVICES mean), so a job can
// be pinned to the card it was admitted on.
func (r *Reader) readGPUs() []GPU {
	gs := nvidiaGPUs()
	amd := amdGPUs()
	if len(amd) == 0 {
		amd = sysfsAMD()
	}
	gs = append(gs, amd...)
	have := map[string]bool{}
	for _, g := range gs {
		have[g.Vendor] = true
	}
	gs = append(gs, r.platform.gpus(have)...)
	for i := range gs {
		gs[i].PerProc = runtime.GOOS == "windows" || gs[i].Vendor == "nvidia"
	}
	// One order whatever answered (a missed nvidia-smi reading falls back to DXGI's display
	// order): by vendor, then the vendor's own device number.
	rank := map[string]int{"nvidia": 0, "amd": 1, "intel": 2}
	sort.SliceStable(gs, func(a, b int) bool {
		ra, ok := rank[gs[a].Vendor]
		if !ok {
			ra = 3
		}
		rb, ok := rank[gs[b].Vendor]
		if !ok {
			rb = 3
		}
		if ra != rb {
			return ra < rb
		}
		return gs[a].Index < gs[b].Index
	})
	return gs
}

func nvidiaGPUs() []GPU {
	out, err := run(5*time.Second, "nvidia-smi", "--query-gpu=index,name,utilization.gpu,memory.total,memory.used,power.draw,power.limit", "--format=csv,noheader,nounits")
	if err != nil {
		return nil
	}
	rows, _ := csv.NewReader(strings.NewReader(out)).ReadAll()
	var gs []GPU
	for _, r := range rows {
		if len(r) < 5 {
			continue
		}
		g := GPU{Vendor: "nvidia", Name: strings.TrimSpace(r[1])}
		g.Index, _ = strconv.Atoi(strings.TrimSpace(r[0]))
		g.Util = num(r[2])
		g.VRAMGB = num(r[3]) / 1024
		g.UsedGB = num(r[4]) / 1024
		if len(r) >= 7 { // "[N/A]" where the card doesn't report power: 0
			g.Watts, g.LimitW = num(r[5]), num(r[6])
		}
		gs = append(gs, g)
	}
	return gs
}

// nvidiaProcs gives per-process VRAM where the driver reports it (Linux; Windows WDDM reports N/A,
// so Windows uses its own GPU performance counters instead).
func nvidiaProcs() map[int]ProcGPU {
	out, err := run(5*time.Second, "nvidia-smi", "--query-compute-apps=pid,used_memory", "--format=csv,noheader,nounits")
	m := map[int]ProcGPU{}
	if err != nil {
		return m
	}
	rows, _ := csv.NewReader(strings.NewReader(out)).ReadAll()
	for _, r := range rows {
		if len(r) < 2 {
			continue
		}
		pid, err := strconv.Atoi(strings.TrimSpace(r[0]))
		if err != nil {
			continue
		}
		p := m[pid]
		p.VRAMGB += num(r[1]) / 1024
		m[pid] = p
	}
	return m
}

var cpuCount int

// logicalCPUs counts every logical CPU, across Windows processor groups (runtime.NumCPU sees only
// the process's group on machines with more than 64).
func logicalCPUs() int {
	if cpuCount == 0 {
		cpuCount = runtime.NumCPU()
		if n, err := cpu.Counts(true); err == nil && n > cpuCount {
			cpuCount = n
		}
	}
	return cpuCount
}

// virtualIface: loopback, VM/container bridges and VPN tunnels carry traffic the physical adapter
// also carries (WSL's vEthernet mirrors Ethernet), so counting them would double it.
func virtualIface(name string) bool {
	l := strings.ToLower(name)
	if l == "lo" || l == "lo0" || strings.HasPrefix(l, "loopback") { // exact: "Local Area Connection" is real
		return true
	}
	for _, p := range []string{"vethernet", "docker", "br-", "veth", "virbr", "vmnet", "vboxnet",
		"virtualbox", "hyper-v", "wsl", "tun", "tap", "utun", "wg", "tailscale", "zt", "isatap", "teredo",
		"bluetooth", "npcap", "awdl", "llw", "anpi", "bridge"} {
		if l == p || strings.HasPrefix(l, p) {
			return true
		}
	}
	return false
}

// sysfsAMD reads the amdgpu driver's files (Linux without ROCm installed).
func sysfsAMD() []GPU {
	if runtime.GOOS != "linux" {
		return nil
	}
	cards, _ := filepath.Glob("/sys/class/drm/card[0-9]*/device")
	sort.Strings(cards)
	var gs []GPU
	seen := map[string]bool{}
	read := func(p string) string { b, _ := os.ReadFile(p); return strings.TrimSpace(string(b)) }
	for _, c := range cards {
		real, _ := filepath.EvalSymlinks(c)
		if seen[real] || read(filepath.Join(c, "vendor")) != "0x1002" {
			continue
		}
		seen[real] = true
		total := num(read(filepath.Join(c, "mem_info_vram_total"))) / (1 << 30)
		if total < 1 {
			continue // an APU's small carve-out: its memory is system RAM
		}
		gs = append(gs, GPU{Index: len(gs), Vendor: "amd", Name: "AMD GPU", VRAMGB: total,
			UsedGB: num(read(filepath.Join(c, "mem_info_vram_used"))) / (1 << 30),
			Util:   num(read(filepath.Join(c, "gpu_busy_percent")))})
	}
	return gs
}

// amdGPUs reads ROCm's rocm-smi (Linux AMD).
func amdGPUs() []GPU {
	out, err := run(5*time.Second, "rocm-smi", "--showuse", "--showmeminfo", "vram", "--csv")
	if err != nil {
		return nil
	}
	rows, _ := csv.NewReader(strings.NewReader(out)).ReadAll()
	if len(rows) < 2 {
		return nil
	}
	col := map[string]int{}
	for i, h := range rows[0] {
		col[strings.ToLower(h)] = i
	}
	var gs []GPU
	for i, r := range rows[1:] {
		g := GPU{Index: i, Vendor: "amd", Name: "AMD GPU"}
		for k, c := range col {
			if c >= len(r) {
				continue
			}
			switch {
			case strings.Contains(k, "gpu use"):
				g.Util = num(r[c])
			case strings.Contains(k, "total memory"):
				g.VRAMGB = num(r[c]) / (1 << 30)
			case strings.Contains(k, "total used memory"):
				g.UsedGB = num(r[c]) / (1 << 30)
			}
		}
		gs = append(gs, g)
	}
	return gs
}

func num(s string) float64 {
	f, _ := strconv.ParseFloat(strings.TrimSpace(s), 64)
	return f
}

// Created is a process's start time (ms since the epoch), 0 if it's gone. A pid plus its start
// time names one process for good: Windows reuses pids quickly.
func Created(pid int) int64 {
	if pid <= 0 {
		return 0
	}
	if t, ok := startTicks(pid); ok {
		return t
	}
	p, err := process.NewProcess(int32(pid))
	if err != nil {
		return 0
	}
	t, _ := p.CreateTime()
	return t
}

// Same reports whether pid is still the process that started at created.
func Same(pid int, created int64) bool {
	return pid > 1 && created != 0 && Alive(pid) && Created(pid) == created
}

// Members walks a job's process tree from its root and returns pid -> start time for every live
// member. A child counts only if it started after its parent (a reused stale parent pid can't
// pull in unrelated programs), and members seen before stay while they live, even after their
// parent exits (orphaned workers still belong to the job). On Windows, the processes in the
// client's own Job Object count too (JobMembers): a parent that exits before it was ever seen
// leaves its children unreachable by parent (12/25: Git's sh runs `sh inner.sh` through a fork
// that exits once the inner sh starts; with containSelf's job no longer allowing breakaway, the
// inner sh stays in the job. 74 of 403 jobs, 18% of their run time, had shown 0 RAM and CPU, their
// use counted as the human's). kids is the process list to walk (Children): one serves every job
// of a pass.
func Members(root int, rootCreated int64, known map[int]int64, client int, kids Kids) map[int]int64 {
	out := map[int]int64{}
	for pid, c := range known {
		if Same(pid, c) {
			out[pid] = c
		}
	}
	if !Same(root, rootCreated) {
		return out
	}
	out[root] = rootCreated
	var walk func(p int, created int64, depth int)
	walk = func(p int, created int64, depth int) {
		if depth > 12 {
			return
		}
		for _, k := range kids.of(p) {
			kc := Created(k) // the same clock as every other identity (start ticks on Linux)
			if kc == 0 || kc < created || (kids.takenMS > 0 && kc > kids.takenMS) {
				continue // gone, a stale parent pid, or a pid reused since the list was taken
			}
			out[k] = kc
			walk(k, kc, depth+1)
		}
	}
	walk(root, rootCreated, 0)
	for _, pid := range JobMembers(client, root) {
		// Only what started with or after the root: the client itself (and anything it started
		// before the job) is in its job too.
		if _, ok := out[pid]; ok || pid == client || pid == os.Getpid() {
			continue
		}
		if c := Created(pid); c != 0 && c >= rootCreated {
			out[pid] = c
		}
	}
	return out
}

// Kids answers which processes a process started.
type Kids struct {
	of      func(pid int) []int
	takenMS int64 // when the list was taken (ms since the epoch), 0: read at each question
}

// childrenNow asks the OS at each question.
func childrenNow(pid int) []int {
	p, err := process.NewProcess(int32(pid))
	if err != nil {
		return nil
	}
	ps, _ := p.Children()
	out := make([]int, 0, len(ps))
	for _, k := range ps {
		out = append(out, int(k.Pid))
	}
	return out
}

func Alive(pid int) bool {
	if pid <= 0 {
		return false
	}
	ok, _ := process.PidExists(int32(pid))
	if !ok {
		return false
	}
	// A killed child that its parent hasn't reaped yet is a zombie: dead for every purpose here.
	if p, err := process.NewProcess(int32(pid)); err == nil {
		if st, err := p.Status(); err == nil {
			for _, s := range st {
				if s == process.Zombie {
					return false
				}
			}
		}
	}
	return true
}

// Usage of a set of pids: each one's CPU seconds so far (kept apart, so a worker that exits doesn't
// read as the whole job going idle), their resident RAM, and the bytes they have written.
func Usage(pids []int) (cpuSeconds map[int]float64, ramGB, writtenGB float64) {
	cpuSeconds = make(map[int]float64, len(pids))
	var parts []ramPart
	for _, pid := range pids {
		p, err := process.NewProcess(int32(pid))
		if err != nil {
			continue
		}
		if t, err := p.Times(); err == nil {
			cpuSeconds[pid] = t.User + t.System
		}
		if m, err := p.MemoryInfo(); err == nil {
			parts = append(parts, splitRAM(pid, m.RSS, m.VMS))
		}
		if io, err := p.IOCounters(); err == nil {
			writtenGB += gb(io.WriteBytes)
		}
	}
	return cpuSeconds, treeRAM(parts), writtenGB
}

// ramPart is one process's resident memory: what is its own, and what it may share with the rest
// of the tree (memory-mapped files, a forked parent's pages).
type ramPart struct{ own, shared float64 }

// treeRAM is a process tree's RAM with shared pages counted once: every process's own part, plus
// the largest shared part. Adding up working sets counted a memory-mapped dataset once per
// DataLoader worker (nanoTSFM 11/23: "24.2 GB" for a run that used about 2 GB + 0.55 GB a worker).
func treeRAM(parts []ramPart) float64 {
	sum, shared := 0.0, 0.0
	for _, p := range parts {
		sum += p.own
		shared = math.Max(shared, p.shared)
	}
	return sum + shared
}

// splitRAM: on Linux, the proportional set size (shared pages split among their sharers: exact);
// on Windows, the working set less what isn't private (private bytes bound what is the process's
// own; the rest of its working set is shared or file-backed); elsewhere, the resident set.
func splitRAM(pid int, rss, vms uint64) ramPart {
	if runtime.GOOS == "linux" {
		if pss, ok := linuxPSS(pid); ok {
			return ramPart{own: pss}
		}
	}
	if runtime.GOOS == "windows" && vms > 0 { // gopsutil: VMS is PagefileUsage, the private bytes
		own := math.Min(float64(rss), float64(vms))
		return ramPart{own: gb(uint64(own)), shared: gb(rss - uint64(own))}
	}
	return ramPart{own: gb(rss)}
}

// linuxPSS reads a process's proportional set size (GB) from /proc/<pid>/smaps_rollup.
func linuxPSS(pid int) (float64, bool) {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/smaps_rollup", pid))
	if err != nil {
		return 0, false
	}
	for _, l := range strings.Split(string(b), "\n") {
		if f := strings.Fields(l); len(f) >= 2 && f[0] == "Pss:" {
			kb, err := strconv.ParseFloat(f[1], 64)
			return kb / (1 << 20), err == nil
		}
	}
	return 0, false
}

// Names returns lowercase process names currently running (for exclusive apps).
func Names() map[string]bool {
	m := map[string]bool{}
	ps, _ := process.Processes()
	for _, p := range ps {
		if n, err := nameOf(p); err == nil {
			m[strings.ToLower(n)] = true
		}
	}
	return m
}

func Name(pid int) string {
	p, err := process.NewProcess(int32(pid))
	if err != nil {
		return ""
	}
	n, _ := nameOf(p)
	return printable(strings.ToLower(n))
}

// invisible: control characters, line/paragraph separators, and the zero-width and bidi format
// characters that can make text read differently than it is.
func invisible(r rune) bool {
	return r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) || r == 0x2028 || r == 0x2029 ||
		(r >= 0x200b && r <= 0x200f) || (r >= 0x202a && r <= 0x202e) || (r >= 0x2060 && r <= 0x2069) || r == 0xfeff
}

// Printable is printable for other packages.
func Printable(s string) string { return printable(s) }

// printable drops control characters: a process may name itself with a newline and a fake line.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if invisible(r) {
			return -1
		}
		return r
	}, s)
}

// Containers lists running Docker containers with their CPU and memory, so the status can say where
// non-job load comes from. Empty when Docker isn't installed or running.
type Container struct {
	Name  string  `json:"name"`
	ID    string  `json:"id"` // short id: a prefix of the full one
	CPU   float64 `json:"cpu_pct"`
	MemGB float64 `json:"mem_gb"`
	// Created: when the container was made (FillCreated), for telling a job's from the human's.
	Created time.Time `json:"-"`
	// Job: its firefighter.job label (FillCreated): the job that started it, proven by the label a
	// job's own script sets from FIREFIGHTER_JOB_ID.
	Job string `json:"-"`
}

// FillCreated sets each container's creation time from `docker inspect` (left zero on error).
func FillCreated(cs []Container) {
	args := []string{"inspect", "--format", `{{.Id}} {{.Created}} {{index .Config.Labels "firefighter.job"}}`}
	for _, c := range cs {
		args = append(args, c.ID)
	}
	out, _ := run(8*time.Second, "docker", args...)
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		job := ""
		if len(f) >= 3 && f[2] != "<no" { // "<no value>" when unlabeled
			job = f[2]
		}
		t, err := time.Parse(time.RFC3339Nano, f[1])
		if err != nil {
			continue
		}
		for i := range cs {
			if cs[i].ID != "" && strings.HasPrefix(f[0], cs[i].ID) {
				cs[i].Created, cs[i].Job = t, job
			}
		}
	}
}

// StartTime is when a process started (zero if unknown).
func StartTime(pid int) time.Time {
	p, err := process.NewProcess(int32(pid))
	if err != nil {
		return time.Time{}
	}
	ms, err := p.CreateTime()
	if err != nil {
		return time.Time{}
	}
	return time.UnixMilli(ms)
}

func Containers() []Container {
	out, err := run(8*time.Second, "docker", "stats", "--no-stream", "--format", "{{.ID}}\t{{.Name}}\t{{.CPUPerc}}\t{{.MemUsage}}")
	if err != nil {
		return nil
	}
	var cs []Container
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.Split(line, "\t")
		if len(f) < 4 {
			continue
		}
		c := Container{ID: f[0], Name: f[1], CPU: num(strings.TrimSuffix(f[2], "%"))}
		c.MemGB = size(strings.TrimSpace(strings.Split(f[3], "/")[0]))
		cs = append(cs, c)
	}
	return cs
}

func size(s string) float64 {
	units := []struct {
		suffix string
		mult   float64
	}{{"GiB", 1}, {"MiB", 1.0 / 1024}, {"KiB", 1.0 / (1 << 20)}, {"GB", 1e9 / (1 << 30)}, {"MB", 1e6 / (1 << 30)}, {"kB", 1e3 / (1 << 30)}, {"B", 1.0 / (1 << 30)}}
	for _, u := range units {
		if strings.HasSuffix(s, u.suffix) {
			return num(strings.TrimSuffix(s, u.suffix)) * u.mult
		}
	}
	return num(s)
}

// CommitFreeGB is the commit left before the limit (-1 where commit isn't measured).
func (s Snapshot) CommitFreeGB() float64 {
	if s.CommitLimitGB <= 0 {
		return -1
	}
	return s.CommitLimitGB - s.CommitUsedGB
}

// CommitRoomGB is the commit that can still be promised once the page file has grown as far as it
// may (-1 where commit isn't measured).
func (s Snapshot) CommitRoomGB() float64 {
	if s.CommitLimitGB <= 0 {
		return -1
	}
	return max(s.CommitLimitGB, s.CommitMaxGB) - s.CommitUsedGB
}

// CommitBackstopGB is the commit limit for one job's tree: half of the most commit this machine can
// give (RAM plus the page files at their largest), never under 80% of RAM or twice what the job
// declared. A backstop against a runaway tree, far above any job that fits here; 0 when unknown.
func CommitBackstopGB(declaredGB float64) float64 {
	limit, _, most := commit()
	ram := 0.0
	if m, err := mem.VirtualMemory(); err == nil {
		ram = float64(m.Total) / (1 << 30)
	}
	if limit <= 0 || ram <= 0 {
		return 0
	}
	return math.Max(0.5*math.Max(limit, most), math.Max(0.8*ram, 2*declaredGB))
}
