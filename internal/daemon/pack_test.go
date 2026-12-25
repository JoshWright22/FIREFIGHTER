package daemon

import (
	"strings"
	"testing"
	"time"

	"github.com/JoshWright22/firefighter/internal/policy"
	"github.com/JoshWright22/firefighter/internal/sysinfo"
)

// 12/20 (agent-loop-lab; Josh: "firefighter should without having any input from me or agents
// maximize the usage of all my memory, cpu and gpu"): CPU sat idle 37 of 60 minutes and the GPU
// idled while jobs waited behind declared sizes their history said they never reach.

func TestDeclaredCPUsAreAHintOnceMeasured(t *testing.T) {
	d := testDaemon(t)
	tk := policy.Ticket{Project: "p", CmdHash: "bench", CPUs: 8, Minutes: 10}
	d.fillNeeds(&tk)
	if tk.NeedCPU != 8 {
		t.Fatalf("no history: the declared 8 CPUs are the claim, got %.1f", tk.NeedCPU)
	}
	d.finishRun("bench", false, 2, 0, 4.2, 0, 0, false)
	d.fillNeeds(&tk)
	if tk.NeedCPU < 4 || tk.NeedCPU > 4.5 {
		t.Fatalf("measured 4.2: that is the claim, not the declared 8 (got %.1f)", tk.NeedCPU)
	}
}

func TestRunningJobsCountMeasuredCPU(t *testing.T) {
	d := testDaemon(t)
	j := d.addRunning("screen", 2, time.Now().Add(-10*time.Minute))
	j.GPU, j.NeedCPU = false, 8.5
	j.workSec, j.cpuSec, j.cpuNow = 30, 30, 1
	if got := d.cpuHeld(j); got != 8.5 {
		t.Fatalf("starting up: its claim counts (8.5), got %.1f", got)
	}
	j.workSec, j.cpuSec = 600, 1200 // a mean of 2 CPUs
	if got := d.cpuHeld(j); got != 2 {
		t.Fatalf("settled: what it measurably uses (2), got %.1f", got)
	}
	j.cpuNow = 6
	if got := d.cpuHeld(j); got != 6 {
		t.Fatalf("busier now than its mean: now counts (6), got %.1f", got)
	}
	j.suspended = time.Now()
	if got := d.cpuHeld(j); got != 0 {
		t.Fatalf("suspended: no CPU, got %.1f", got)
	}
}

func TestGPUJobDoesntWaitOnTheCPULine(t *testing.T) {
	d := testDaemon(t)
	busy := d.addRunning("cpu hog", 1, time.Now().Add(-time.Minute))
	busy.GPU, busy.NeedCPU, busy.cpuNow = false, 40, 40
	g := d.addWaiting("lgbm2 gpu", 1, 10, time.Minute)
	g.NeedCPU = 1
	if why := d.cpuWhy(g); why != "" {
		t.Fatalf("a GPU job using ~1 CPU waits on the GPU line only: %q", why)
	}
	c := d.addWaiting("cpu job", 1, 10, time.Minute)
	c.GPU, c.NeedCPU = false, 4
	if why := d.cpuWhy(c); why == "" {
		t.Fatal("a CPU job still waits for CPUs")
	}
}

func TestCPUWaitSuggestsFewerThreads(t *testing.T) {
	d := testDaemon(t)
	room := d.cpuRoom()
	busy := d.addRunning("other", 1, time.Now().Add(-time.Minute))
	busy.GPU, busy.NeedCPU, busy.cpuNow = false, room-3, room-3
	c := d.addWaiting("bench", 1, 10, time.Minute)
	c.GPU, c.CPUs, c.NeedCPU = false, 8, 8
	why := d.cpuWhy(c)
	if !strings.Contains(why, "would start now with --cpus 3 (declared 8): firefighter amend "+c.ID+" --cpus 3") {
		t.Fatalf("the do-line names the --cpus that fits: %q", why)
	}
}

