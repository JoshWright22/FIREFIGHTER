package daemon

import (
	"strings"
	"testing"
	"time"

	"github.com/JoshWright22/firefighter/internal/sysinfo"
)

// 12/23 14:13-14:22 (be0ae136): small-verilog's job declared 1.5 GB; its tree held 52 GB of commit
// with under 1 GB of working set. The page file filled C:, commit reached 0 while free RAM was back
// at 9.3 GB, and the guard resumed the job "as RAM is back". Commit near the limit with no disk for
// the page file to grow into is tight whatever RAM says; the job far over its declaration goes
// first; nothing resumes while commit is tight.
func TestARunawayJobIsStoppedWhenThePageFileCantGrow(t *testing.T) {
	d := testDaemon(t)
	now := time.Now()
	d.cfg.Reserve.CommitFreeGB = 3
	d.snap.RAMAvailGB = 9.3 // RAM looks fine
	d.snap.CommitLimitGB, d.snap.CommitMaxGB, d.snap.CommitUsedGB = 90.9, 120, 89.2
	d.disks, d.sysDrives = map[string]sysinfo.Disk{"C:": {Path: "C:", TotalGB: 1862, FreeGB: 40}}, map[string]bool{"C:": true}
	if _, low := d.commitTight(); low {
		t.Fatal("1.7 GB left but 40 GB of disk for the page file: not yet tight")
	}
	d.disks["C:"] = sysinfo.Disk{Path: "C:", TotalGB: 1862, FreeGB: 0.4}
	why, low := d.commitTight()
	if !low || !strings.Contains(why, "can grow only") {
		t.Fatalf("1.7 GB left and a full disk is tight: %q", why)
	}
	runaway := d.addRunning("small-verilog build validation set", 1.5, now.Add(-8*time.Minute))
	runaway.NeedRAM, runaway.ramGB, runaway.commitGB = 1.5, 0.9, 52
	big := d.addRunning("unomi camera", 4, now.Add(-8*time.Minute))
	big.NeedRAM, big.ramGB, big.commitGB, big.Band = 4, 4, 6, runaway.Band+1 // a lower band, normally first
	if !commitBefore(runaway, big) {
		t.Fatal("the job 35x over its declaration goes first")
	}
	held := d.addRunning("hub-apply batch", 0.6, now.Add(-8*time.Minute))
	held.held, held.heldAt, held.heldRAM, held.ramGB = "ram", now.Add(-time.Hour), 0.6, 0
	held.suspended, held.holds = now.Add(-time.Hour), 1
	d.commitActAt = now.Add(time.Minute) // the resume rule alone (commitPressure would ask a job to save and exit)
	d.ramPressure(now, d.ramFloor())
	d.ramPressure(now.Add(10*time.Second), d.ramFloor())
	if held.suspended.IsZero() {
		t.Fatal("not resumed on free RAM while commit is tight")
	}
}
