package daemon

import (
	"testing"
	"time"
)

// 12/17 13:51 and 12/21 10:57: a guard restart gave running jobs a fresh lease. The next guard gets
// each one's start and the time it spent paused (a pause still going counts too), so a rejoined job
// is neither given extra time nor billed past its lease for pauses that were the guard's doing.
func TestRunningJobsKeepTheirStartAndPausesAcrossARestart(t *testing.T) {
	d := testDaemon(t)
	now := time.Now()
	j := d.addWaiting("long eval", 5, 45, time.Minute)
	j.State, j.Started, j.ClientPID = "running", now.Add(-30*time.Minute), 4242
	j.pausedTotal = 5 * time.Minute
	j.pausedAt = now.Add(-2 * time.Minute)
	o := d.openJobs(now)[j.ID]
	if !o.Started.Equal(j.Started) {
		t.Fatalf("start saved: %v, want %v", o.Started, j.Started)
	}
	if !o.Created.Equal(j.Created) {
		t.Fatalf("queue time saved: %v, want %v", o.Created, j.Created)
	}
	if o.PausedSec != 7*60 {
		t.Fatalf("paused time saved, the current pause too: %.0f s, want 420", o.PausedSec)
	}
}
