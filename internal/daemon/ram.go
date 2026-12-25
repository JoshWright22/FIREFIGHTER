package daemon

// RAM pressure: VM cache reclaim, job holds, and headroom.

import (
	"fmt"
	"math"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/JoshWright22/firefighter/internal/sysinfo"
	"github.com/JoshWright22/firefighter/internal/usage"
)

// headroom is what jobs may still take: available minus the reserve minus what granted and running
// jobs haven't grown into yet (a job loading data for minutes hasn't allocated its model; a job
// that freed its cache while paused will take it back). VRAM is per card: the freest GPU, less the
// unclaimed needs of jobs placed on it.
func (d *Daemon) headroom(now time.Time) (ram, vram float64) {
	return d.ramParts().left(), d.vramHeadroom()
}

// ramHeadroom is how headroom's RAM figure is made, so a job waiting on RAM can say which part
// holds it: free RAM less the human's reserve, or Windows commit less its reserve when that is
// smaller, then less what granted and running jobs still have reserved.
type ramHeadroom struct {
	avail, floor     float64
	commit, commitGB float64 // commit left and reserve.commit_free_gb; commit < 0 when not bounding
	held             []heldRAM
}

type heldRAM struct {
	name string
	gb   float64
}

func (r ramHeadroom) base() float64 {
	b := r.avail - r.floor
	if r.commit >= 0 {
		b = math.Min(b, r.commit-r.commitGB)
	}
	return b
}

func (r ramHeadroom) left() float64 {
	b := r.base()
	for _, h := range r.held {
		b -= h.gb
	}
	return b
}

// commitBound: Windows commit, not free RAM, is what limits a new job right now.
func (r ramHeadroom) commitBound() bool {
	return r.commit >= 0 && r.commit-r.commitGB < r.avail-r.floor
}

// String spells headroom out: "8.0 GB free - 4.0 kept for the human - 1.1 held for hub-apply batch".
func (r ramHeadroom) String() string {
	var b strings.Builder
	if r.commitBound() {
		fmt.Fprintf(&b, "Windows commit has %.1f GB left even with the page file at its largest (%.1f GB of RAM free) - %.1f GB kept (reserve.commit_free_gb)", r.commit, r.avail, r.commitGB)
	} else {
		fmt.Fprintf(&b, "%.1f GB free - %.1f GB kept for the human", r.avail, r.floor)
	}
	for _, h := range r.held {
		if h.gb >= 0.05 {
			fmt.Fprintf(&b, " - %.1f GB still reserved for %s", h.gb, h.name)
		}
	}
	return b.String()
}

func (d *Daemon) ramParts() ramHeadroom {
	r := ramHeadroom{avail: d.snap.RAMAvailGB, floor: d.ramFloor(), commit: -1}
	// Windows commit: a job's allocations are promised against RAM + pagefile. Near the limit
	// Windows grows the pagefile and pages (41.1 of 44.1 GB on 2026-11-20, as the desktop froze), so
	// the commit left beyond reserve.commit_free_gb bounds what a new job may take too.
	// A page file Windows may still grow is room too (CommitRoomGB): only commit that can't be
	// backed at all is a shortage; physical RAM is guarded by the floor above.
	if cf := d.snap.CommitRoomGB(); cf >= 0 && d.cfg.Reserve.CommitFreeGB > 0 {
		r.commit, r.commitGB = cf, d.cfg.Reserve.CommitFreeGB
	}
	for _, j := range d.jobs {
		if j.State == "granted" || j.State == "running" {
			r.held = append(r.held, heldRAM{j.Name, d.reservedRAM(j)})
		}
	}
	sort.Slice(r.held, func(a, b int) bool { return r.held[a].gb > r.held[b].gb })
	return r
}

func (d *Daemon) vramHeadroom() float64 {
	card, free := d.freestCard()
	vram := free - d.res.VRAMGB
	for _, j := range d.jobs {
		if (j.State == "granted" || j.State == "running") && j.GPU && d.onCard(j, card) {
			vram -= d.reservedVRAM(j)
		}
	}
	return vram
}

// ramFloor is the free RAM kept for the human: the learned (or configured) reserve, and never less
// than reserve.min_free_gb (at most 15% of RAM). Admission keeps it free beside every job's full
// need, and the RAM ladder acts as soon as free RAM falls under it.
func (d *Daemon) ramFloor() float64 {
	total := d.snap.RAMTotalGB
	if d.basicAuto(d.user) {
		return math.Max(total*d.res.RAMPct/100, math.Min(d.cfg.Reserve.AutoMinGB, total*0.15))
	}
	return math.Max(total*d.res.RAMPct/100, math.Min(d.cfg.Reserve.MinFreeGB, total*0.15))
}

// admitMargin is the RAM a new job must leave free beyond the reserve and its need: none under
// reserve.auto outside games (the reserve already holds a margin, and the ladder suspends jobs if
// the human needs more), reserve.ram_margin_pct otherwise.
func (d *Daemon) admitMargin() float64 {
	if d.basicAuto(d.user) {
		return 0
	}
	return d.ramMargin()
}

// ramMost is the most RAM a job can ever count on: the machine's, less what is always in use
// outside jobs, less the reserve when the human is away, less the admission margin. A need above
// it could never be met, so needs are cut to it (fillNeeds) and the job starts when the machine is
// at its emptiest.
func (d *Daemon) ramMost() float64 {
	total := d.snap.RAMTotalGB
	most := total * (1 - d.cfg.Reserve.Away.RAMPct/100) * 0.9
	if seen := total*(1-d.cfg.Reserve.Away.RAMPct/100) - d.ramBase - d.admitMargin(); d.ramBase > 0 && seen < most {
		most = seen
	}
	return math.Max(most, math.Min(1, total/4))
}

