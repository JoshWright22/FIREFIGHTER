package daemon

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/JoshWright22/firefighter/internal/policy"
)

type BlockKind uint8

const (
	blockNone BlockKind = iota
	blockUpdating
	blockPacing
	blockNetwork
	blockBackoff
	blockHuman
	blockGPUSlot
	blockGPUPacking
	blockOutsideGPU
	blockGPUReading
	blockGPUVendor
	blockVRAM
	blockBackfill
	blockStorage
	blockDisk
	blockCPU
	blockRAM
	blockPriority // a higher-bid waiting job holds what this one would take
)

type Decision struct {
	Kind         BlockKind
	Text         string
	Forecastable bool
	Card         int
	retryIn      time.Duration
	backfilled   bool
	// A backfill head (a job holding RAM or a card for itself): its bid, name and expected start
	// in minutes; only lower-or-equal bids that don't end before then wait behind it.
	headPrio  int
	headName  string
	headStart float64
}

func blocked(kind BlockKind, text string, forecastable bool) Decision {
	return Decision{Kind: kind, Text: text, Forecastable: forecastable, Card: -1}
}

func (decision Decision) startsIn(sim float64) float64 {
	if !decision.Forecastable {
		return -1
	}
	if decision.retryIn > 0 {
		return math.Max(sim, decision.retryIn.Minutes())
	}
	return sim
}

// admitCtx tracks this pass's resource reservations and the heads that later jobs must not starve.
// A read-only pass uses the same gates and current reservations without granting any jobs.
type admitCtx struct {
	now             time.Time
	updating        bool
	ram, vram       float64
	vramSize        float64
	margin          float64
	settling        Decision
	active          int
	gpuRunning      int
	outsideGPUSlots int
	fallbackPacking bool
	ramBlocked      bool
	vramHeads       map[int]Decision
	cpuRAMHead      Decision
	gpuRAMHead      Decision
	holds           []prioHold // higher-bid jobs waiting on a resource, in this pass
}

func (d *Daemon) newAdmitCtx(now time.Time) *admitCtx {
	ctx := &admitCtx{now: now, updating: d.updating.Load()}
	if ctx.updating {
		return ctx
	}
	ctx.ram, ctx.vram = d.headroom(now)
	_, ctx.vramSize = d.snap.MaxFreeVRAM()
	ctx.margin, ctx.settling = d.admitMargin(), d.ramSettling(now)
	for _, j := range d.jobs {
		if j.State == "running" || j.State == "granted" {
			ctx.active++
			if j.GPU && j.suspended.IsZero() {
				ctx.gpuRunning++
			}
		}
	}
	if len(d.snap.GPUs) == 0 {
		busy := d.gpuBusySlots()
		ctx.outsideGPUSlots, ctx.gpuRunning = busy-ctx.gpuRunning, busy
		ctx.fallbackPacking = busy > 0 && math.Max(d.utilEWMA, d.snap.GPUUtil()*0.5) >= d.cfg.GPU.PackBelowUtil
	}
	return ctx
}

// waitingDecision walks only as far as the candidate so it sees the same backfill heads as admit.
func (d *Daemon) waitingDecision(j *job, now time.Time) Decision {
	ctx := d.newAdmitCtx(now)
	if !ctx.updating && j.State == "waiting" {
		waiting := policy.Order(d.cfg, d.queued(), d.st.Accounts, d.capacity(), now, nil)
		for _, ticket := range d.gateOrder(waiting) {
			decision := d.gate(d.jobs[ticket.ID], ctx)
			if ticket.ID == j.ID {
				return decision
			}
		}
	}
	return d.gate(j, ctx)
}

// gateOrder reuses the latest admission draw for backfill without drawing from the scheduler's RNG.
func (d *Daemon) gateOrder(waiting []*policy.Ticket) []*policy.Ticket {
	if d.cfg.Order.Policy != "lottery" || len(d.admissionDraw) == 0 {
		return waiting
	}
	rank := make(map[string]int, len(d.admissionDraw))
	for index, ticket := range d.admissionDraw {
		rank[ticket.ID] = len(d.admissionDraw) - index
	}
	ordered := append([]*policy.Ticket(nil), waiting...)
	sort.SliceStable(ordered, func(a, b int) bool { return rank[ordered[a].ID] > rank[ordered[b].ID] })
	return ordered
}

