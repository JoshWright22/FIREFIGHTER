package daemon

// Job completion, receipts, and learning from finished runs.

import (
	"crypto/sha256"
	"encoding/hex"
	"math"
	"os"
	"strings"
	"time"

	"github.com/JoshWright22/firefighter/internal/policy"
	"github.com/JoshWright22/firefighter/internal/sysinfo"
	"github.com/JoshWright22/firefighter/internal/usage"
)

// finish closes a ticket: learns runtime and peaks, writes the receipt.
func (d *Daemon) finish(id string, exit int, outcome, log string) {
	j := d.jobs[id]
	if j == nil || j.State == "done" {
		return
	}
	delete(d.st.Spawns, id) // its runner's work is over (or cancelled): never started again
	now := time.Now()
	ran := 0.0
	if !j.Started.IsZero() {
		ran = now.Sub(j.Started).Minutes()
	}
	// Learn from any run that was measured. Not "still has pids": the process scan can drop an exited
	// job's pids before its client reports done, and the run was then thrown away (CI, 11/20).
	j.endedOK = outcome == "ok"
	if j.State == "running" && outcome != "lost" && (j.measured || len(j.pids) > 0) {
		h := d.st.History[histKey(j.Ticket)]
		if h == nil {
			h = &History{}
			d.st.History[histKey(j.Ticket)] = h
		}
		worked := j.leaseUsed(now).Minutes()                   // paused, suspended and asleep time isn't runtime
		if j.Minutes > 0 && outcome == "ok" && worked >= 0.5 { // sub-30 s runs say nothing about runtime
			h.Ratios = append(h.Ratios, math.Max(0.05, worked/j.Minutes))
			if len(h.Ratios) > 5 {
				h.Ratios = h.Ratios[len(h.Ratios)-5:]
			}
		}
		h.PeakVRAM = math.Max(h.PeakVRAM*0.9, j.peakVRAM) // slowly forgets old peaks
		h.PeakRAM = math.Max(h.PeakRAM*0.9, j.peakRAM)
		h.Runs++
		h.Last = now
		h.Finished = h.Finished || j.endedOK
		d.learnRun(h, j, now)
	}
	if !j.suspended.IsZero() {
		d.resume(j)
	}
	// Workers that outlive their job (data loaders holding VRAM) would make the next GPU job run
	// out of memory: a finished job's leftovers go with it. Adopted processes are left alone, and so
	// are shared build servers (guard.keep_alive) the human's own builds reuse.
	if !j.adopted && j.State == "running" {
		for p, created := range j.pids {
			if p != j.PID && sysinfo.Same(p, created) && !KeepAlive(d.cfg.Guard.KeepAlive, sysinfo.Name(p)) {
				_ = sysinfo.Kill(p)
			}
		}
		// A container started by `docker run` outlives its CLI when the client is interrupted.
		if j.container != "" && outcome != "ok" && outcome != "failed" {
			d.docker(j.engine, "kill", j.container)
		}
		// One only guessed to be the job's (timing) isn't stopped, but it is never counted as the
		// human's load either: status shows it as this job's leftover.
		if j.ctrSeen != "" {
			if d.leftover == nil {
				d.leftover = map[string]string{}
			}
			for _, c := range d.others {
				if strings.HasPrefix(j.ctrSeen, c.ID) {
					d.leftover[c.ID] = j.Name
				}
			}
		}
	}
	for _, f := range []string{PauseFile(id), PausedFile(id), CheckpointFile(id)} {
		_ = os.Remove(f)
	}
	waited := now.Sub(j.Created).Minutes() - ran
	if j.held != "" {
		j.heldTotal += now.Sub(j.heldAt)
	}
	if j.oom && j.failure == nil && j.charged > 0 { // not when it ran itself out of memory
		// The guard stopped it for the human's RAM and its work is lost: it isn't billed as well.
		d.account(j.Project, now).Refund(d.cfg, j.charged)
		logf("%s: its %.1f machine-minutes are refunded (stopped by the guard for RAM)", j.Name, j.charged)
		j.charged = 0
	}
	rec := &Receipt{ID: id, Project: j.Project, Name: j.Name, Exit: exit, Outcome: outcome, Minutes: round1(ran),
		Declared: j.Minutes, Waited: round1(waited), Charged: round1(j.charged), PeakVRAM: round1(j.peakVRAM),
		PeakRAM: round1(j.peakRAM), Log: log, Ended: now, Requeue: outcome == "evicted",
		Client: j.ClientPID, ClientAt: j.clientAt,
		Held: j.holds, HeldMinutes: round1(j.heldTotal.Minutes()), FreedRAM: round1(j.freedGB), Failure: j.failure}
	if outcome == "evicted" || outcome == "killed" || outcome == "lost" || !j.killedAt.IsZero() {
		rec.Reason = j.reason
	}
	j.receipt = rec
	if d.backoff == nil {
		d.backoff = map[string]backoff{}
	}
	if j.Quick && (j.container != "" || strings.Contains(strings.ToLower(j.Command), "docker")) && d.cfg.Reserve.ReclaimVMCache {
		// A quick look into an image (docker run --rm img ls) reads it into the WSL VM's file cache,
		// GBs no one needs afterwards (11/20: three such reads outside firefighter each held GBs).
		logf("%s: quick container job done; dropping the WSL/Docker VM's file cache", j.Name)
		name := d.vm.Name
		go func() {
			if err := sysinfo.ReclaimVM(name); err != nil {
				logf("RAM: the VM's cache could not be dropped: %v", err)
			}
		}()
	}
	if outcome == "evicted" {
		d.backoff[id] = backoff{n: d.backoff[id].n + 1, at: now, why: j.reason}
	} else {
		delete(d.backoff, id)
	}
	if d.holdsNet(j) {
		last := true
		for _, o := range d.jobs {
			last = last && (o == j || !d.holdsNet(o))
		}
		if last {
			d.netQuietFrom, d.netWasBusy = now, false // measure the human before the next download, starting now
		}
	}
	j.State = "done"
	d.st.Receipts[id] = rec
	logf("%s: %s (exit %d) after %.1f min, waited %.1f, charged %.1f", j.Name, outcome, exit, ran, waited, j.charged)
}