// reservedRAM is the RAM still held back for a granted or running job beyond what it uses now.
// It is Borg's reservation (Verma et al., EuroSys 2015, section 5.5): equal to the request at
// first, then "after 300 s, to allow for startup transients, it decays slowly towards the actual
// usage plus a safety margin", and it rises at once when the job uses more. Here the gap between
// the need and the job's own peak + 15% halves with every reserveHalfLife of work after
// reserveSettle, so a job that asked for 12 GB and settled at 7 lets the next job in within minutes
// (12/20: agent-loop-lab's CPU sat idle 37 of 60 minutes behind reservations its jobs never used).
// A job that grows later is what the RAM ladder is for.
// ramHoldHalfLife: how fast a settled job's reservation falls back to what it holds once it has
// shrunk (a model loaded and moved to the GPU, a data load done). If it grows again, the RAM ladder
// suspends the newest job first; the human's reserve is never part of it.
const ramHoldHalfLife = 600.0

// trackHold follows the job's recent peak: up at once, down to what it holds by half every
// ramHoldHalfLife seconds.
func (j *job) trackHold(dt float64) {
	if j.ramGB >= j.ramHold || dt <= 0 {
		j.ramHold = math.Max(j.ramHold, j.ramGB)
		return
	}
	j.ramHold = j.ramGB + (j.ramHold-j.ramGB)*math.Exp2(-dt/ramHoldHalfLife)
}

func (d *Daemon) reservedRAM(j *job) float64 {
	need := j.NeedRAM
	if j.held == "ram" && time.Since(j.heldAt) < heldRoomFor {
		return math.Max(0, math.Max(need, j.heldRAM)-j.ramGB) // suspended to free RAM: room to take it back soon
	}
	if !j.suspended.IsZero() {
		// Suspended (for a game, or for RAM longer than heldRoomFor): it holds what it holds and
		// reserves nothing more, so the room goes to jobs that can run (12/20: one suspended for
		// paging kept 4.5 GB and a GPU slot while five jobs waited). It resumes when there's room.
		return 0
	}
	if j.State == "running" && j.workSec > reserveSettle && j.suspended.IsZero() {
		// Settled: what it measurably peaked at (+15% to grow into) is all it reserves, declared or
		// not (Josh 12/20: run now, and stop jobs from lagging the machine rather than from
		// starting). If it grows after all, the RAM ladder suspends the newest job first.
		// Its recent peak, not its all-time one: 12/25 a ComfyUI server peaked at 1 GB loading,
		// then held 0.1 GB for an hour with 1.0 GB still kept for it and 20 jobs waiting on RAM.
		need = math.Min(need, math.Max(j.ramHold, j.ramGB)*(1+usage.SafetyMargin))
		if d.idleBackfill {
			return 0 // the machine sits idle with jobs waiting: only what it really holds counts
		}
	}
	if j.State == "running" && (j.pastLease(time.Now()) || (j.Background && j.workSec > 120)) {
		// Past its lease (an --evict never job that runs on), or a bot's job once it has started:
		// only the RAM it really holds counts, so it doesn't keep project work out with RAM it
		// never touches (Josh 11/22). Growing later is what the RAM ladder is for.
		return 0
	}
	return math.Max(0, need-j.ramGB)
}

// reservedVRAM is the VRAM still held back on its card for a granted or running job beyond what it
// holds now: its need at first, then, like reservedRAM, closing on its own measured peak + 15%
// after 5 minutes of work, and nothing past its lease. A declared need kept whole for hours made a
// 12 GB-free card show 8.1 (Josh 11/22).
// reserveSettle is the work (seconds) before a job's reservation starts closing on its measured
// peak (its start-up: imports, data loading); reserveHalfLife halves the gap from then on.
const (
	reserveSettle   = 90.0
	reserveHalfLife = 120.0
)

func (d *Daemon) reservedVRAM(j *job) float64 {
	need := math.Max(j.NeedVRAM, j.LearnedVRAM) // a believed low --vram doesn't shrink what others must leave it
	if !j.suspended.IsZero() {
		return 0 // suspended: what it allocated is in the card's measured use; nothing more is kept
	}
	if j.State == "running" {
		if j.pastLease(time.Now()) {
			return 0
		}
		if seen := j.peakVRAM * (1 + usage.SafetyMargin); j.peakVRAM > 0 && j.workSec > reserveSettle && need > seen {
			need = seen + (need-seen)*math.Pow(0.5, (j.workSec-reserveSettle)/reserveHalfLife)
		}
	}
	return math.Max(0, need-j.vramGB)
}

// ---- RAM and disk pressure --------------------------------------------------------------------------

const (
	reclaimMinGB = 1.0              // a VM cache smaller than this isn't worth a reclaim
	reclaimEvery = 60 * time.Second // between reclaims (doubled each time one returns next to nothing)
	holdGap      = 5 * time.Second  // between two suspensions, so each one's effect is seen first
	minHoldRAM   = 0.25             // GB: a job holding less isn't suspended or stopped for RAM
)

// reclaimState is one request to the local Linux VM to give its file cache back to the host.
type reclaimState struct {
	on     bool
	at     time.Time // when it started
	end    time.Time // when the last one finished
	before float64   // free RAM when it started
	misses int       // reclaims in a row that returned next to nothing
}

