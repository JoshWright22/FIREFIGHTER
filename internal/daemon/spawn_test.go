package daemon

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/JoshWright22/firefighter/internal/sysinfo"
)

func TestSpawnArgs(t *testing.T) {
	ok := [][]string{{"--minutes", "5", "--", "py", "x.py"}, {"--", "cmd"}}
	for _, a := range ok {
		if err := spawnArgs(a); err != nil {
			t.Errorf("%v: %v", a, err)
		}
	}
	bad := [][]string{{"--minutes", "5"}, {"--minutes", "5", "--"}, {"--log", "C:/x", "--", "cmd"},
		{"--id=0a1b2c3d", "--", "cmd"}, {"-detach", "--", "cmd"}}
	for _, a := range bad {
		if spawnArgs(a) == nil {
			t.Errorf("%v must be refused", a)
		}
	}
	// A job's own flags after -- are its business.
	if err := spawnArgs([]string{"--", "tool", "--log", "x", "--id", "y"}); err != nil {
		t.Errorf("flags after -- belong to the command: %v", err)
	}
}

// runnerExits has the test's clean-up wait for a runner it started: while that lives, its log is open
// and Windows won't delete the test's folder (CI 12/28, windows-11-arm).
func runnerExits(t *testing.T, sp *Spawn) {
	t.Cleanup(func() {
		for end := time.Now().Add(20 * time.Second); sysinfo.Same(sp.PID, sp.PIDAt) && time.Now().Before(end); {
			time.Sleep(20 * time.Millisecond)
		}
	})
}

// 12/20 17:38: a guard restart lost three queued detached jobs: their runners died with the old
// guard. The next guard starts a vanished runner again, same id, after respawnGrace, and never one
// whose job finished or is still open.
func TestLostRunnerIsStartedAgain(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("the guard starts runners on Windows only")
	}
	d := testDaemon(t)
	d.runnerExe = filepath.Join(os.Getenv("SystemRoot"), "System32", "whoami.exe") // exits at once, harmlessly
	now := time.Now()
	d.started = now.Add(-time.Minute)
	cwd := t.TempDir()
	lost := &Spawn{Req: SpawnRequest{ID: "0a1b2c3d", Args: []string{"--", "x"}, Cwd: cwd}, PID: 999999, PIDAt: 1, At: now.Add(-time.Minute)}
	done := &Spawn{Req: SpawnRequest{ID: "0a1b2c3e", Args: []string{"--", "x"}, Cwd: cwd}, PID: 999998, PIDAt: 1, At: now.Add(-time.Minute)}
	open := &Spawn{Req: SpawnRequest{ID: "0a1b2c3f", Args: []string{"--", "x"}, Cwd: cwd}, PID: 999997, PIDAt: 1, At: now.Add(-time.Minute)}
	d.st.Spawns = map[string]*Spawn{lost.Req.ID: lost, done.Req.ID: done, open.Req.ID: open}
	d.st.Receipts[done.Req.ID] = &Receipt{}
	w := d.addWaiting("open", 1, 10, time.Minute)
	delete(d.jobs, w.ID)
	w.ID = open.Req.ID
	d.jobs[w.ID] = w
	d.prevQueued = map[string]OpenJob{lost.Req.ID: {Client: 999999, Seen: now.Add(-time.Hour)}}
	d.respawnLost(now)
	runnerExits(t, lost)
	if lost.Respawns != 1 || lost.PID == 999999 || d.st.Spawns[lost.Req.ID] == nil {
		t.Fatalf("the lost runner is started again: %+v", lost)
	}
	if q := d.prevQueued[lost.Req.ID]; q.Client != lost.PID {
		t.Fatalf("it keeps its place in line: queued as client %d, runner %d", q.Client, lost.PID)
	}
	if _, ok := d.st.Spawns[done.Req.ID]; ok {
		t.Fatal("a finished job's record is dropped, never started again")
	}
	if open.Respawns != 0 {
		t.Fatal("a job still open isn't started again")
	}
	d.finish(w.ID, 0, "ok", "")
	if _, ok := d.st.Spawns[open.Req.ID]; ok {
		t.Fatal("a job that ends drops its record")
	}
}

// 12/20 19:29: a guard-started runner died while its job waited (111 minutes in line), and the job
// was cancelled. It keeps its place instead: its runner is started again.
func TestDeadRunnerOfAWaitingJobIsStartedAgain(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("the guard starts runners on Windows only")
	}
	d := testDaemon(t)
	d.runnerExe = filepath.Join(os.Getenv("SystemRoot"), "System32", "whoami.exe")
	now := time.Now()
	d.started = now.Add(-time.Hour)
	j := d.addWaiting("vega smoke", 7, 30, 111*time.Minute)
	j.ClientPID, j.clientAt = 999999, 1 // its runner is gone
	d.st.Spawns = map[string]*Spawn{j.ID: {Req: SpawnRequest{ID: j.ID, Args: []string{"--", "x"}, Cwd: t.TempDir()}, PID: 999999, PIDAt: 1, At: now.Add(-111 * time.Minute)}}
	d.reap(now)
	if _, open := d.jobs[j.ID]; open {
		t.Fatal("not cancelled: it leaves the open jobs until its runner is back")
	}
	if _, done := d.st.Receipts[j.ID]; done {
		t.Fatal("no receipt: it wasn't cancelled")
	}
	d.respawnLost(now)
	sp := d.st.Spawns[j.ID]
	if sp == nil || sp.Respawns != 1 || sp.PID == 999999 {
		t.Fatalf("its runner is started again: %+v", sp)
	}
	runnerExits(t, sp)
	if q := d.prevQueued[j.ID]; q.Client != sp.PID || !q.Seen.Equal(j.Created) {
		t.Fatalf("it keeps its place (queued since it was submitted): %+v", q)
	}
}
