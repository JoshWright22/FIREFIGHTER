package daemon

import (
	"strings"
	"testing"
	"time"
)

// 12/17 (model-release-markets): every --net job waited over an hour on "network turn: another
// download has it". The holder was a --net job suspended for the human's game since 11:15, past
// its download phase: it held the turn while it couldn't download anything.
func TestNetworkTurnOnlyHeldWhileDownloading(t *testing.T) {
	d := testDaemon(t)
	d.cfg.Network.MaxJobs = 1
	d.cfg.Network.PauseInGame = true
	d.netCap, d.netQuietFrom = 100, time.Now().Add(-time.Hour)
	now := time.Now()
	dl := d.addRunning("setup+run", 1, now.Add(-10*time.Minute))
	dl.GPU, dl.Net = false, true
	if why, _ := d.networkHold(); !strings.Contains(why, "another download has it") {
		t.Fatalf("a downloading job holds the turn: %q", why)
	}

	dl.suspended, dl.pausedAt = now, now
	if why, _ := d.networkHold(); why != "" {
		t.Fatalf("a suspended job holds no turn: %q", why)
	}
	dl.suspended, dl.pausedAt = time.Time{}, time.Time{}

	// Past its downloads: quiet for netQuietAfter, then the turn is given back.
	d.observeNetDone(dl, 50, now) // still downloading
	d.observeNetDone(dl, 0.2, now.Add(time.Minute))
	d.observeNetDone(dl, 0.3, now.Add(3*time.Minute))
	if dl.netDone {
		t.Fatal("quiet for 2 min only: still its turn")
	}
	d.observeNetDone(dl, 0.1, now.Add(4*time.Minute+time.Second))
	if !dl.netDone {
		t.Fatal("quiet past netQuietAfter: done downloading")
	}
	if why, _ := d.networkHold(); why != "" {
		t.Fatalf("a job past its downloads holds no turn: %q", why)
	}
	d.user = "game"
	if d.heldForHuman(dl) {
		t.Fatal("its compute isn't held for the human's game")
	}
}

func TestNetworkTurnHasACap(t *testing.T) {
	d := testDaemon(t)
	d.netCap = 100
	now := time.Now()
	j := d.addRunning("busy link", 1, now)
	j.Net = true
	j.workSec = netTurnMax.Seconds() - 1
	d.observeNetDone(j, 80, now) // the human's stream looks like the job's traffic
	if j.netDone {
		t.Fatal("under the cap: still its turn")
	}
	j.workSec, j.workBefore = 60, netTurnMax.Seconds()-60 // most of it under the guard before a restart
	d.observeNetDone(j, 80, now.Add(time.Second))
	if !j.netDone {
		t.Fatal("past netTurnMax of work the turn is given back, busy link or not")
	}
}

func TestNetworkTurnQuietResetsOnTraffic(t *testing.T) {
	d := testDaemon(t)
	d.netCap = 100
	now := time.Now()
	j := d.addRunning("dl", 1, now)
	j.Net = true
	d.observeNetDone(j, 0.1, now)
	d.observeNetDone(j, 40, now.Add(2*time.Minute)) // a second download starts
	d.observeNetDone(j, 0.1, now.Add(4*time.Minute))
	if j.netDone {
		t.Fatal("traffic in between starts the quiet clock over")
	}
}
