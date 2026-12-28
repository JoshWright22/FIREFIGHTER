package daemon

import (
	"os"
	"testing"
	"time"

	"github.com/JoshWright22/firefighter/internal/sysinfo"
)

func TestAtLimit(t *testing.T) {
	limits := []float64{30, 60, 90, 120}
	start := time.UnixMilli(1_798_000_000_000)
	shell := start.UnixMilli()
	late := start.Add(7 * time.Minute).UnixMilli() // firefighter run was the shell's second step
	for _, c := range []struct {
		what       string
		shells     []int64
		seen, gone time.Duration
		want       bool
	}{
		{"stopped at 30 minutes", []int64{shell}, 30*time.Minute - 400*time.Millisecond, 30*time.Minute + 100*time.Millisecond, true},
		{"the shell's age counts, not the command's", []int64{late, shell}, 30 * time.Minute, 30*time.Minute + time.Second, true},
		{"two hours", []int64{shell}, 120*time.Minute + time.Second, 120*time.Minute + 2*time.Second, true},
		{"stopped by hand", []int64{shell}, 17 * time.Minute, 17*time.Minute + time.Second, false},
		{"just before", []int64{shell}, 29*time.Minute + 50*time.Second, 29*time.Minute + 51*time.Second, false},
		{"well after", []int64{shell}, 30*time.Minute + 10*time.Second, 30*time.Minute + 11*time.Second, false},
		{"a slow pass that spans it", []int64{shell}, 29*time.Minute + 55*time.Second, 30*time.Minute + 5*time.Second, true},
		{"no shell known", nil, 30 * time.Minute, 30*time.Minute + time.Second, false},
	} {
		if got := atLimit(&Spawn{Shells: c.shells, seen: start.Add(c.seen)}, limits, start.Add(c.gone)); got != c.want {
			t.Errorf("%s: %v, want %v", c.what, got, c.want)
		}
	}
}

func TestTheSameCommandPicksUpAKeptJob(t *testing.T) {
	d := testDaemon(t)
	now := time.Now()
	me, mine := os.Getpid(), sysinfo.Created(os.Getpid()) // a live process: the runner, and the session
	kept := &Spawn{Req: SpawnRequest{ID: "0a1b2c3d", Cwd: `C:\w`, Args: []string{"--minutes", "40", "--", "py", "a.py"}}, PID: me, PIDAt: mine,
		Owner: me, OwnerAt: mine, Follower: 999999, FollowerAt: 1, Shells: []int64{now.Add(-30 * time.Minute).UnixMilli()}, seen: now.Add(-500 * time.Millisecond)}
	d.st.Spawns = map[string]*Spawn{"0a1b2c3d": kept}
	d.checkFollowers(now)
	if kept.Kept.IsZero() || kept.Follower != 0 || d.st.Spawns["0a1b2c3d"] == nil {
		t.Fatalf("its shell reached 30 minutes: the job goes on: %+v", kept)
	}

	j := d.addRunning("a", 2, now)
	delete(d.jobs, j.ID)
	j.ID = "0a1b2c3d"
	d.jobs[j.ID] = j
	req := SpawnRequest{Cwd: `c:\W`, Args: []string{"--minutes", "60", "--", "py", "a.py"}}
	if d.keptJob(req, me, mine) != kept {
		t.Fatal("the same command in the same folder follows the job still open, whatever its lease")
	}
	other := req
	other.Args = []string{"--", "py", "b.py"}
	if d.keptJob(other, me, mine) != nil || d.keptJob(req, me, mine+1) != nil {
		t.Fatal("another command, or another session, starts its own job")
	}
	kept.follow(me, []int64{mine}, now)
	if d.keptJob(req, me, mine) != nil {
		t.Fatal("a job someone follows already isn't up for taking")
	}
	j.State, kept.Kept = "done", now
	if d.keptJob(req, me, mine) != nil {
		t.Fatal("a finished job isn't picked up: the command runs again")
	}
}