// refreshVM reads the local Linux VM's memory in the background every 5 s: what the host gave it
// always (from the process list), its own numbers only while RAM is tight (wanted), because asking
// runs a command inside the VM and would keep an idle one awake.
func (d *Daemon) refreshVM(now time.Time, wanted int) {
	if d.vmBusy.Load() || now.Sub(d.vmProbeAt) < 5*time.Second {
		return
	}
	d.vmBusy.Store(true)
	d.vmProbeAt = now
	// The guest is asked every 5 s while RAM is tight, every 20 s while a job only waits for RAM.
	guest := wanted == 2 || (wanted == 1 && now.Sub(d.vmGuestAt) >= 20*time.Second)
	if guest {
		d.vmGuestAt = now
	}
	go func() {
		defer d.vmBusy.Store(false)
		vm := sysinfo.VM{HostGB: sysinfo.VMHost()}
		if !guest && vm.HostGB >= reclaimMinGB {
			// Not asked this round: the last reading of the guest stands while it is fresh.
			d.mu.Lock()
			if d.vm.Guest && time.Since(d.vmAt) < 30*time.Second {
				d.vm.HostGB = vm.HostGB
				d.mu.Unlock()
				return
			}
			d.mu.Unlock()
		}
		if guest && vm.HostGB >= reclaimMinGB {
			if g, ok := sysinfo.VMGuest(vm.HostGB); ok {
				vm = g
			}
		}
		d.mu.Lock()
		d.vm, d.vmAt = vm, time.Now()
		d.mu.Unlock()
	}()
}

// reclaimable is the RAM the local Linux VM would give back if asked (0 when unknown or stale).
func (d *Daemon) reclaimable(now time.Time) float64 {
	if !d.cfg.Reserve.ReclaimVMCache || !d.vm.Guest || now.Sub(d.vmAt) > 30*time.Second {
		return 0
	}
	return d.vm.CacheGB
}

// reclaimVM asks the local Linux VM to give its file cache back to the host, in the background. It
// is the first answer to a RAM shortage: it frees memory nobody needs, and no job is touched while
// it runs. urgent: RAM is under the reserve (otherwise a job is only waiting for RAM, and the VM is
// asked five times less often). Returns whether a reclaim is now under way.
func (d *Daemon) reclaimVM(now time.Time, why string, urgent bool) bool {
	if d.reclaim.on {
		return true
	}
	wait := reclaimEvery * time.Duration(1<<min(d.reclaim.misses, 4))
	if !urgent {
		wait *= 5 // only a waiting job wants it: a running build re-reads what it loses, so not every minute
	}
	cache := d.reclaimable(now)
	if cache < reclaimMinGB || now.Sub(d.reclaim.end) < wait {
		return false
	}
	vm := d.vm
	d.reclaim.on, d.reclaim.at, d.reclaim.before = true, now, d.snap.RAMAvailGB
	logf("RAM: %s. The WSL/Docker VM (%s) holds %.1f GB but uses %.1f GB; asking it to give back its %.1f GB of file cache before any job is touched",
		why, vm.Name, vm.HostGB, vm.UsedGB, cache)
	d.broadcast()
	go func() {
		err := sysinfo.ReclaimVM(vm.Name)
		// The pages come back to the host over some seconds: wait until free RAM stops growing.
		after := sysinfo.AvailGB()
		for i := 0; err == nil && i < 15; i++ {
			time.Sleep(2 * time.Second)
			next := sysinfo.AvailGB()
			grew := next - after
			after = next
			if grew < 0.2 {
				break
			}
		}
		d.mu.Lock()
		defer d.mu.Unlock()
		end := time.Now()
		gained := after - d.reclaim.before
		d.reclaim.on, d.reclaim.end = false, end
		d.vm.Guest = false // read it again before counting on any more
		switch {
		case err != nil:
			d.reclaim.misses++
			logf("RAM: the VM's cache could not be reclaimed: %v", err)
		case gained < 0.5:
			d.reclaim.misses++
			logf("RAM: reclaim returned next to nothing (free RAM %.1f -> %.1f GB in %.0f s)", d.reclaim.before, after, end.Sub(d.reclaim.at).Seconds())
		default:
			d.reclaim.misses = 0
			logf("RAM: reclaimed %.1f GB from the WSL/Docker VM in %.0f s (free RAM %.1f -> %.1f GB); no job was stopped", gained, end.Sub(d.reclaim.at).Seconds(), d.reclaim.before, after)
		}
		d.broadcast()
	}()
	return true
}

// ramWhy says why RAM is short, with the numbers: free RAM, the floor and what sets it, and what
// the WSL VM holds (its file cache is RAM no Windows program shows).
func (d *Daemon) ramWhy(avail, floor float64) string {
	total := d.snap.RAMTotalGB
	what := fmt.Sprintf("the human's %.0f%% reserve", d.res.RAMPct)
	if pct := total * d.res.RAMPct / 100; floor > pct+0.01 {
		what = fmt.Sprintf("the %.1f GB minimum (reserve.min_free_gb; the human's %.0f%% reserve is %.1f GB)", floor, d.res.RAMPct, pct)
	}
	return fmt.Sprintf("RAM: %.1f GB free, %.1f GB under the %.1f GB floor kept for the human (%s)%s", avail, floor-avail, floor, what, d.vmNote())
}

