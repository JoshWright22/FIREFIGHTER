package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/shirou/gopsutil/v4/process"
)

// FIREFIGHTER#1 (12/17): on Windows a detached runner an agent started lived in the agent host's
// kill-on-close job object and died with the agent's session (its jobs cancelled or lost), and the
// agents' WMI workaround opened a terminal tab per job. The guard starts it now: its parent is the
// guard, and it keeps the submitter's environment.
func TestDetachedRunnerIsStartedByTheGuard(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("elsewhere the client's own setsid runner outlives the session")
	}
	e := newEnv(t, nil)
	log := filepath.Join(e.home, "spawned.txt")
	id := e.detach("sleep:30000:"+log, "--minutes", "1")
	var ep struct{ PID int }
	if err := json.Unmarshal([]byte(readFile(filepath.Join(e.home, "daemon.json"))), &ep); err != nil || ep.PID == 0 {
		t.Fatalf("daemon.json: %v", err)
	}
	var client int
	eventually(t, "the guard starts its runner", 30*time.Second, func() bool {
		m := regexp.MustCompile(`job ` + id + `: runner started by the guard for pid \d+ \(pid (\d+)`).FindStringSubmatch(e.log())
		if m != nil {
			client, _ = strconv.Atoi(m[1])
		}
		return client > 0
	})
	p, err := process.NewProcess(int32(client))
	if err != nil {
		t.Fatal(err)
	}
	if ppid, _ := p.Ppid(); int(ppid) != ep.PID {
		t.Fatalf("the runner's parent is %d, not the guard (%d)", ppid, ep.PID)
	}
	eventually(t, "the job registers", 30*time.Second, func() bool {
		return strings.Contains(e.log(), id+": CPU")
	})
	if out, code := e.ff("cancel", id); code != 0 {
		t.Fatalf("its submitter's side may still cancel it: %d\n%s", code, out)
	}
	_ = os.Remove(log)
}
