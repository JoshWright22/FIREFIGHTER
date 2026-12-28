package daemon

// Jobs that outlive their shell's time limit (Windows). An agent's shell tool stops a command at a
// fixed limit (Claude Code: 30 minutes, or what the agent set, 2 hours at most), and killed the job
// with it: in the week to 12/27, 32 running jobs ended within seconds of 20, 30, 60, 90 or 120
// minutes and lost 780 minutes of work. Every other lost job ended at a time of its own: someone
// stopped it, or its session closed, and those must keep stopping the job.
//
// A job can't be taken out of the shell's kill-on-close job object once it runs, so the guard starts
// its runner from the beginning (host) and the agent's `firefighter run` only follows: it relays the
// output and the exit code. When a follower dies, how old its shell was says which of the two it was.

import (
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/JoshWright22/firefighter/internal/sysinfo"
)

// A shell's timer starts just after the shell does, and stopping it takes a moment.
const (
	limitEarly = time.Second
	limitLate  = 3 * time.Second
)

// ErrPath is where the stderr of a job with a follower goes (its stdout goes to LogPath).
func ErrPath(id string) string { return strings.TrimSuffix(LogPath(id), ".log") + ".err" }

// ExitPath is where a runner the guard started leaves its exit code.
func ExitPath(id string) string { return strings.TrimSuffix(LogPath(id), ".log") + ".exit" }

// shellsOf lists the start times of the follower and of every process between it and its agent's
// session: one of them is the shell with the time limit.
func shellsOf(caller, owner int) []int64 {
	out := []int64{sysinfo.Created(caller)}
	for _, p := range sysinfo.Ancestors(caller) {
		if p == owner {
			return out
		}
		out = append(out, sysinfo.Created(p))
	}
	return nil // the session isn't above it: nothing to tell a limit by
}

// follow makes caller the follower of sp's job.
func (sp *Spawn) follow(caller int, shells []int64, now time.Time) {
	sp.Follower, sp.FollowerAt, sp.Shells, sp.Kept, sp.seen = caller, sysinfo.Created(caller), shells, time.Time{}, now
}

// keptJob is an open job that outlived its shell's limit and runs the same command in the same
// folder: the agent that runs it again picks it up instead of starting a second copy. Under d.mu.
func (d *Daemon) keptJob(req SpawnRequest, owner int, ownerAt int64) *Spawn {
	for id, sp := range d.st.Spawns {
		j := d.jobs[id]
		if sp.Kept.IsZero() || j == nil || j.State == "done" || sp.Owner != owner || sp.OwnerAt != ownerAt {
			continue
		}
		if strings.EqualFold(sp.Req.Cwd, req.Cwd) && slices.Equal(commandOf(sp.Req.Args), commandOf(req.Args)) {
			return sp
		}
	}
	return nil
}

func commandOf(args []string) []string { return args[slices.Index(args, "--")+1:] }

// hostable says whether this caller's job can outlive its shell: an agent's, with a session above
// it. The client runs any other job itself, as it always did.
func (d *Daemon) hostable(w http.ResponseWriter, shells []int64, human bool) bool {
	if human || len(shells) == 0 || len(d.cfgShared.Load().Guard.ShellLimits) == 0 {
		fail(w, http.StatusNotImplemented, "the client runs this one itself")
		return false
	}
	return true
}

// atLimit: the follower was last seen alive at sp.seen and is gone now; did one of its shells reach
// a time limit in between?
func atLimit(sp *Spawn, limits []float64, now time.Time) bool {
	for _, created := range sp.Shells {
		start := time.UnixMilli(created)
		for _, m := range limits {
			end := start.Add(time.Duration(m * float64(time.Minute)))
			if !now.Before(end.Add(-limitEarly)) && !sp.seen.After(end.Add(limitLate)) {
				return true
			}
		}
	}
	return false
}

// checkFollowers decides what happens to a job whose follower died: it goes on after a shell's time
// limit while its agent's session is there; otherwise its runner is stopped, and reap ends the job
// as it ends any job whose client was stopped. Under d.mu.
func (d *Daemon) checkFollowers(now time.Time) {
	for id, sp := range d.st.Spawns {
		if sp.Follower == 0 {
			continue
		}
		if sysinfo.Same(sp.Follower, sp.FollowerAt) {
			sp.seen = now
			continue
		}
		if sp.seen.IsZero() { // it died while no guard was up
			sp.seen = now.Add(-limitLate)
		}
		gone := sp.Follower
		sp.Follower = 0
		switch {
		case !sysinfo.Same(sp.PID, sp.PIDAt): // its job ended first, as it should
		case atLimit(sp, d.cfg.Guard.ShellLimits, now) && sysinfo.Same(sp.Owner, sp.OwnerAt):
			sp.Kept = now
			logf("job %s: its shell (pid %d) reached its time limit; the job goes on without it", id, gone)
		default:
			logf("job %s: its command (pid %d) was stopped; stopping the job", id, gone)
			delete(d.st.Spawns, id) // never started again
			_ = sysinfo.Kill(sp.PID)
		}
		d.saveState()
	}
}