// vmNote: what the WSL/Docker VM holds, when that is a large part of the story ("" otherwise).
func (d *Daemon) vmNote() string {
	if d.vm.HostGB < 2 {
		return ""
	}
	if d.vm.Guest && d.reclaim.misses > 0 {
		// Asked first and it didn't come back (UnomiBackend 11/22: a running container re-read its
		// files into the cache within seconds): say so, rather than imply it is free for the taking.
		return fmt.Sprintf("; the WSL/Docker VM holds %.1f GB, %.1f GB of it file cache that the last reclaim didn't free (something in the VM keeps reading files)", d.vm.HostGB, d.vm.CacheGB)
	}
	if d.vm.Guest {
		return fmt.Sprintf("; the WSL/Docker VM holds %.1f GB, %.1f GB of it file cache", d.vm.HostGB, d.vm.CacheGB)
	}
	return fmt.Sprintf("; the WSL/Docker VM holds %.1f GB", d.vm.HostGB)
}

// reclaimCritical asks the VM for its cache when RAM is critical and the VM holds memory, even when
// its own numbers aren't in, are stale, or the last reclaims returned little: the VM can fill with
// cache within a minute (2026-11-20: 2.1 GB at 07:13, about 11 GB by 07:20, and no second reclaim
// came while Windows sat at 0.8 GB free). At most every 30 s.
func (d *Daemon) reclaimCritical(now time.Time, avail float64) bool {
	if !d.cfg.Reserve.ReclaimVMCache || d.vm.HostGB < 2 || now.Sub(d.reclaim.end) < 30*time.Second {
		return false
	}
	saved := d.vm
	if !d.vm.Guest || now.Sub(d.vmAt) > 30*time.Second || d.vm.CacheGB < reclaimMinGB {
		// Unknown split: assume what the VM holds beyond 1 GB may be cache.
		d.vm = sysinfo.VM{Name: d.vm.Name, HostGB: d.vm.HostGB, UsedGB: 1, CacheGB: d.vm.HostGB - 1, Guest: true}
		d.vmAt = now
	}
	misses := d.reclaim.misses
	d.reclaim.misses, d.reclaim.end = 0, time.Time{}
	ok := d.reclaimVM(now, fmt.Sprintf("RAM critically low (%.1f GB free)", avail), true)
	if !ok {
		d.vm, d.reclaim.misses = saved, misses
	}
	return ok
}

// ramMargin is the RAM that must stay free beyond the reserve and a new job's own need.
func (d *Daemon) ramMargin() float64 {
	return d.snap.RAMTotalGB * d.cfg.Reserve.RAMMarginPct / 100
}

// ramSettling says why no job may start for RAM reasons right now: a reclaim is
// running, a job is suspended to free RAM (it comes back first), or RAM was under the reserve
// within the last reserve.ram_shrink_seconds.
func (d *Daemon) ramSettling(now time.Time) Decision {
	if d.reclaim.on {
		return blocked(blockRAM, "giving the WSL/Docker VM's file cache back to Windows first", false)
	}
	for _, j := range d.jobs {
		// Only for heldRoomFor, like its reserved room: after that, jobs that fit start and it resumes
		// when its RAM is free (12/25 16:24-16:37: one suspended 4.4 GB job that couldn't fit back
		// held every start for 13 minutes with 8.0 GB free, the GPU at 0% and 20 jobs waiting).
		if j.State == "running" && j.held == "ram" && now.Sub(j.heldAt) < heldRoomFor {
			return blocked(blockRAM, j.Name+" is suspended to free RAM and resumes first", false)
		}
	}
	settle := d.cfg.Reserve.RAMShrinkSeconds
	if len(d.running()) == 0 {
		settle = math.Min(settle, idleSettleSeconds) // nothing runs: the dip was the human's, and the floor still applies
	}
	if ago := now.Sub(d.ramLowLast).Seconds(); !d.ramLowLast.IsZero() && ago < settle {
		if ago < 1 {
			return blocked(blockRAM, fmt.Sprintf("RAM is under the human's %.0f%% reserve (%.1f GB free)", d.res.RAMPct, d.snap.RAMAvailGB), false)
		}
		hold := blocked(blockRAM, fmt.Sprintf("RAM was under the human's reserve %.0f s ago: waiting %.0f s for it to settle", ago, settle), true)
		hold.retryIn = dur(settle) - now.Sub(d.ramLowLast)
		return hold
	}
	return Decision{}
}

// hold suspends a job to free a resource the human is short of. On Windows its RAM is also moved
// out to the pagefile, so suspending really frees it. The job loses nothing: it resumes where it
// stopped when there is room again (unhold).
func (d *Daemon) hold(j *job, what, why string, now time.Time) {
	if j.pausedAt.IsZero() {
		j.pausedAt = now
	}
	_ = os.Remove(PauseFile(j.ID)) // frozen, not asked to pause: nothing for it to answer
	j.held, j.heldAt, j.reason, j.okSince = what, now, why, time.Time{}
	j.holds++
	d.holdLog = append(d.holdLog, now)
	if j.suspended.IsZero() {
		j.suspended = now
		d.suspend(j)
	}
	if what == "ram" {
		j.heldRAM, j.freedAt = j.ramGB, now
		d.each(j, sysinfo.Trim)
		if d.vm.HostGB >= reclaimMinGB {
			// A reclaim that ran while the job worked often came back empty: its container re-read
			// its files into the VM's cache within seconds (UnomiBackend 11/22-23: 6-7 GB of cache,
			// "returned next to nothing", then the job was stopped). Paused, it reads nothing: the
			// next pass asks the VM again at once, and the ladder gives that reclaim its 45 s
			// before anything is stopped.
			d.reclaim.misses, d.reclaim.end = 0, time.Time{}
		}
		logf("%s: suspended, not stopped: %s. Its %.1f GB of RAM moves to the pagefile; it resumes when RAM is back", j.Name, why, j.ramGB)
	} else {
		logf("%s: suspended, not stopped: %s. It resumes when there is space again", j.Name, why)
	}
	d.lastHold = now
	d.broadcast()
}

