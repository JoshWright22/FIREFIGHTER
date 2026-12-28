package daemon

import (
	"testing"
	"time"

	"github.com/JoshWright22/firefighter/internal/policy"
)

// 12/27: UNOMi's one-process run (--vram 5.5) waited behind 9.2 GB, the figure learned from the
// two-process run of the same script (declared 8.2, took 7.7), with 8.7 GB free on an idle card.
func TestAnotherVariantOfAScriptIsBelieved(t *testing.T) {
	ticket := func(cmd string, vram float64) *policy.Ticket {
		return &policy.Ticket{Project: "unomi", CmdHash: "fullrun", Command: cmd, GPU: true, Minutes: 8, RAMGB: 5, VRAMGB: vram}
	}
	const two, one = "python fullrun.py run new --procs 2", "python fullrun.py run old"
	learned := func(declared, peak float64, cmd string, vram float64) float64 {
		d := testDaemon(t)
		r := ticket(two, declared)
		h := &History{Finished: true}
		d.st.History[histKey(r)] = h
		for i := 0; i < 3; i++ {
			d.learnRun(h, &job{Ticket: r, endedOK: true, peakRAM: 4, peakVRAM: peak, workSec: 480}, time.Now())
		}
		n := ticket(cmd, vram)
		d.fillNeeds(n)
		if n.NeedVRAM != vram {
			t.Fatalf("alone on the card its declaration counts: need %.1f, want %.1f", n.NeedVRAM, vram)
		}
		return n.LearnedVRAM
	}
	if l := learned(8.2, 7.7, one, 5.5); l != 0 {
		t.Errorf("other arguments, a smaller declaration, runs that kept to theirs: believed, got %.1f counted", l)
	}
	if l := learned(8.2, 7.7, two, 5.5); l < 7.7 {
		t.Errorf("the very command that took 7.7 GB is not believed at 5.5: %.1f", l)
	}
	if l := learned(6, 7.7, one, 5.5); l < 7.7 {
		t.Errorf("a command whose runs took more than declared is not believed: %.1f", l)
	}
	if l := learned(0, 7.7, one, 5.5); l < 7.7 {
		t.Errorf("a peak nobody declared says nothing about this variant: %.1f", l)
	}
}
