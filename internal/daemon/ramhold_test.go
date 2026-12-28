package daemon

import (
	"math"
	"testing"
	"time"
)

// 12/25 2:02 PM: ComfyUI (8a7127a6) peaked at 1 GB loading, then held 0.1 GB for an hour with 1.0 GB
// still kept for it while 20 jobs waited on RAM. A settled job's reservation follows its recent peak:
// all of it right after the peak, half the gap ten minutes on, next to nothing after an hour.
func TestASettledJobsReservationFallsBackToWhatItHolds(t *testing.T) {
	d := testDaemon(t)
	j := d.addRunning("comfyui", 0, time.Now().Add(-time.Hour))
	j.NeedRAM, j.workSec = 2, 3600
	j.Minutes = 120 // an hour in, well within its lease: past it nothing is reserved
	j.ramGB = 1.0
	j.trackHold(2)
	j.ramGB = 0.1
	j.trackHold(2)
	if r := d.reservedRAM(j); math.Abs(r-(1.15-0.1)) > 0.02 {
		t.Fatalf("right after its peak it keeps room to get back there: %.2f GB, want ~1.05", r)
	}
	for s := 0; s < 600; s += 2 {
		j.trackHold(2)
	}
	if r := d.reservedRAM(j); math.Abs(r-(0.55*1.15-0.1)) > 0.03 {
		t.Fatalf("ten minutes on: %.2f GB, want ~0.53 (half the gap)", r)
	}
	for s := 0; s < 3000; s += 2 {
		j.trackHold(2)
	}
	if r := d.reservedRAM(j); r > 0.05 {
		t.Fatalf("an hour at 0.1 GB still keeps %.2f GB for it", r)
	}
	// It grows again: the reservation follows at once (and the ladder has the rest).
	j.ramGB = 1.5
	j.trackHold(2)
	if j.ramHold != 1.5 {
		t.Fatalf("hold %.2f after growing to 1.5", j.ramHold)
	}
	// A job still starting up keeps its whole need, whatever it holds.
	k := d.addRunning("loading", 0.2, time.Now())
	k.NeedRAM, k.workSec = 3, 30
	k.trackHold(2)
	if r := d.reservedRAM(k); math.Abs(r-2.8) > 0.01 {
		t.Fatalf("a starting job keeps its need: %.2f, want 2.8", r)
	}
}