// unhold lets a held job run again (or hands it back to the game rule, when a game still holds it).
func (d *Daemon) unhold(j *job, now time.Time, why string) {
	logf("%s: resumed after %.0f s suspended: %s", j.Name, now.Sub(j.heldAt).Seconds(), why)
	if d.heldForHuman(j) {
		j.heldTotal += now.Sub(j.heldAt)
		j.held, j.heldDrive, j.okSince = "", "", time.Time{}
		j.reason = "the human needs the GPU (" + d.why() + ")"
	} else {
		d.unpause(j, now)
	}
	d.lastHold = now
	d.broadcast()
}

// ramVictim picks the job to suspend for RAM: one not already held whose RAM can be moved out,
// preferring one that covers the shortfall alone, then the highest band, then the heaviest.
func (d *Daemon) ramVictim(need float64) *job {
	var best *job
	w := func(j *job) float64 { return j.ramGB }
	for _, j := range d.running() {
		if !j.killedAt.IsZero() || !j.checkpoint.IsZero() || j.held == "ram" || j.trimFailed || j.container != "" || j.ramGB < minHoldRAM {
			continue
		}
		if best == nil || better(j, best, need, w) {
			best = j
		}
	}
	return best
}

// ramPressure is the RAM ladder. In order, each step only if the one before did not fix it:
//  1. Reclaim: memory nobody needs (the WSL/Docker VM's file cache) is given back first, as soon as
//     RAM is under the reserve or a waiting job lacks only RAM. No job is touched while it runs.
//  2. Suspend: after pressure_seconds (at once when RAM is critical) one job at a time is
//     suspended, and where the OS allows (Windows) its RAM is moved to the pagefile. It resumes
//     when RAM is back. Elsewhere the job is asked to checkpoint and exit instead.
//  3. Stop: only when RAM stays critical, nothing is left to suspend, and the jobs' RAM is what
//     is missing. A job whose RAM would not cover the shortfall is never stopped for it.
func (d *Daemon) ramPressure(now time.Time, floor float64) {
	c := d.cfg
	total, avail := d.snap.RAMTotalGB, d.snap.RAMAvailGB
	if total <= 0 {
		return
	}
	critFloor := total * c.Ladder.KillBelowRAMPct / 100
	short, critical := avail < floor, avail < critFloor
	paging := d.paging()
	short = short || paging
	d.commitPressure(now)
	d.ramCrit = since(d.ramCrit, critical, now)
	if short {
		d.ramLowLast = now
	}
	// Read the VM's own numbers while RAM is tight or a job waits for RAM.
	d.vmWanted = 0
	if c.Reserve.ReclaimVMCache && avail < floor+d.ramMargin()+1 {
		d.vmWanted = 2
	} else if c.Reserve.ReclaimVMCache && d.ramBlocked {
		d.vmWanted = 1
	}

	// What the last suspensions freed, measured a few seconds after the trim.
	for _, j := range d.running() {
		if j.held != "ram" || j.freedAt.IsZero() || now.Sub(j.freedAt) < 3*time.Second {
			continue
		}
		j.freedAt = time.Time{}
		freed := math.Max(0, j.heldRAM-j.ramGB)
		j.freedGB = math.Max(j.freedGB, freed)
		if j.trimFailed = freed < j.heldRAM/2; j.trimFailed {
			logf("%s: suspending it freed only %.1f of its %.1f GB of RAM (locked or shared memory)", j.Name, freed, j.heldRAM)
		} else {
			logf("%s: suspending it freed %.1f GB of RAM (free RAM now %.1f GB)", j.Name, freed, avail)
		}
	}

	// 1. Reclaim.
	wait := false
	if short || d.ramBlocked {
		why := fmt.Sprintf("%.1f GB free, under the human's %.0f%% reserve", avail, d.res.RAMPct)
		if !short {
			why = "jobs are waiting for RAM"
		}
		wait = d.reclaimVM(now, why, short)
		if !wait && critical {
			wait = d.reclaimCritical(now, avail)
		}
	}
	// The VM holds memory but its own numbers aren't in yet (they are read once RAM gets tight):
	// that reading gets 10 s before anything else is tried.
	if short && c.Reserve.ReclaimVMCache && d.vm.HostGB >= reclaimMinGB && !d.vm.Guest && d.reclaim.misses == 0 &&
		now.Sub(d.ramLow) < 10*time.Second && now.Sub(d.reclaim.end) > reclaimEvery {
		wait = true
	}
	// A reclaim gets up to 45 s of critical RAM to show its effect before anything else is tried.
	wait = (wait || now.Sub(d.reclaim.end) < 3*time.Second) && (d.ramCrit.IsZero() || now.Sub(d.ramCrit) < 45*time.Second)

	// 2. Squeeze, then (only if the human's programs stall) suspend; checkpoint where neither frees.
	sustained := !d.ramLow.IsZero() && now.Sub(d.ramLow) > dur(c.Ladder.PressureSeconds)
	stalled := d.humanStalled(now)
	if !wait && (sustained || critical) && now.Sub(d.lastHold) > holdGap {
		need := floor - avail
		why := d.ramWhy(avail, floor)
		if paging && need < 1 {
			// Hard faults, not the floor: the human's programs are being paged back in (lag).
			need = 1
			why = fmt.Sprintf("Windows is paging (%.0f pages read/s from disk with %.1f GB free)", d.pageRate, avail)
		}
		// 2a. A job already frozen (for a game) gives its RAM first: moving it out stops nothing more.
		if v := d.frozenVictim(); v != nil && sysinfo.CanTrim {
			d.hold(v, "ram", why, now)
			return
		}
		// 2b. Slow it, don't stop it (Josh 12/20: "it shouldn't be stopping what an agent is trying to
		// do"): cap the job's working set, so Windows pages the job's own memory, not the human's.
		if !critical && !stalled && sysinfo.CanTrim {
			if v := d.squeezeVictim(now); v != nil {
				d.squeeze(v, why, now)
				return
			}
		}
		// 2c. Suspend: RAM critical, or the human's own window has stopped responding.
		if v := d.ramVictim(need); v != nil && sysinfo.CanTrim && (critical || stalled) {
			if stalled {
				why += "; the human's window stopped responding"
			}
			d.hold(v, "ram", why, now)
			return
		}
		if sustained && (critical || stalled || !sysinfo.CanTrim) {
			// Nothing can be suspended to any effect: ask the job that covers the shortfall to save
			// and exit (requeued). A job whose RAM would not cover it is left alone.
			held := func(j *job) bool { return j.ramGB >= minHoldRAM && d.ramCovers(j, need) }
			if v := d.victim(held, true, false, need, func(j *job) float64 { return j.ramGB }); v != nil {
				d.requestCheckpoint(v, now, why)
			} else if now.Sub(d.ramStuckLog) > time.Minute {
				// Say why nothing happens: stopping a job that holds less than the shortfall wouldn't
				// end it (the human's other programs hold the rest).
				d.ramStuckLog = now
				most := 0.0
				for _, j := range d.running() {
					most = math.Max(most, j.ramGB)
				}
				logf("RAM: %.1f GB short of the floor, but no job's RAM would cover it (the most any job holds: %.1f GB); nothing stopped", need, most)
			}
		}
	}

	// 3. Stop: RAM critical, nothing left to suspend, and the jobs hold what is missing.
	if critical && !wait && now.Sub(d.lastKill) > 5*time.Second && now.Sub(d.lastHold) > holdGap {
		need := critFloor - avail
		if sysinfo.CanTrim && d.ramVictim(need) != nil {
			return // still something to suspend first
		}
		var v *job
		for _, j := range d.running() {
			if j.killedAt.IsZero() && (v == nil || better(j, v, need, func(j *job) float64 { return j.ramGB })) {
				v = j
			}
		}
		if v != nil && v.ramGB >= minHoldRAM && d.ramCovers(v, need) {
			v.freedGB, v.oom = math.Max(v.freedGB, v.ramGB), true
			v.reason = fmt.Sprintf("RAM critically low: %.1f GB free (under %.1f GB), %.1f GB short; stopping it frees %.1f GB%s", avail, critFloor, need, v.ramGB, d.vmNote())
			d.killJob(v, now)
		} else if now.Sub(d.critSaid) > time.Minute {
			d.critSaid = now
			logf("RAM critically low (%.1f GB free), but the jobs' RAM is not what is missing: stopping them would not fix it, so none is stopped", avail)
		}
		return
	}

	// Lift squeezes once RAM has had room for unsqueezeAfter (one job per pass, the highest band
	// first: it gets its speed back).
	room := avail - floor
	d.unsqueezeRoom = since(d.unsqueezeRoom, !short && room >= 1, now)
	if !d.unsqueezeRoom.IsZero() && now.Sub(d.unsqueezeRoom) >= unsqueezeAfter {
		for _, j := range d.running() {
			if j.squeezeLevel > 0 {
				d.each(j, sysinfo.Unsqueeze)
				logf("%s: RAM is back (%.1f GB free): its working-set cap is lifted", j.Name, avail)
				j.squeezeLevel, j.squeezedAt = 0, time.Time{}
				d.unsqueezeRoom = now // the next one after another interval
				break
			}
		}
	}

	// Resume, one at a time: RAM has room for what the job takes back, plus the margin, and has had
	// it for 5 s. Each time a job is held again it waits longer (15 s, 30 s, ... 10 min).
	for _, j := range d.running() {
		if j.held != "ram" || !j.checkpoint.IsZero() {
			continue
		}
		back := math.Max(0, j.heldRAM-j.ramGB) + d.ramMargin()
		minHold := time.Duration(math.Min(600, 15*math.Pow(2, float64(j.holds-1)))) * time.Second
		_, commitLow := d.commitTight() // free RAM alone isn't room: a suspended job still holds its commit
		ok := !short && !commitLow && !d.reclaim.on && room >= back && now.Sub(j.heldAt) >= minHold
		j.okSince = since(j.okSince, ok, now)
		if ok && now.Sub(j.okSince) >= 5*time.Second && now.Sub(d.lastHold) > holdGap {
			d.unhold(j, now, fmt.Sprintf("RAM is back (%.1f GB free)", avail))
			return
		}
	}
}

