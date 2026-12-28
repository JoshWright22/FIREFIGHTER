package daemon

// History: a minute-by-minute record of who used the machine, for the view page (Josh 12/25: "it
// needs to make a visualization so I can better see how my pc is utilized by agents"). One line per
// minute is appended to <home>/history.ndjson and the last day is kept; nothing leaves this PC.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/JoshWright22/firefighter/internal/config"
	"github.com/JoshWright22/firefighter/internal/sysinfo"
)

// historyKeep is how much history is kept, in minutes (one day).
const historyKeep = 24 * 60

// Sample is one minute of the machine: what each owner used on average, the human's reserve, and
// where every open job stood. Owners are "you" (the human and every program that isn't a job),
// "outside" (heavy agent work firefighter found running outside it and adopted) and project names.
type Sample struct {
	T     int64              `json:"t"` // unix minute
	User  string             `json:"u"` // the human's state: away | active | game | ...
	CPUs  float64            `json:"cpus"`
	RAM   float64            `json:"ram_gb"`
	VRAM  float64            `json:"vram_gb"`
	CPU   map[string]float64 `json:"cpu,omitempty"`   // owner -> CPUs busy
	Mem   map[string]float64 `json:"ram,omitempty"`   // owner -> GB of RAM
	VMem  map[string]float64 `json:"vram,omitempty"`  // owner -> GB of VRAM
	GPU   map[string]float64 `json:"gpu,omitempty"`   // owner -> % of the GPU
	Res   [3]float64         `json:"res"`             // reserve kept for the human: CPUs, RAM GB, VRAM GB
	Wait  [2]int             `json:"wait"`            // jobs waiting at the minute's end: GPU, CPU
	Idle  [2]float64         `json:"idle"`            // seconds of the minute the GPU, CPU sat idle with jobs waiting for it
	Pages float64            `json:"pages,omitempty"` // seconds of the minute Windows was paging hard
	Jobs  []Mark             `json:"jobs,omitempty"`
	// Out: RAM agents' own programs held outside every job, by project (in Mem as "outside").
	Out map[string]float64 `json:"out,omitempty"`
}

// Mark is where one job stood at a minute's end. W (why) is sent only when it changed since the
// job's previous mark: the page carries it forward.
type Mark struct {
	ID string `json:"id"`
	P  string `json:"p,omitempty"` // project
	N  string `json:"n,omitempty"` // name
	S  string `json:"s"`           // waiting | starting | running | paused
	G  bool   `json:"g,omitempty"` // a GPU job
	W  string `json:"w,omitempty"`
}

// histAcc sums the current minute, weighted by tick length.
type histAcc struct {
	minute           int64
	dt               float64
	cpu, mem, vm, gp map[string]float64
	out              map[string]float64
	res              [3]float64
	idle             [2]float64
	pages            float64
	cpus, ram, vram  float64
}

func historyPath() string { return filepath.Join(config.Home(), "history.ndjson") }

// readHistory gives f each line of the kept history (the last day of it) and its minute. The guard
// holds none of it: a day is megabytes in memory, and only an open view page asks for it.
func readHistory(now time.Time, f func(minute int64, line []byte)) error {
	file, err := os.Open(historyPath())
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	defer file.Close()
	since := now.Unix()/60 - historyKeep
	sc := bufio.NewScanner(file)
	sc.Buffer(make([]byte, 1<<14), 1<<22)
	for sc.Scan() {
		if m := lineMinute(sc.Bytes()); m > since {
			f(m, sc.Bytes())
		}
	}
	return sc.Err()
}

// lineMinute is the minute a history line is for, without decoding the rest of it (0: not a line of
// ours). t is a Sample's first field.
func lineMinute(line []byte) int64 {
	rest, ok := bytes.CutPrefix(line, []byte(`{"t":`))
	if !ok || !bytes.HasSuffix(line, []byte("}")) { // cut short by a crash
		return 0
	}
	var m int64
	for _, c := range rest {
		if c < '0' || c > '9' {
			break
		}
		m = m*10 + int64(c-'0')
	}
	return m
}