func TestMeasuredRAMBeatsALargerDeclaration(t *testing.T) {
	d := testDaemon(t)
	d.finishRun("lgbm2", true, 3.0, 2.0, 1, 50, 0, false)
	tk := policy.Ticket{Project: "p", CmdHash: "lgbm2", GPU: true, RAMGB: 5, VRAMGB: 6, Minutes: 20}
	d.fillNeeds(&tk)
	if tk.NeedRAM > 3.0*1.25 {
		t.Fatalf("one run peaked at 3 GB: need %.2f, want ~3.6, not the declared 5", tk.NeedRAM)
	}
	if tk.NeedVRAM > 2.0*1.25 {
		t.Fatalf("one run peaked at 2 GB VRAM: need %.2f, want ~2.4, not the declared 6", tk.NeedVRAM)
	}
}

func TestIdleMachineDropsSettledReservations(t *testing.T) {
	d := testDaemon(t)
	now := time.Now()
	r := d.addRunning("screen", 8, now.Add(-10*time.Minute))
	r.ramGB, r.peakRAM, r.workSec = 3, 3, reserveSettle+30 // settled at 3 of its 8 GB, still decaying
	fresh := d.addRunning("just started", 4, now)
	fresh.ramGB, fresh.workSec = 0.5, 10
	if got := d.reservedRAM(r); got < 0.44 || got > 0.46 {
		t.Fatalf("busy machine, settled: 15%% over its 3 GB peak to grow into (0.45), got %.2f", got)
	}
	// The GPU sits idle with a job waiting for longer than idleBackfillAfter.
	w := d.addWaiting("lgbm2", 3.9, 20, time.Minute)
	d.sampleUtil(now.Add(-idleBackfillAfter-time.Second), 1)
	d.sampleUtil(now, 1)
	if !d.idleBackfill {
		t.Fatal("GPU idle with a job waiting past idleBackfillAfter: backfill on")
	}
	if got := d.reservedRAM(r); got != 0 {
		t.Fatalf("settled job: only what it holds counts while the machine idles, got %.2f", got)
	}
	if got := d.reservedRAM(fresh); got < 3.4 {
		t.Fatalf("a job still starting keeps its reservation, got %.2f", got)
	}
	w.State = "running" // nothing waits now: the next sample turns it off
	d.sampleUtil(now.Add(time.Second), 1)
	if d.idleBackfill {
		t.Fatal("no job waiting: backfill off")
	}
}

// Paging is lag: hard faults with RAM near the human's floor count as RAM pressure (the ladder
// moves a job's RAM out); the same paging with plenty free (a game loading a level) doesn't.
func TestPagingNearTheFloorIsPressure(t *testing.T) {
	d := testDaemon(t)
	d.addRunning("job", 3, time.Now().Add(-time.Minute))
	floor := d.ramFloor()
	d.pageRate = pagingPagesPerSec + 100
	d.snap.RAMAvailGB = floor + 1
	if !d.paging() {
		t.Fatal("paging hard with RAM near the floor: pressure")
	}
	d.snap.RAMAvailGB = floor + pagingNearFloorGB + 5
	if d.paging() {
		t.Fatal("paging with plenty of RAM free: a program reading its files, not pressure")
	}
	d.snap.RAMAvailGB, d.pageRate = floor+1, pagingPagesPerSec-100
	if d.paging() {
		t.Fatal("little paging: no pressure")
	}
}