// ramCovers says whether stopping j would fix a RAM shortfall of need: alone, or as the next step
// of stopping every job when together they hold what is missing.
func (d *Daemon) ramCovers(j *job, need float64) bool {
	if j.ramGB >= need {
		return true
	}
	sum := 0.0
	for _, o := range d.running() {
		if o.killedAt.IsZero() {
			sum += o.ramGB
		}
	}
	return sum >= need
}

// pagingPagesPerSec: hard-fault page reads per second (smoothed over ~5 s) that mean the machine is
// paging programs back in, which the human feels as lag; counted as RAM pressure only while free RAM
// is within pagingNearFloorGB of the floor (a game loading a level reads as much from its files).
const (
	pagingPagesPerSec = 800.0
	pagingNearFloorGB = 2.0
)

// observePaging updates the smoothed hard-fault page-read rate.
func (d *Daemon) observePaging(now time.Time) {
	n, ok := sysinfo.PageReads()
	if !ok {
		d.pageRate, d.pageAt = 0, time.Time{}
		return
	}
	if !d.pageAt.IsZero() && n >= d.pageN {
		if dt := now.Sub(d.pageAt).Seconds(); dt > 0 && dt < 30 {
			d.pageRate += (1 - math.Exp(-dt/5)) * (float64(n-d.pageN)/dt - d.pageRate)
		}
	}
	d.pageN, d.pageAt = n, now
}

