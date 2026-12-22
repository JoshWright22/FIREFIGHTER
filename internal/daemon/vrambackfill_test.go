package daemon

import (
	"testing"
	"time"
)

// 12/22 00:16-01:45: 1-5 minute vesuvius jobs waited 30-68 minutes behind a running job's 10 GB VRAM
// reservation on a card using 0.5 GB. On an idle card a short job runs in a reservation its job
// hasn't touched; a long one still waits. And no job's VRAM share includes a co-runner's reservation
// (a cache capped only by what the card holds now grows into it before that job loads), though
// never below its own need.
func TestShortJobsUseAnUntouchedVRAMReservation(t *testing.T) {
	d := testDaemon(t)
	now := time.Now()
	g := &d.snap.GPUs[0]
	g.VRAMGB, g.UsedGB = 15.9, 0.5
	d.res.VRAMGB = 1
	big := d.addRunning("final pick", 9, now.Add(-10*time.Minute))
	big.NeedVRAM, big.device, big.workSec = 12.4, 0, 600 // settled, nothing on the card yet
	long := d.addWaiting("long", 1, 60, time.Hour)
	long.NeedVRAM = 3
	short := d.addWaiting("short", 1, 5, time.Hour)
	short.NeedVRAM = 3
	d.admit(now)
	if short.State != "waiting" {
		t.Fatalf("a busy machine keeps the reservation whole: %s", short.State)
	}
	d.idleBackfill = true
	d.admit(now)
	if short.State != "granted" {
		t.Fatalf("idle card: the short job runs in the untouched reservation: %s", d.blocker(short))
	}
	if long.State != "waiting" {
		t.Fatal("a long job still waits for the room")
	}
	short.device = 0
	if c, _ := d.vramCap(short); c > 3.05 {
		t.Fatalf("its share leaves the big job's reservation alone (its own 3 GB need at least): %.1f GB", c)
	}
	if c, _ := d.vramCap(big); c < 11 {
		t.Fatalf("the big job keeps room for its need: %.1f GB", c)
	}
}
