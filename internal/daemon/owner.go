package daemon

import (
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/JoshWright22/firefighter/internal/config"
	"github.com/JoshWright22/firefighter/internal/sysinfo"
)

// A test guard stops when the test that made it is gone (12/25: three guards left by killed
// end-to-end runs had run for 3 hours in temp homes, ~210 MB and ~0.13 CPU between them, each
// scanning the real machine every 30 s). A test run that is killed (a timeout, a cancelled
// firefighter job) never reaches its cleanup, and a guard a client or runner starts again sits
// outside the test's Job Object, so nothing else ends it.
//
// FIREFIGHTER_OWNER is "pid:created" (sysinfo.Created). It is obeyed only in a home that isn't the
// real one, so a stray variable can never stop the real guard.
const ownerEnv = "FIREFIGHTER_OWNER"

// ownerGone says whether the owner named by spec has exited (or its pid was reused).
func ownerGone(spec string) bool {
	pid, created, ok := parseOwner(spec)
	if !ok {
		return false
	}
	if !sysinfo.Alive(pid) {
		return true
	}
	c := sysinfo.Created(pid)
	return created != 0 && c != 0 && c != created
}

func parseOwner(spec string) (int, int64, bool) {
	p, c, _ := strings.Cut(strings.TrimSpace(spec), ":")
	pid, err := strconv.Atoi(p)
	if err != nil || pid <= 0 {
		return 0, 0, false
	}
	created, _ := strconv.ParseInt(c, 10, 64)
	return pid, created, true
}

// watchOwner shuts the guard down once its owner is gone.
func (d *Daemon) watchOwner(every time.Duration) {
	spec := os.Getenv(ownerEnv)
	if spec == "" || config.IsDefaultHome() {
		return
	}
	if _, _, ok := parseOwner(spec); !ok {
		return
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-d.stop:
			return
		case <-t.C:
			if ownerGone(spec) {
				logf("the test that started this guard is gone (%s): stopping", spec)
				d.Shutdown()
				return
			}
		}
	}
}