// trimHistory cuts the file back to what is kept (it only grows by appends otherwise).
func trimHistory(now time.Time) error {
	tmp := historyPath() + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	w := bufio.NewWriterSize(f, 1<<14)
	err = readHistory(now, func(_ int64, line []byte) {
		_, _ = w.Write(line) // a bufio.Writer keeps its first error: Flush returns it
		_ = w.WriteByte('\n')
	})
	if ferr := w.Flush(); err == nil {
		err = ferr
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp, historyPath())
}

func appendHistory(s Sample) error {
	line, err := json.Marshal(s)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(historyPath(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(append(line, '\n'))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// owner is who a job's use is shown under.
func owner(j *job) string {
	switch {
	case j.adopted:
		return "outside"
	case j.Project == "":
		return "default"
	}
	return j.Project
}

// sampleHistory adds this tick to the current minute and, when a minute ends, records it.
func (d *Daemon) sampleHistory(now time.Time, dt float64) {
	if !d.histLoaded {
		d.histLoaded = true
		if err := trimHistory(now); err != nil {
			logf("history: %v", err)
		}
		d.histAppended = 0
	}
	if dt <= 0 || dt > 30 {
		return
	}
	m := now.Unix() / 60
	a := &d.histAcc
	if a.minute != m {
		if a.minute != 0 && a.dt > 0 {
			d.recordMinute(now)
		}
		*a = histAcc{minute: m, cpu: map[string]float64{}, mem: map[string]float64{}, vm: map[string]float64{}, gp: map[string]float64{}, out: map[string]float64{}}
	}
	a.dt += dt
	var jc, jm, jv, jg float64
	for _, j := range d.jobs {
		if j.State != "running" {
			continue
		}
		o := owner(j)
		a.cpu[o] += j.cpuNow * dt
		a.mem[o] += j.ramGB * dt
		a.vm[o] += j.vramGB * dt
		a.gp[o] += j.gpuUtil * dt
		jc, jm, jv, jg = jc+j.cpuNow, jm+j.ramGB, jv+j.vramGB, jg+j.gpuUtil
	}
	vt, vu := d.snap.VRAMTotal()
	a.cpu["you"] += math.Max(0, d.snap.CPUBusy-jc) * dt
	progs := 0.0
	for p, gb := range d.agentProgs {
		a.out[p] += gb * dt
		progs += gb
	}
	a.mem["outside"] += progs * dt
	a.mem["you"] += math.Max(0, d.snap.RAMTotalGB-d.snap.RAMAvailGB-jm-progs) * dt
	a.vm["you"] += math.Max(0, vu-jv) * dt
	a.gp["you"] += math.Max(0, d.snap.GPUUtil()-jg) * dt
	a.cpus, a.ram, a.vram = float64(d.snap.CPUs), d.snap.RAMTotalGB, vt
	a.res[0] += d.res.CPUs * dt
	a.res[1] += d.ramFloor() * dt
	a.res[2] += d.res.VRAMGB * dt
	for i, k := range []string{"gpu", "cpu"} {
		if u := d.st.Util[k]; u != nil && u.IdleNow {
			a.idle[i] += dt
		}
	}
	if d.paging() {
		a.pages += dt
	}
}

// recordMinute closes the current minute: averages, the jobs' marks, one line on disk.
func (d *Daemon) recordMinute(now time.Time) {
	a := &d.histAcc
	avg := func(in map[string]float64, digits float64) map[string]float64 {
		out := map[string]float64{}
		for k, v := range in {
			if v /= a.dt; v >= 0.5/digits {
				out[k] = math.Round(v*digits) / digits
			}
		}
		return out
	}
	s := Sample{T: a.minute, User: d.user, CPUs: a.cpus, RAM: round1(a.ram), VRAM: round1(a.vram),
		CPU: avg(a.cpu, 10), Mem: avg(a.mem, 10), VMem: avg(a.vm, 10), GPU: avg(a.gp, 1), Out: avg(a.out, 10)}
	for i := range a.res {
		s.Res[i] = round1(a.res[i] / a.dt)
	}
	for i := range a.idle {
		s.Idle[i] = math.Round(a.idle[i])
	}
	s.Pages = math.Round(a.pages)
	if d.lastWhy == nil {
		d.lastWhy = map[string]string{}
	}
	seen := map[string]bool{}
	for _, j := range d.jobs {
		st := ""
		why := ""
		switch {
		case j.State == "waiting":
			st, why = "waiting", d.blocker(j)
			if j.GPU {
				s.Wait[0]++
			} else {
				s.Wait[1]++
			}
		case j.State == "granted":
			st = "starting"
		case j.State == "running" && (!j.suspended.IsZero() || !j.pausedAt.IsZero()):
			st, why = "paused", j.reason
		case j.State == "running":
			st = "running"
		default:
			continue
		}
		seen[j.ID] = true
		mk := Mark{ID: j.ID, P: j.Project, N: j.Name, S: st, G: j.GPU}
		if why != d.lastWhy[j.ID] {
			mk.W, d.lastWhy[j.ID] = why, why
			if why == "" {
				mk.W = "-" // cleared
			}
		}
		s.Jobs = append(s.Jobs, mk)
	}
	for id := range d.lastWhy {
		if !seen[id] {
			delete(d.lastWhy, id)
		}
	}
	sort.Slice(s.Jobs, func(x, y int) bool { return s.Jobs[x].ID < s.Jobs[y].ID })
	d.histAppended++
	err := appendHistory(s)
	if err == nil && d.histAppended > historyKeep { // once a day the file is cut back to the last day
		err, d.histAppended = trimHistory(now), 0
	}
	if err != nil && now.Sub(d.histErrAt) > time.Hour {
		d.histErrAt = now
		logf("history: %v", err)
	}
}

// historySince is the kept history from the given time on, with every job's reason filled in on
// its first mark (the page starts in the middle of the day).
func (d *Daemon) historySince(since time.Time) []Sample {
	m := since.Unix() / 60
	why := map[string]string{}
	var out []Sample
	err := readHistory(time.Now(), func(at int64, line []byte) {
		if at < m && !bytes.Contains(line, []byte(`"w":`)) {
			return // no reason to carry forward
		}
		var s Sample
		if json.Unmarshal(line, &s) != nil {
			return
		}
		if at < m {
			for _, mk := range s.Jobs {
				if mk.W != "" {
					why[mk.ID] = mk.W
				}
			}
			return
		}
		if len(out) == 0 {
			for i := range s.Jobs {
				if s.Jobs[i].W == "" {
					s.Jobs[i].W = why[s.Jobs[i].ID]
				}
			}
		}
		out = append(out, s)
	})
	if err != nil {
		logf("history: %v", err)
	}
	return out
}

// agentRoot is an agent CLI session, as last seen: its start and the project it works in.
type agentRoot struct {
	created int64
	project string
}

// refreshAgentPrograms measures, every 30 s and outside the lock, the RAM agents' own programs hold
// outside every job: the CLIs, their MCP servers, browsers and tools (12/25: an apply bot's headless
// Chrome, 40 processes and 2.5 GB since 8 AM, showed as the human's own use). It changes no rule:
// it is what the view and status show apart from the human's apps.
func (d *Daemon) refreshAgentPrograms(now time.Time, c config.Config, governed map[int]bool) {
	if now.Sub(d.agentProgAt) < 30*time.Second {
		return
	}
	d.agentProgAt = now
	if d.agentRoots == nil {
		d.agentRoots = map[int]agentRoot{}
	}
	by := map[string]float64{}
	seen := map[int]bool{}
	for _, p := range sysinfo.AgentPrograms(c.Guard.AgentParents) {
		if governed[p.PID] {
			continue
		}
		r, ok := d.agentRoots[p.Root]
		if !ok || r.created != p.RootCreated {
			r = agentRoot{created: p.RootCreated, project: "unmanaged"}
			if cwd := sysinfo.Cwd(p.Root); cwd != "" {
				r.project = cleanText(projectOf(cwd), 100)
			}
			d.agentRoots[p.Root] = r
		}
		seen[p.Root] = true
		by[r.project] += p.GB
	}
	for pid := range d.agentRoots {
		if !seen[pid] {
			delete(d.agentRoots, pid)
		}
	}
	d.mu.Lock()
	d.agentProgs = by
	d.mu.Unlock()
}