// gateResources returns the first hold in admission order. Only a head blocked at a memory gate
// reserves a backfill window for jobs later in this pass. Budget bands order the pass, not
// eligibility. Higher bids' holds are checked before it (gate, priority.go).
func (d *Daemon) gateResources(j *job, ctx *admitCtx) Decision {
	if ctx.updating {
		return blocked(blockUpdating, "waiting for firefighter to restart for an update", false)
	}
	stamp := d.unknownAt[j.GPU]
	if d.st.History[histKey(j.Ticket)] == nil && ctx.now.Sub(stamp) < 5*time.Second {
		decision := blocked(blockPacing, "first-time commands start 5 s apart so their real use shows", true)
		decision.retryIn = 5*time.Second - ctx.now.Sub(stamp)
		return decision
	}
	overdue := ctx.now.Sub(j.Created).Minutes() >= d.cfg.Order.MaxWaitMinutes
	if j.Net {
		if why, humanOnly := d.networkHold(); why != "" && !(overdue && humanOnly) {
			return blocked(blockNetwork, why, false)
		}
	}
	if decision := d.backoffDecision(j, ctx.now); decision.Kind != blockNone {
		return decision
	}

	head := &ctx.cpuRAMHead
	decision := Decision{Text: "starting", Forecastable: true, Card: -1}
	if j.GPU {
		head = &ctx.gpuRAMHead
		decision = d.gpuGate(j, ctx, *head)
		if decision.Kind != blockNone {
			return decision
		}
	} else if head.Kind != blockNone && !passesHead(j, *head) && (j.NeedRAM > smallRAMJob || head.headPrio > policy.Priority(j.Ticket)) {
		return backfillHold("RAM", *head)
	}
	if why := d.storageWhy(j); why != "" {
		return blocked(blockStorage, why, false)
	}
	if why := d.diskWhy(j); why != "" {
		return blocked(blockDisk, why, false)
	}
	// CPU never holds a start (Josh 12/20: "firefighter shouldn't stop things from running, it should
	// just stop them from lagging my computer"): jobs run at idle CPU priority and, while the human
	// is there, on the cores outside the human's reserve (enforceCPU), so Windows gives the human's
	// programs the CPU first and busy jobs share theirs. cpuWhy still explains a crowded CPU.
	if hold := d.ramGate(j, ctx, overdue); hold.Kind != blockNone {
		ctx.ramBlocked = true
		if (overdue || outranks(j)) && head.Kind == blockNone {
			d.makeHead(&hold, j, ctx, blockRAM, head)
		}
		return hold
	}
	return decision
}

