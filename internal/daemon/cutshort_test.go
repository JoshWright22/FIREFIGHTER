package daemon

import (
	"testing"
	"time"

	"github.com/JoshWright22/firefighter/internal/policy"
)

// 12/27: UNOMi's whole-pipeline run crashed before its GPU step at 1.6 GB RAM and 0.2 GB VRAM; the
// next one declared 6.5 and 5.5 and was admitted at 1.9 and 0.2, with other jobs let in on top.
// A run cut short shows how much a command needs at least, never that it needs less.
func TestARunCutShortDoesNotShrinkTheNeed(t *testing.T) {
	d := testDaemon(t)
	ticket := func() *policy.Ticket {
		return &policy.Ticket{Project: "unomi", CmdHash: "whole", GPU: true, Minutes: 16, RAMGB: 6.5, VRAMGB: 5.5}
	}
	run := func(ok bool, ram, vram float64) {
		k := histKey(ticket())
		h := d.st.History[k]
		if h == nil {
			h = &History{}
			d.st.History[k] = h
		}
		h.Finished = h.Finished || ok
		d.learnRun(h, &job{Ticket: ticket(), endedOK: ok, peakRAM: ram, peakVRAM: vram, workSec: 60}, time.Now())
	}
	need := func() (float64, float64) {
		n := ticket()
		d.fillNeeds(n)
		return n.NeedRAM, n.NeedVRAM
	}
	for i := 0; i < 4; i++ { // enough crashes to count as a warm history
		run(false, 1.6, 0.2)
		if ram, vram := need(); ram < 6.5 || vram < 5.5 {
			t.Fatalf("after %d crashed run(s): need %.1f GB RAM, %.1f GB VRAM; want the declared 6.5 and 5.5", i+1, ram, vram)
		}
	}
	// A run that ends well is the measurement: a larger declaration is a hint again.
	run(true, 3, 4)
	if ram, vram := need(); ram > 5 || ram < 3 || vram > 5.4 || vram < 4 {
		t.Fatalf("after a finished run at 3 and 4 GB: need %.1f and %.1f", ram, vram)
	}
	// And crashes after it don't pull that back down.
	for i := 0; i < 30; i++ {
		run(false, 0.1, 0)
	}
	if ram, vram := need(); ram < 3 || vram < 4 {
		t.Fatalf("30 early crashes shrank it to %.1f and %.1f", ram, vram)
	}
}