// 12/20 16:38: a job suspended for paging kept its GPU slot and 4.5 GB reserved while five GPU
// jobs waited on a card 2-3% busy with 11 GB of VRAM free.
func TestSuspendedJobHoldsNoSlotOrRoom(t *testing.T) {
	d := testDaemon(t)
	now := time.Now()
	s := d.addRunning("sketch2", 4.5, now.Add(-10*time.Minute))
	s.ramGB = 0.2
	if d.cardJobs(0) != 1 {
		t.Fatal("a running GPU job holds a slot")
	}
	s.suspended, s.pausedAt = now, now // suspended for a game
	if d.cardJobs(0) != 0 || d.reservedRAM(s) != 0 || d.reservedVRAM(s) != 0 {
		t.Fatalf("suspended: no slot (%d), no RAM (%.1f) or VRAM (%.1f) reserved", d.cardJobs(0), d.reservedRAM(s), d.reservedVRAM(s))
	}
	s.held, s.heldAt, s.heldRAM = "ram", now, 4.5 // suspended to free RAM, just now
	if d.reservedRAM(s) < 4 {
		t.Fatalf("just suspended for RAM: room to take it back soon, got %.1f", d.reservedRAM(s))
	}
	if d.ramSettling(now).Kind != blockRAM {
		t.Fatal("just suspended for RAM: it resumes first, nothing new starts")
	}
	s.heldAt = now.Add(-heldRoomFor - time.Second)
	if d.reservedRAM(s) != 0 {
		t.Fatalf("suspended for RAM past heldRoomFor: the room goes to jobs that can run, got %.1f", d.reservedRAM(s))
	}
	// 12/25 16:24-16:37: suspended 4.4 GB, couldn't fit back, and held every start with 8 GB free.
	if k := d.ramSettling(now); k.Kind != blockNone {
		t.Fatalf("suspended for RAM past heldRoomFor: jobs that fit start, got %q", k.Text)
	}
}

func TestGPUSlotsFollowMeasuredLoad(t *testing.T) {
	d := testDaemon(t)
	now := time.Now()
	d.cfg.GPU.MaxJobs = 2
	for i := 0; i < 2; i++ {
		d.addRunning("small xgb", 0.5, now.Add(-time.Minute))
	}
	d.cardUtil[0] = 3
	if k := d.cardBlock(0); k != blockNone {
		t.Fatalf("2 jobs on a card 3%% busy: a third joins, got %v", k)
	}
	d.cardUtil[0] = 90
	if k := d.cardBlock(0); k != blockGPUSlot {
		t.Fatalf("past gpu.max_jobs on a busy card: full, got %v", k)
	}
	d.cardUtil[0] = 3
	for i := 0; i < gpuHardCap-2; i++ {
		d.addRunning("more", 0.5, now.Add(-time.Minute))
	}
	if k := d.cardBlock(0); k != blockGPUSlot {
		t.Fatalf("%d jobs: the hard cap holds however idle the card, got %v", gpuHardCap, k)
	}
}

func TestSmallJobsPassAndPagingHoldsStarts(t *testing.T) {
	d := testDaemon(t)
	now := time.Now()
	head := d.addWaiting("big 9 GB", 25, 30, 2*time.Hour)
	head.GPU = false
	small := d.addWaiting("small", 1.5, 30, time.Minute)
	small.GPU = false
	d.admit(now)
	if small.State != "granted" {
		t.Fatalf("a 1.5 GB job passes a 25 GB job's RAM hold: %s", d.blocker(small))
	}
	d.addRunning("job", 2, now.Add(-time.Minute))
	d.pageRate, d.snap.RAMAvailGB = pagingPagesPerSec+100, d.ramFloor()+1
	late := d.addWaiting("late", 0.5, 30, time.Minute)
	late.GPU = false
	d.admit(now)
	if late.State != "waiting" || !strings.Contains(d.blocker(late), "Windows is paging") {
		t.Fatalf("paging: no new start, got %s (%s)", late.State, d.blocker(late))
	}
}

// 12/20 16:42: commit 51.3 of 52.6 GB; two suspended first runs held 7.0 and 6.3 GB of commit with
// almost no RAM. Commit nearly used up asks the job holding the most to save and exit (requeued),
// suspended ones first; suspending can't free commit.
func TestCommitPressureEndsASuspendedJob(t *testing.T) {
	d := testDaemon(t)
	now := time.Now()
	d.cfg.Reserve.CommitFreeGB = 3
	d.snap.CommitLimitGB, d.snap.CommitMaxGB, d.snap.CommitUsedGB = 52.6, 52.6, 51.3
	run := d.addRunning("running", 3, now.Add(-time.Minute))
	run.ramGB = 3
	sus := d.addRunning("suspended first run", 4, now.Add(-time.Minute))
	sus.ramGB, sus.heldRAM, sus.held, sus.heldAt, sus.suspended = 0.1, 7, "ram", now, now
	d.commitPressure(now)
	d.commitPressure(now.Add(commitPressureFor + time.Second))
	if sus.checkpoint.IsZero() || !run.checkpoint.IsZero() {
		t.Fatalf("the suspended job holding 7 GB of commit is asked to exit (%v), the running one isn't (%v)", sus.checkpoint, run.checkpoint)
	}
	d.commitPressure(now.Add(commitPressureFor + 2*time.Second))
	if !run.checkpoint.IsZero() {
		t.Fatal("one job per commitActEvery")
	}
	d.snap.CommitUsedGB = 40
	other := d.addRunning("other", 3, now)
	other.ramGB = 3
	d.commitPressure(now.Add(time.Hour))
	if !other.checkpoint.IsZero() {
		t.Fatal("commit room is back: nothing more")
	}
}