func (d *Daemon) gpuGate(j *job, ctx *admitCtx, ramHead Decision) Decision {
	if d.gpuHeld() {
		return blocked(blockHuman, "the human needs the GPU ("+d.why()+")", false)
	}
	limit := d.cfg.GPU.MaxJobs
	if len(d.snap.GPUs) == 0 {
		switch {
		case ctx.outsideGPUSlots >= limit && ctx.outsideGPUSlots > 0,
			ctx.fallbackPacking && ctx.outsideGPUSlots > 0:
			return d.outsideGPUHold()
		case ctx.gpuRunning >= limit:
			return blocked(blockGPUSlot, fmt.Sprintf("GPU turn queue: the GPU slots are full (gpu.max_jobs = %d)", limit), true)
		case ctx.fallbackPacking:
			return blocked(blockGPUPacking, "GPU packing: utilization is at or above gpu.pack_below_util", true)
		}
	}
	if d.gpuDegraded {
		return blocked(blockGPUReading, "waiting for GPU readings (only some GPUs are reporting)", false)
	}
	if ramHead.Kind != blockNone && !passesHead(j, ramHead) && (j.NeedRAM > smallRAMJob || ramHead.headPrio > policy.Priority(j.Ticket)) {
		return backfillHold("RAM", ramHead)
	}
	card, left := d.cardFor(j.Ticket)
	if card < 0 && len(d.snap.GPUs) > 0 {
		return blocked(blockGPUVendor, "waiting for a "+j.WantVendor+" GPU (none is reporting right now)", false)
	}
	if card >= 0 {
		switch d.cardBlock(card) {
		case blockOutsideGPU:
			return d.outsideGPUHold()
		case blockGPUSlot:
			return blocked(blockGPUSlot, fmt.Sprintf("GPU turn queue: the selected card's slots are full (gpu.max_jobs = %d)", limit), true)
		case blockGPUPacking:
			return blocked(blockGPUPacking, "GPU packing: card utilization is at or above gpu.pack_below_util", true)
		}
		// Measured, not feared: the card's smoothed load now plus this job's usual load. Two jobs
		// past 100% only share the card's time (each runs slower, none fails), so the line is 150%:
		// a half-busy card takes a second job (Josh 11/22: data-pow10 held at ~50% busy).
		if now := d.measuredUtil(card) + d.grantedLoad(card); d.cardJobs(card) > 0 && j.PredGPU > 0 && now+j.PredGPU > 150 {
			return blocked(blockGPUPacking, fmt.Sprintf("GPU packing: the card is %.0f%% busy (measured, last 30 s) and this job usually adds %.0f%%: more than 150%% would slow both a lot", now, j.PredGPU), true)
		}
	}
	left -= d.res.VRAMGB
	if card >= 0 && d.idleBackfill && shortJob(j.Ticket) {
		// The card sits idle with jobs waiting and a settled job hasn't touched the VRAM it reserved:
		// a short job runs in it meanwhile (12/22 00:16-01:45: 1-5 minute jobs waited 30-68 minutes
		// behind a 10 GB reservation on a card using 0.5 GB). Its VRAM share stays its own need
		// (vramCap), so it can't crowd that job when it loads; if it does, the ladder stops the newest.
		left += d.untouchedVRAM(card)
	}
	need := d.needOn(j.Ticket, card)
	if j.LearnedVRAM > need && card >= 0 && d.cardJobs(card) > 0 {
		// Its lower --vram holds only on a card of its own: beside another job, what it really took.
		need = math.Max(need, math.Min(j.LearnedVRAM, d.capFor(card, j.Ticket)))
	}
	if d.waitsForAwayOn(j.Ticket, card, need) {
		return blocked(blockHuman, "needs more VRAM than the card frees beside the human's reserve: starts while the human is away", false)
	}
	if ctx.vramSize > 0 && card >= 0 && need > left {
		free := math.Max(0, left)
		why := fmt.Sprintf("needs %.1f GB VRAM, %.1f GB free after the human's reserve", need, free) +
			nearMiss(j.ID, "vram", need, j.VRAMGB, free)
		hold := blocked(blockVRAM, why, d.vramHeldOn(card) >= need-left)
		hold.Card = card
		// Like RAM: a blocked job holds the card for itself (only short jobs pass it) once it has
		// waited order.max_wait_minutes. Before that, any job that fits starts beside it (Josh
		// 11/22: a 3 GB job waited behind an 8.5 GB one that couldn't start).
		overdue := ctx.now.Sub(j.Created).Minutes() >= d.cfg.Order.MaxWaitMinutes
		if _, exists := ctx.vramHeads[card]; !exists && (overdue || outranks(j)) {
			var h Decision
			if d.makeHead(&hold, j, ctx, blockVRAM, &h) {
				if ctx.vramHeads == nil {
					ctx.vramHeads = make(map[int]Decision)
				}
				ctx.vramHeads[card] = h
			}
		}
		return hold
	}
	vramHead, waiting := ctx.vramHeads[card]
	if waiting && !passesHead(j, vramHead) {
		return backfillHold("VRAM on this card", vramHead)
	}
	return Decision{Text: "GPU turn queue", Forecastable: true, Card: card, backfilled: waiting || ramHead.Kind != blockNone}
}