// paging: the machine is paging hard with RAM near the human's floor, and a job runs that could be
// moved out.
func (d *Daemon) paging() bool {
	return d.pageRate > pagingPagesPerSec && d.snap.RAMTotalGB > 0 &&
		d.snap.RAMAvailGB < d.ramFloor()+pagingNearFloorGB && len(d.running()) > 0
}

// heldRoomFor: how long a job suspended for RAM keeps room to take its RAM back; past this, others
// may use that room and it resumes when RAM is free again.
const heldRoomFor = 5 * time.Minute

// commitPressure: Windows commit nearly used up, even with the page file at its largest. A
// suspended job frees physical RAM but keeps its commit (12/20 16:42: two suspended first runs
// held 7.0 and 6.3 GB of commit, 51.3 of 52.6 GB in use, while Windows paged at 1,700 pages/s).
// Past commitPressureFor, the job holding the most is asked to save and exit (it's requeued),
// suspended ones first, one every commitActEvery.
func (d *Daemon) commitPressure(now time.Time) {
	why, low := d.commitTight()
	d.commitLow = since(d.commitLow, low, now)
	if !low || now.Sub(d.commitLow) < commitPressureFor || now.Sub(d.commitActAt) < commitActEvery {
		return
	}
	var v *job
	for _, j := range d.running() {
		if !j.killedAt.IsZero() || !j.checkpoint.IsZero() {
			continue
		}
		j.commitGB = math.Max(sysinfo.PrivateGB(d.members(j)), math.Max(j.ramGB, j.heldRAM)) // commit is at least what it holds or held
		if j.commitGB < minHoldRAM {
			continue
		}
		if v == nil || commitBefore(j, v) {
			v = j
		}
	}
	if v == nil {
		return
	}
	d.commitActAt = now
	d.requestCheckpoint(v, now, fmt.Sprintf("%s; it holds %.1f GB of commit (suspending frees RAM, not commit): saved and requeued", why, v.commitGB))
}

// commitTight: Windows commit is nearly used up. Either beyond what the page file can ever give
// (reserve.commit_free_gb), or (12/20 18:50: 54.3 of 55.1 GB while the human gamed and Windows paged
// 6,681 pages/s, a suspended job holding 8 GB) near its current limit while RAM is short or Windows
// pages: growing the page file then is what stalls the human's programs.
func (d *Daemon) commitTight() (string, bool) {
	free := d.cfg.Reserve.CommitFreeGB
	if free <= 0 || d.snap.CommitLimitGB <= 0 {
		return "", false
	}
	if room := d.snap.CommitRoomGB(); room < free {
		return fmt.Sprintf("Windows commit is nearly used up (%.1f GB left with the page file at its largest)", room), true
	}
	cur := d.snap.CommitLimitGB - d.snap.CommitUsedGB
	// The page file grows only into its drive's free space, measured now (the page-file maximum is
	// read once a minute): 12/23 14:19, free RAM was back at 9.3 GB while three runaway compiler
	// processes held 52 GB of commit, the page file had filled C: and commit reached 0; the guard
	// itself died with it. Commit near the limit with no room to grow is tight, whatever RAM says.
	grow := math.Max(0, d.snap.CommitMaxGB-d.snap.CommitLimitGB)
	if pf, ok := d.pagefileDriveFree(); ok {
		grow = math.Min(grow, math.Max(0, pf-1))
	}
	if cur+grow < free {
		return fmt.Sprintf("Windows commit is at %.1f of %.1f GB and the page file can grow only %.1f GB more (its drive is nearly full)", d.snap.CommitUsedGB, d.snap.CommitLimitGB, grow), true
	}
	if cur < math.Max(free, 0.05*d.snap.CommitLimitGB) && (d.paging() || d.snap.RAMAvailGB < d.ramFloor()) {
		return fmt.Sprintf("Windows commit is at %.1f of %.1f GB while RAM is short", d.snap.CommitUsedGB, d.snap.CommitLimitGB), true
	}
	return "", false
}

// pagefileDriveFree: the free space on the system drives (where Windows keeps the page file), the
// least of them; ok false before the first disk reading.
func (d *Daemon) pagefileDriveFree() (float64, bool) {
	gb, ok := 0.0, false
	for dr := range d.sysDrives {
		if dk, have := d.disks[dr]; have && dk.TotalGB > 0 && (!ok || dk.FreeGB < gb) {
			gb, ok = dk.FreeGB, true
		}
	}
	return gb, ok
}