// Josh 12/20: "firefighter should just be managing usage to keep the other apps functioning
// normal, it shouldn't be stopping what an agent is trying to do". RAM short of the floor slows a
// job (working-set cap) instead of suspending it; suspension is for critical RAM or a stalled window.
func TestPressureSlowsJobsBeforeStoppingThem(t *testing.T) {
	if !sysinfo.CanTrim {
		t.Skip("working-set caps are Windows-only")
	}
	d := testDaemon(t)
	now := time.Now()
	j := d.addRunning("screen", 6, now.Add(-10*time.Minute))
	j.ramGB = 6
	d.snap.RAMAvailGB = d.ramFloor() - 1 // short, not critical
	d.ramLow = now.Add(-time.Minute)
	d.hungAt, d.hungSince = now, time.Time{} // the human's window responds
	d.ladder(now)
	if j.squeezeLevel != 1 || !j.suspended.IsZero() || j.held != "" {
		t.Fatalf("short of the floor: slowed (level %d), not suspended (held %q)", j.squeezeLevel, j.held)
	}
	if n := strings.Join(d.notes(now), "\n"); !strings.Contains(n, "1 job(s) slowed") || !strings.Contains(n, "0 suspended") {
		t.Fatalf("status counts it: %q", n)
	}
	// The human's window stops responding: now it is suspended.
	later := now.Add(squeezeEvery / 2)
	d.hungAt, d.hungSince = later, later.Add(-stallFor-time.Second)
	d.lastHold = time.Time{}
	d.ladder(later)
	if j.held != "ram" {
		t.Fatalf("the human's window hung: suspended, got held %q", j.held)
	}
}

// 12/20 17:13: a bid-8 gate (#1, ~7.5 GB) never started: every GB that freed went to bid-5
// backfill. A job bid above normal reserves its room once it frees soon: lower bids backfill only
// if they end first, small ones included.
func TestHighBidHeadReservesRoomThatFreesSoon(t *testing.T) {
	d := testDaemon(t)
	now := time.Now()
	d.snap.RAMAvailGB = d.ramFloor() + 4 // 4 GB free for jobs
	run := d.addRunning("screen", 6, now.Add(-50*time.Minute))
	run.ramGB, run.GPU, run.Minutes = 6, false, 60 // its lease ends in ~10 min, freeing 6 GB
	gate := d.addWaiting("gate", 7.5, 30, time.Minute)
	gate.GPU, gate.Bid = false, 8
	long := d.addWaiting("long screen", 3, 60, time.Minute)
	long.GPU = false
	small := d.addWaiting("small long", 1.5, 60, time.Minute)
	small.GPU = false
	quick := d.addWaiting("quick", 2, 5, time.Minute)
	quick.GPU = false
	d.admit(now)
	if gate.State != "waiting" {
		t.Fatalf("gate can't fit yet: %s", gate.State)
	}
	if long.State != "waiting" || small.State != "waiting" {
		t.Fatalf("lower bids that outlast the gate's start wait: long %s, small %s (%s)", long.State, small.State, d.blocker(small))
	}
	if quick.State != "granted" {
		t.Fatalf("a job that ends before the gate starts backfills: %s", d.blocker(quick))
	}
}