// smallRAMJob: a job needing this little RAM passes a large overdue job's RAM hold (12/20: under
// RAM pressure, 1.5 GB jobs waited while room was kept for a 9 GB one). Small jobs finish and
// free their RAM; the large one still starts as soon as its room is there.
const smallRAMJob = 2.0

func (d *Daemon) ramGate(j *job, ctx *admitCtx, overdue bool) Decision {
	if d.paging() {
		// Windows is paging the human's programs back in: a new job would add to the lag. The RAM
		// ladder moves a job out; starts resume when it stops.
		return blocked(blockRAM, fmt.Sprintf("Windows is paging (%.0f pages read/s from disk, %.1f GB free): no new job starts until it stops", d.pageRate, d.snap.RAMAvailGB), false)
	}
	lone := overdue && ctx.active == 0 && j.NeedRAM <= ctx.ram
	if need := j.NeedRAM + ctx.margin; need > ctx.ram && !lone {
		why := d.waitRAMWhy(j, ctx) + nearMiss(j.ID, "ram", j.NeedRAM, j.RAMGB, ctx.ram-ctx.margin)
		hold := blocked(blockRAM, why, d.ramHeld() >= need-ctx.ram)
		if ctx.settling.Kind != blockNone {
			hold.Forecastable = hold.Forecastable && ctx.settling.Forecastable
			hold.retryIn = ctx.settling.retryIn
		}
		return hold
	}
	return ctx.settling
}

func (d *Daemon) ramHeld() float64 {
	held := 0.0
	for _, j := range d.jobs {
		if j.State == "running" || j.State == "granted" {
			held += j.ramGB + d.reservedRAM(j)
		}
	}
	return held
}

func (d *Daemon) vramHeldOn(card int) float64 {
	held := 0.0
	for _, j := range d.jobs {
		if j.GPU && (j.State == "running" || j.State == "granted") && d.onCard(j, card) {
			held += math.Max(j.vramGB, j.NeedVRAM)
		}
	}
	return held
}

func backfillHold(resource string, head Decision) Decision {
	hold := blocked(blockBackfill, fmt.Sprintf("backfill: %s (bid %d) has waited longest for %s and should start in ~%.0f min; a job of its bid or lower starts ahead of it only if it ends by then (short jobs always may)",
		head.headName, head.headPrio, resource, head.headStart), head.Forecastable)
	hold.retryIn = head.retryIn
	return hold
}

// makeHead turns an overdue job's hold into the backfill head for resource, when its start can be
// predicted from the running jobs' ends. When it can't ("start not forecast": it needs more than
// the running jobs would give back), it reserves nothing for a while: holding the whole line for a
// start no one can foresee froze five bid-7 jobs behind one 6.5 GB job with 4.6 GB free (Josh 11/22).
func (d *Daemon) makeHead(hold *Decision, j *job, ctx *admitCtx, kind BlockKind, head *Decision) bool {
	res := "cpu"
	if j.GPU {
		res = "gpu"
	}
	if d.idleFor(res, ctx.now) >= headIdleCap {
		// Its resource has sat idle this long with jobs waiting: no job holds the line now; jobs that
		// fit start, and the hold returns once the resource is busy again (12/20: GPU idle 43 of 60
		// minutes behind heads).
		return false
	}
	if !d.withinReach(j, ctx, kind, hold.Card) {
		// Out of reach: even with every running job ended it wouldn't fit (the rest is the human's or
		// other programs'), so holding the line gains it nothing and leaves the machine idle (12/20
		// 16:48: nothing running, a 8.3 GB head, 6.9 GB free, twelve smaller jobs waiting). Jobs that
		// fit start; it starts once that room is really there.
		return false
	}
	start, ok := d.expectedStart(j, ctx, kind)
	if waited := ctx.now.Sub(j.Created).Minutes(); waited < d.cfg.Order.MaxWaitMinutes && (!ok || start > headSoonMinutes) {
		// A high bid reserves at once, but only room that frees soon (12/20 17:13: a bid-8 gate
		// lost every freed GB to bid-5 backfill); one further off lets jobs that fit run meanwhile.
		return false
	}
	if !ok {
		// Unknown start: nothing reserved, so jobs that fit keep the machine busy, until the job
		// has waited twice order.max_wait_minutes; then it holds the resource and only short jobs
		// pass, so it can't starve behind a steady stream of jobs that fit.
		if ctx.now.Sub(j.Created).Minutes() < 2*d.cfg.Order.MaxWaitMinutes {
			return false
		}
		start = 0
	}
	h := *hold
	h.headPrio, h.headName, h.headStart = policy.Priority(j.Ticket), j.Name, start
	*head = h
	return true
}