// members lists a job's live process ids.
func (d *Daemon) members(j *job) []int {
	pids := make([]int, 0, len(j.pids))
	for p := range j.pids {
		pids = append(pids, p)
	}
	return pids
}

// commitBefore orders commit victims: suspended jobs (stalled anyway) before running ones, then the
// lowest band, then the most memory held.
func commitBefore(a, b *job) bool {
	// Far over what it declared first, whatever its state (12/23: a job declared 1.5 GB and its tree
	// held 52 GB of commit with under 1 GB of working set).
	if ao, bo := overCommit(a), overCommit(b); ao != bo {
		return ao
	}
	as, bs := !a.suspended.IsZero(), !b.suspended.IsZero()
	if as != bs {
		return as
	}
	if a.Band != b.Band {
		return a.Band > b.Band
	}
	return math.Max(a.commitGB, math.Max(a.ramGB, a.heldRAM)) > math.Max(b.commitGB, math.Max(b.ramGB, b.heldRAM))
}

// overCommit: a job holding far more commit than its need (4x and 4 GB over).
func overCommit(j *job) bool {
	need := math.Max(j.NeedRAM, 0.5)
	return j.commitGB > math.Max(4*need, need+4)
}

const (
	commitPressureFor = 10 * time.Second
	commitActEvery    = 30 * time.Second
)

// idleSettleSeconds: the settle wait after RAM dipped under the reserve while no job runs.
const idleSettleSeconds = 15.0

// squeezeLevels: a job is squeezed at most this many times (each halves its working set), then it
// runs as it is; squeezeEvery is the least time between two squeezes of one job (its effect shows
// first); unsqueezeAfter is how long RAM must have room before caps are lifted.
const (
	squeezeLevels  = 4
	squeezeEvery   = 20 * time.Second
	unsqueezeAfter = 60 * time.Second
)

// squeezeVictim picks the job to squeeze: running, not suspended, holding RAM worth moving, not
// squeezed in the last squeezeEvery and not at squeezeLevels; the lowest band, then the most RAM.
func (d *Daemon) squeezeVictim(now time.Time) *job {
	var best *job
	for _, j := range d.running() {
		if !j.suspended.IsZero() || !j.killedAt.IsZero() || j.container != "" || j.ramGB < 2*minHoldRAM ||
			j.squeezeLevel >= squeezeLevels || now.Sub(j.squeezedAt) < squeezeEvery {
			continue
		}
		if best == nil || j.Band > best.Band || (j.Band == best.Band && j.ramGB > best.ramGB) {
			best = j
		}
	}
	return best
}

// squeeze halves a job's working set with a hard cap: it keeps running, paging its own memory.
func (d *Daemon) squeeze(j *job, why string, now time.Time) {
	j.squeezeLevel++
	j.squeezedAt = now
	capGB := 0.0
	d.each(j, func(p int) error {
		b, err := sysinfo.Squeeze(p, 0.5)
		capGB += float64(b) / (1 << 30)
		return err
	})
	d.squeezeLog = append(d.squeezeLog, now)
	logf("%s: slowed, not stopped: %s. Its working set is capped at %.1f GB (was %.1f GB; step %d of %d): it pages its own memory instead of the human's", j.Name, why, capGB, j.ramGB, j.squeezeLevel, squeezeLevels)
	d.lastHold = now
	d.broadcast()
}

// humanStalled: the human's foreground window hasn't responded for stallFor (checked at most every
// 2 s; the call is cheap but it is the human's window).
func (d *Daemon) humanStalled(now time.Time) bool {
	if now.Sub(d.hungAt) >= 2*time.Second {
		d.hungAt = now
		d.hungSince = since(d.hungSince, sysinfo.ForegroundHung(), now)
	}
	return !d.hungSince.IsZero() && now.Sub(d.hungSince) >= stallFor
}

// stallFor: how long the foreground window must be hung (beyond Windows' own 5 s) before a job is
// suspended for it.
const stallFor = 3 * time.Second

// pressureLines are status's counts of throttling in the last hour (the aim is no suspension).
func (d *Daemon) pressureLines(now time.Time) []string {
	trim := func(ts []time.Time) []time.Time {
		k := 0
		for _, t := range ts {
			if now.Sub(t) < time.Hour {
				ts[k] = t
				k++
			}
		}
		return ts[:k]
	}
	d.holdLog, d.squeezeLog = trim(d.holdLog), trim(d.squeezeLog)
	var out []string
	if why, low := d.commitTight(); low {
		out = append(out, why+": the job holding the most commit is asked to save and exit (requeued)")
	}
	if len(d.holdLog) > 0 || len(d.squeezeLog) > 0 {
		out = append(out, fmt.Sprintf("last hour: %d job(s) slowed (working set capped), %d suspended (only for critical RAM or a stalled window)", len(d.squeezeLog), len(d.holdLog)))
	}
	return out
}

// frozenVictim: a job already suspended (for a game) whose RAM hasn't been moved out yet, the most
// RAM first: trimming it costs it nothing more.
func (d *Daemon) frozenVictim() *job {
	var best *job
	for _, j := range d.running() {
		if j.suspended.IsZero() || j.held == "ram" || j.trimFailed || j.container != "" || j.ramGB < minHoldRAM || !j.killedAt.IsZero() {
			continue
		}
		if best == nil || j.ramGB > best.ramGB {
			best = j
		}
	}
	return best
}