// 12/20 18:50: commit 54.3 of 55.1 GB while the human gamed and Windows paged 6,681 pages/s; a job
// suspended for RAM held 8 GB of commit for 19 minutes. With the page file allowed to grow, room
// "at its largest" looked fine. Near the current limit with paging, the suspended job is asked to
// save and exit.
func TestCommitNearItsCurrentLimitWhilePaging(t *testing.T) {
	d := testDaemon(t)
	now := time.Now()
	d.cfg.Reserve.CommitFreeGB = 3
	d.snap.CommitLimitGB, d.snap.CommitMaxGB, d.snap.CommitUsedGB = 55.1, 120, 54.3
	sus := d.addRunning("speed s9 diag", 2.7, now.Add(-20*time.Minute))
	sus.ramGB, sus.heldRAM, sus.held, sus.heldAt, sus.suspended = 0, 8, "ram", now.Add(-19*time.Minute), now.Add(-19*time.Minute)
	if _, low := d.commitTight(); low {
		t.Fatal("near the current limit but no RAM shortage or paging: the page file may grow")
	}
	d.pageRate, d.snap.RAMAvailGB = 6681, d.ramFloor()+1
	if why, low := d.commitTight(); !low || !strings.Contains(why, "54.3 of 55.1") {
		t.Fatalf("paging near the current limit is tight: %q", why)
	}
	d.commitPressure(now)
	d.commitPressure(now.Add(commitPressureFor + time.Second))
	if sus.checkpoint.IsZero() {
		t.Fatal("the suspended job holding 8 GB of commit is asked to save and exit")
	}
	if n := strings.Join(d.notes(now), "\n"); !strings.Contains(n, "commit is at 54.3 of 55.1 GB") {
		t.Fatalf("status warns: %q", n)
	}
}

// Josh 12/20 19:05, in a game with 16 GPU jobs held: "keep working". In a game GPU jobs are granted
// (idle GPU priority, the game's VRAM reserve kept free) unless gpu.hold_in_game.
func TestGameDoesntHoldGPUJobs(t *testing.T) {
	d := testDaemon(t)
	now := time.Now()
	d.user = "game"
	d.cfg.Reserve.Game.PauseGPU = true
	j := d.addWaiting("strela gate", 2, 20, time.Minute)
	j.NeedVRAM = 4.4
	d.admit(now)
	if j.State != "granted" {
		t.Fatalf("in a game a GPU job runs beside it: %s", d.blocker(j))
	}
	d.cfg.GPU.HoldInGame = true
	k := d.addWaiting("held", 2, 20, time.Minute)
	d.admit(now)
	if k.State != "waiting" || !strings.Contains(d.blocker(k), "the human needs the GPU") {
		t.Fatalf("gpu.hold_in_game restores the hold: %s %s", k.State, d.blocker(k))
	}
}

// 12/20 19:20: sirius probes (2 GB, declared 35-40 min, ran 5-6) waited behind a head due in 27
// min, and the GPU sat idle 43 of 60 minutes behind heads. A job passes a head when its predicted
// run ends first, and no head holds a resource that has sat idle headIdleCap with jobs waiting.
func TestHeadsUsePredictedRunsAndExpireWhenIdle(t *testing.T) {
	d := testDaemon(t)
	j := d.addWaiting("probe", 2, 40, time.Minute)
	j.PredMinutes = 6
	if !passesHead(j, Decision{headPrio: 5, headStart: 27}) {
		t.Fatal("a 6-minute predicted run ends before a head due in 27 min: it passes")
	}
	j.PredMinutes = 40
	if passesHead(j, Decision{headPrio: 5, headStart: 27}) {
		t.Fatal("a 40-minute run doesn't")
	}
	now := time.Now()
	d.st.Util = map[string]*UtilLog{"gpu": {IdleNow: true, IdleSince: now.Add(-headIdleCap - time.Minute)}}
	head := d.addWaiting("orion smoke", 7, 30, 3*time.Hour)
	hold := blocked(blockRAM, "needs 7 GB", true)
	var h Decision
	if d.makeHead(&hold, head, &admitCtx{now: now}, blockRAM, &h) {
		t.Fatal("the GPU idle past headIdleCap with jobs waiting: no head holds it")
	}
}