func round1(f float64) float64 { return math.Round(f*10) / 10 }

// finished: some run of the command ended well (its ratios show it for histories from before the
// field was kept). Until then a larger declaration is believed: 12/27 a UNOMi run that crashed
// before its GPU step (1.6 GB RAM, 0.2 GB VRAM) had the next one, declaring 6.5 and 5.5, admitted
// at 1.9 and 0.2 with other jobs let in on top.
func (h *History) finished() bool { return h.Finished || len(h.Ratios) > 0 }

// commandID names one exact command line, arguments included, without keeping its text.
func commandID(cmd string) string {
	h := sha256.Sum256([]byte(cmd))
	return hex.EncodeToString(h[:6])
}

// overTrust: how long a run that took more VRAM than it declared keeps the command's declarations
// from being believed.
const overTrust = 14 * 24 * time.Hour

// otherVariant: t runs the same script as the run that reached the learned VRAM peak, but with
// other arguments and a smaller declaration, and the command's runs have kept to what they declared:
// the peak is that variant's, not this one's. 12/27: UNOMi's one-process "fullrun.py run old"
// (--vram 5.5) waited for 9.2 GB with 8.7 free, the figure of its two-process "run new --procs 2"
// (declared 8.2, took 7.7).
func (h *History) otherVariant(t *policy.Ticket, now time.Time) bool {
	return h.PeakDecl > 0 && t.VRAMGB > 0 && t.VRAMGB < 0.9*h.PeakDecl && t.Command != "" &&
		commandID(t.Command) != h.PeakCmd && !h.VRAMOOM && now.Sub(h.VRAMOver) > overTrust
}

