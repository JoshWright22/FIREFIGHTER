package daemon

// Network admission and human bandwidth protection.

import (
	"fmt"
	"time"
)

// netMeasure is how long the human's own traffic is measured, with no network job running, before
// the next download may start (after the last one ends, and after the daemon starts).
const netMeasure = 30 * time.Second

// networkHold returns the reason and whether only the human's measured share holds the job back.
// Overdue jobs may bypass that estimate: the link's size is learned and may be too small at first.
func (d *Daemon) networkHold() (why string, humanOnly bool) {
	c := d.cfg.Network
	n := 0
	for _, j := range d.jobs {
		if d.holdsNet(j) {
			n++
		}
	}
	switch {
	case c.MaxJobs > 0 && n >= c.MaxJobs:
		return "network turn: another download has it", false
	case d.user == "game" && c.PauseInGame:
		return "network: the human is gaming (latency)", false
	case n == 0 && time.Since(d.netQuietFrom) < netMeasure:
		return "network: measuring the human's own traffic first (30 s)", false
	case d.netCap > 1 && d.netHuman > d.netCap*c.HumanBusyPct/100:
		return fmt.Sprintf("network: the human is using %.0f of ~%.0f Mbps", d.netHuman, d.netCap), true
	}
	return "", false
}

// netQuietAfter: a network job whose traffic stayed under netQuietMbps this long is past its
// downloads (the rest of its run is compute) and gives the network turn back.
const netQuietAfter = 3 * time.Minute

// netTurnMax: the longest a network job keeps the turn (working time). Traffic can't be told apart
// per process: with the human streaming or gaming, the link never looks quiet, and a job past its
// downloads held the turn all afternoon (12/17). After this, the next download may start beside it.
const netTurnMax = 20 * time.Minute

// holdsNet says whether a job holds the network turn: a network job granted or running, and
// downloading. A suspended or paused one doesn't (12/17: a --net job suspended for a game held the
// turn for over an hour while six downloads waited), nor one whose downloads are done.
func (d *Daemon) holdsNet(j *job) bool {
	if !j.Net || (j.State != "running" && j.State != "granted") {
		return false
	}
	return j.State == "granted" || (j.suspended.IsZero() && j.pausedAt.IsZero() && !j.netDone)
}

// netQuietMbps: a network job's traffic below this (beyond the human's) is no download.
func (d *Daemon) netQuietMbps() float64 { return max(1, 0.02*d.netCap) }

// observeNetDone marks a running network job done downloading once its traffic stayed quiet for
// netQuietAfter (rate: the link's traffic beyond the human's, Mbps).
func (d *Daemon) observeNetDone(j *job, rate float64, now time.Time) {
	if j.netDone {
		return
	}
	if j.workBefore+j.workSec >= netTurnMax.Seconds() {
		j.netDone = true
		logf("%s: held the network turn for %s: the next download may start beside it", j.Name, netTurnMax)
		return
	}
	if rate >= d.netQuietMbps() {
		j.netQuietAt = time.Time{}
		return
	}
	if j.netQuietAt.IsZero() {
		j.netQuietAt = now
		return
	}
	if now.Sub(j.netQuietAt) >= netQuietAfter {
		j.netDone = true
		logf("%s: no download for %s: its network turn goes to the next download", j.Name, netQuietAfter)
	}
}