// passesHead: j may start ahead of a backfill head: a higher bid, a short job, or one whose
// declared minutes end before the head is expected to start.
func passesHead(j *job, head Decision) bool {
	// How long it runs: what its runs predict once it has history (12/20: probes declared 35-40
	// minutes and ran 5-6, and waited behind a head due in 27).
	runs := j.Minutes
	if j.PredMinutes > 0 && j.PredMinutes < runs {
		runs = j.PredMinutes
	}
	return policy.Priority(j.Ticket) > head.headPrio || shortJob(j.Ticket) || (runs > 0 && runs <= head.headStart)
}

func (d *Daemon) backoffDecision(j *job, now time.Time) Decision {
	left := d.backoffLeft(j.ID, now)
	if left <= 0 {
		return Decision{}
	}
	backoff := d.backoff[j.ID]
	why := backoff.why
	if why == "" {
		why = "for the human"
	}
	text := fmt.Sprintf("stopped %s ago (%s); tries again in %s (stopped %d time(s) in a row; the wait doubles each time, up to 30 min)",
		now.Sub(backoff.at).Round(time.Second), why, left.Round(time.Second), backoff.n)
	hold := blocked(blockBackoff, text, true)
	hold.retryIn = left
	return hold
}

func (d *Daemon) outsideGPUHold() Decision {
	why := "GPU busy outside firefighter"
	if users := d.busyOutside(); len(users) > 0 {
		why += ": " + strings.Join(users, ", ")
	}
	return blocked(blockOutsideGPU, why, false)
}

// grantedLoad is the usual GPU load of jobs granted on a card that haven't started yet: the card's
// measured load doesn't show them, and with slots set by load, not count, the next job counts them.
func (d *Daemon) grantedLoad(card int) float64 {
	sum := 0.0
	for _, j := range d.jobs {
		if j.GPU && j.State == "granted" && d.onCard(j, card) {
			sum += j.PredGPU
		}
	}
	return sum
}

// withinReach: the room a head job waits for could come from jobs ending: free room plus what
// running jobs hold covers its need.
func (d *Daemon) withinReach(j *job, ctx *admitCtx, kind BlockKind, card int) bool {
	switch kind {
	case blockRAM:
		return ctx.ram+d.ramHeld() >= j.NeedRAM+ctx.margin
	case blockVRAM:
		if card < 0 {
			return true
		}
		_, left := d.cardFor(j.Ticket)
		return left-d.res.VRAMGB+d.vramHeldOn(card) >= d.needOn(j.Ticket, card)
	}
	return true
}

// outranks: a job bid above normal reserves its room as soon as it is the next of its kind and that
// room frees soon, not only once overdue: jobs of lower bid backfill only if they end first.
func outranks(j *job) bool { return policy.Priority(j.Ticket) > policy.BidNormal }

// headSoonMinutes: how soon (minutes) the room a high-bid job waits for must free for it to be
// reserved before it is overdue.
const headSoonMinutes = 20.0

// headIdleCap: the longest a waiting job may hold the line (a backfill head) while its resource
// sits idle with jobs waiting.
const headIdleCap = 10 * time.Minute

// untouchedVRAM: what settled running jobs on the card reserve but have never used (no VRAM
// measured past their start-up).
func (d *Daemon) untouchedVRAM(card int) float64 {
	gb := 0.0
	for _, o := range d.jobs {
		if o.GPU && o.State == "running" && d.onCard(o, card) && o.peakVRAM == 0 && o.workSec > reserveSettle {
			gb += d.reservedVRAM(o)
		}
	}
	return gb
}
