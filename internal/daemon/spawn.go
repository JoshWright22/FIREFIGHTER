package daemon

// Detached jobs started by the guard (FIREFIGHTER#1, 12/17). On Windows an agent host runs its
// tools inside a kill-on-close job object that forbids breakaway, so a "detached" runner the agent
// started died with the agent's session: its waiting jobs were cancelled, its running ones lost.
// Agents worked around it through WMI, which opened a visible terminal tab per job. The guard is
// outside every agent's job object: it starts the runner itself, with no window, and the runner
// keeps the agent's environment and is still the agent's job (owner and project).

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/JoshWright22/firefighter/internal/config"
	"github.com/JoshWright22/firefighter/internal/sysinfo"
)

// SpawnRequest asks the guard to start `firefighter run --id ID --log <log> Args...` in Cwd with Env.
type SpawnRequest struct {
	ID   string   `json:"id"`
	Args []string `json:"args"` // run flags, then "--" and the command
	Cwd  string   `json:"cwd"`
	Env  []string `json:"env"`
}

// spawnedRunner is a runner the guard started for an agent: when it registers its job, the job is
// that agent's (not the guard's, which has no agent above it).
type spawnedRunner struct {
	pid     int
	pidAt   int64
	owner   int
	ownerAt int64
	human   bool
	at      time.Time
}

// spawnArgs checks a spawn's run arguments: flags only before "--" (never the internal --id or
// --log, which the guard sets), and a command after it.
func spawnArgs(args []string) error {
	dash := -1
	for i, a := range args {
		if a == "--" {
			dash = i
			break
		}
		name := strings.TrimLeft(strings.SplitN(a, "=", 2)[0], "-")
		if name == "id" || name == "log" || name == "detach" {
			return errors.New("--id, --log and --detach are the guard's to set")
		}
	}
	if dash < 0 || dash == len(args)-1 {
		return errors.New("no command after --")
	}
	return nil
}

func (d *Daemon) spawn(w http.ResponseWriter, r *http.Request) {
	if runtime.GOOS != "windows" {
		// Elsewhere a client's own detached runner (setsid) already outlives the agent's session.
		fail(w, http.StatusNotImplemented, "the client starts detached runners itself here")
		return
	}
	var req SpawnRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		fail(w, 400, err.Error())
		return
	}
	if !validID(req.ID) {
		fail(w, 400, "id must be 8 lowercase hex characters")
		return
	}
	if err := spawnArgs(req.Args); err != nil {
		fail(w, 400, err.Error())
		return
	}
	if fi, err := os.Stat(req.Cwd); err != nil || !fi.IsDir() || !filepath.IsAbs(req.Cwd) {
		fail(w, 400, "cwd must be an existing absolute folder")
		return
	}
	caller := callerPID(r)
	if caller <= 1 {
		fail(w, http.StatusForbidden, "couldn't tell which process is asking")
		return
	}
	owner, human := d.sessionOf(caller)
	ownerAt := sysinfo.Created(owner)
	exe, err := os.Executable()
	if err != nil {
		fail(w, 500, err.Error())
		return
	}
	log := filepath.Join(config.Home(), "logs", req.ID+".log")
	if err := os.MkdirAll(filepath.Dir(log), 0o700); err != nil {
		fail(w, 500, err.Error())
		return
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	now := time.Now()
	for id, s := range d.spawned {
		if !sysinfo.Same(s.pid, s.pidAt) {
			delete(d.spawned, id) // its runner is gone
		}
	}
	if j, ok := d.jobs[req.ID]; ok && j.State != "done" {
		fail(w, http.StatusLocked, "job "+req.ID+" is already open: firefighter wait "+req.ID)
		return
	}
	if _, ok := d.spawned[req.ID]; ok {
		fail(w, http.StatusLocked, "job "+req.ID+" is already starting: firefighter wait "+req.ID)
		return
	}
	f, err := os.OpenFile(log, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		fail(w, 500, err.Error())
		return
	}
	defer f.Close()
	env := req.Env
	if len(env) == 0 {
		env = os.Environ()
	}
	args := append([]string{"run", "--id", req.ID, "--log", log}, req.Args...)
	var pid int
	for _, breakaway := range []bool{true, false} {
		cmd := exec.Command(exe, args...)
		cmd.Dir, cmd.Stdout, cmd.Stderr = req.Cwd, f, f
		cmd.Env = append(env, "NO_COLOR=1")
		sysinfo.SpawnHidden(cmd, breakaway)
		if err = cmd.Start(); err == nil {
			pid = cmd.Process.Pid
			_ = cmd.Process.Release()
			break
		}
	}
	if err != nil {
		fail(w, 500, "couldn't start the runner: "+err.Error())
		return
	}
	if d.spawned == nil {
		d.spawned = map[string]spawnedRunner{}
	}
	d.spawned[req.ID] = spawnedRunner{pid: pid, pidAt: sysinfo.Created(pid), owner: owner, ownerAt: ownerAt, human: human, at: now}
	logf("job %s: runner started by the guard for pid %d (pid %d, no window)", req.ID, caller, pid)
	reply(w, map[string]any{"id": req.ID, "log": log, "pid": pid})
}

// spawnedOwner: when caller is the runner the guard started for job id, the agent session (and
// whether it was the human) that asked for it. Kept while the runner lives: a requeued job registers
// again from the same runner. Under d.mu.
func (d *Daemon) spawnedOwner(id string, caller int) (spawnedRunner, bool) {
	s, ok := d.spawned[id]
	if !ok || s.pid != caller || !sysinfo.Same(s.pid, s.pidAt) {
		return spawnedRunner{}, false
	}
	return s, true
}
