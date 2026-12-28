package daemon

import (
	"strings"
	"testing"
	"time"
)

// Josh 12/27: "unomi still hasnt run ... make sure they both get a chance with the hardware".
// UNOMi's 5.6 GB job waited behind a stream of small AtOMoC jobs that took the RAM as it freed.
func TestAProjectWithNothingOnStageGetsItsTurn(t *testing.T) {
	d := testDaemon(t)
	now := time.Now()
	run := d.addRunning("atomic fights", 4, now.Add(-20*time.Minute)) // ends in about 40 minutes
	run.Project = "atomic"
	d.snap.RAMAvailGB = 8 // 5.4 GB for jobs: the big one (5.6 + margin) waits for the fights to end
	d.st.Accounts = nil   // no spending on either side: the order is not what decides here
	big := d.addWaiting("unomi pipeline", 5.6, 60, 5*time.Minute)
	big.Project = "unomi"
	small := func(name, project string, minutes float64) *job {
		j := d.addWaiting(name, 0.8, minutes, 30*time.Minute) // waiting longer than the big one
		j.Project, j.GPU = project, false
		return j
	}
	known := func(j *job) *job { d.st.History[histKey(j.Ticket)] = &History{Runs: 1}; return j }

	first := known(small("atomic one", "atomic", 90))
	d.admit(now)
	if first.State != "granted" {
		t.Fatalf("before its turn, a small job still passes: %s (%s)", first.State, d.blocker(first))
	}

	big.Created = now.Add(-fairTurnAfter - time.Minute)
	second := known(small("atomic two", "atomic", 90))
	close := known(small("atomic close", "atomic", 30)) // would end just before the guessed start
	short := known(small("atomic short", "atomic", 5))
	other := known(small("third project", "third", 90))
	d.admit(now)
	if big.State != "waiting" {
		t.Fatalf("the big job can't fit yet: %s", big.State)
	}
	if second.State != "waiting" || close.State != "waiting" {
		t.Fatal("a project with jobs on stage took the RAM the other project's job waits for")
	}
	if why := d.blocker(second); !strings.Contains(why, "nothing of its project running") {
		t.Fatalf("blocker: %s", why)
	}
	if short.State != "granted" {
		t.Fatalf("a job that ends first may pass: %s (%s)", short.State, d.blocker(short))
	}
	if other.State != "granted" {
		t.Fatalf("a project with nothing on stage isn't held: %s (%s)", other.State, d.blocker(other))
	}

	// The room is there: the big one starts, ahead of the small one that waited longer.
	d.snap.RAMAvailGB = 14
	d.admit(now)
	if big.State != "granted" {
		t.Fatalf("the big job should start now: %s (%s)", big.State, d.blocker(big))
	}
	// Its project has had its turn: its next job holds nothing.
	next := known(d.addWaiting("unomi next", 5.6, 60, time.Hour))
	next.Project = "unomi"
	if d.fairTurn(next, now) {
		t.Fatal("a project on stage has no turn to claim")
	}
}