// learnRun adds one finished run to its command's usage histograms: the peaks of what it must not
// run out of (RAM, VRAM, disk written) and the means of what it can be throttled on (CPUs, GPU
// load, network). A run stopped for lack of RAM records more than it reached (usage.OOMBump): its
// real need is above that. Rates need 10 s of work to mean anything.
func (d *Daemon) learnRun(h *History, j *job, now time.Time) {
	add := func(hp **usage.Hist, first, v, half float64) {
		if *hp == nil {
			*hp = usage.NewHist(first)
		}
		usage.AddRun(*hp, v, half, now)
	}
	h.Name, h.GPUJob = j.Name, j.GPU
	ram := j.peakRAM
	if j.oom {
		ram = usage.OOMBump(ram)
	}
	if h.RAMMeasure < ramMeasureShared && h.RAM != nil {
		h.RAM = nil // peaks measured the old way (shared memory once per process) aren't kept
	}
	// A run cut short (a crash, a cancel, an eviction) says its need is at least what it reached,
	// never that it is less than runs before it reached.
	cut := func(hp *usage.Hist, v float64) bool { return !j.endedOK && hp != nil && hp.N > 0 && v < hp.Max() }
	if !cut(h.RAM, ram) {
		add(&h.RAM, 0.05, ram, usage.RunHalfLifePeak)
	}
	h.RAMMeasure = ramMeasureShared
	if j.GPU {
		vram := j.peakVRAM
		// Out of GPU memory: its need is above what it reached. Only from the measured peak, and only
		// when that peak was near what it was admitted with (a log line alone, or an OOM the job
		// recovered from, raises nothing), and never past the card (review 11/20).
		// Out of VRAM near what it was admitted with: a lower --vram is no longer believed for this
		// command (a log line alone, or an OOM it recovered from, doesn't count). A clean run clears it.
		if j.vramOOM && j.NeedVRAM > 0 && j.peakVRAM >= 0.8*j.NeedVRAM {
			h.VRAMOOM = true
		} else if j.endedOK {
			h.VRAMOOM = false
		}
		if j.vramOOM && j.NeedVRAM > 0 && j.peakVRAM >= 0.8*j.NeedVRAM {
			vram = usage.OOMBump(j.peakVRAM)
			if t, _ := d.snap.VRAMTotal(); t > 0 {
				vram = math.Min(vram, t)
			}
		}
		if vram > 0 {
			if vram > j.VRAMGB {
				h.VRAMOver = now // undeclared, or more than declared
			}
			if h.VRAM == nil || vram >= h.VRAM.Max() {
				h.PeakDecl, h.PeakCmd = j.VRAMGB, commandID(j.Command)
			}
		}
		if !cut(h.VRAM, vram) {
			add(&h.VRAM, 0.05, vram, usage.RunHalfLifePeak)
		}
	}
	if j.workSec < 10 {
		return
	}
	add(&h.CPU, 0.05, j.cpuSec/j.workSec, usage.RunHalfLifeRate)
	add(&h.Disk, 0.01, math.Max(0, j.written-j.written0), usage.RunHalfLifePeak)
	add(&h.Mins, 0.1, j.workSec/60, usage.RunHalfLifeRate)
	if j.GPU {
		add(&h.GPU, 1, j.gpuSec/j.workSec, usage.RunHalfLifeRate)
	}
	if j.Net && j.netSec > 0 {
		add(&h.Net, 0.1, j.netSum/j.netSec, usage.RunHalfLifeRate)
	}
}

// KeepAlive says whether a process name is a shared build server (guard.keep_alive) that outlives
// the job that started it.
func KeepAlive(names []string, name string) bool {
	n := strings.ToLower(strings.TrimSuffix(strings.ToLower(name), ".exe"))
	for _, k := range names {
		if k != "" && strings.Contains(n, strings.ToLower(k)) {
			return true
		}
	}
	return false
}
