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

// Spawn is a runner the guard started for an agent, kept in state.json until its job ends. When it
// registers its job, the job is that agent's (not the guard's, which has no agent above it); and if
// the runner dies while no guard is up to see it (12/20 17:38: a restart lost three queued jobs
// whose runners died with the old guard), the next guard starts it again under the same id.
// Env is the submitter's environment (the job runs in it), stored 0600 like the rest of state.
type Spawn struct {
	Req      SpawnRequest `json:"req"`
	PID      int          `json:"pid"`
	PIDAt    int64        `json:"pid_at"`
	Owner    int          `json:"owner"`
	OwnerAt  int64        `json:"owner_at"`
	Human    bool         `json:"human,omitempty"`
	Home     string       `json:"home,omitempty"` // the repo that session works in (homeOf)
	At       time.Time    `json:"at"`
	Respawns int          `json:"respawns,omitempty"`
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
	ownerAt, home := sysinfo.Created(owner), homeOf(owner, req.Cwd)

	d.mu.Lock()
	defer d.mu.Unlock()
	now := time.Now()
	if j, ok := d.jobs[req.ID]; ok && j.State != "done" {
		fail(w, http.StatusLocked, "job "+req.ID+" is already open: firefighter wait "+req.ID)
		return
	}
	if sp, ok := d.st.Spawns[req.ID]; ok && sysinfo.Same(sp.PID, sp.PIDAt) {
		fail(w, http.StatusLocked, "job "+req.ID+" is already starting: firefighter wait "+req.ID)
		return
	}
	sp := &Spawn{Req: req, Owner: owner, OwnerAt: ownerAt, Human: human, Home: home}
	if err := d.startRunner(sp, now); err != nil {
		fail(w, 500, "couldn't start the runner: "+err.Error())
		return
	}
	logf("job %s: runner started by the guard for pid %d (pid %d, no window)", req.ID, caller, sp.PID)
	reply(w, map[string]any{"id": req.ID, "log": LogPath(req.ID), "pid": sp.PID})
}

// LogPath is where a detached job's output goes.
func LogPath(id string) string { return filepath.Join(config.Home(), "logs", id+".log") }

// startRunner starts sp's runner (out of the guard's job object when allowed, with no window) and
// records it. Under d.mu.
func (d *Daemon) startRunner(sp *Spawn, now time.Time) error {
	exe, err := os.Executable()
	if d.runnerExe != "" {
		exe, err = d.runnerExe, nil // tests: a harmless program in its place
	}
	if err != nil {
		return err
	}
	log := LogPath(sp.Req.ID)
	if err := os.MkdirAll(filepath.Dir(log), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(log, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	env := sp.Req.Env
	if len(env) == 0 {
		env = os.Environ()
	}
	args := append([]string{"run", "--id", sp.Req.ID, "--log", log}, sp.Req.Args...)
	for _, breakaway := range []bool{true, false} {
		cmd := exec.Command(exe, args...)
		cmd.Dir, cmd.Stdout, cmd.Stderr = sp.Req.Cwd, f, f
		cmd.Env = append(env, "NO_COLOR=1")
		sysinfo.SpawnHidden(cmd, breakaway)
		if err = cmd.Start(); err == nil {
			sp.PID = cmd.Process.Pid
			_ = cmd.Process.Release()
			break
		}
	}
	if err != nil {
		return err
	}
	sp.PIDAt, sp.At = sysinfo.Created(sp.PID), now
	if d.st.Spawns == nil {
		d.st.Spawns = map[string]*Spawn{}
	}
	d.st.Spawns[sp.Req.ID] = sp
	if q, ok := d.prevQueued[sp.Req.ID]; ok {
		// Started again after a restart: it keeps its age, so its place in line.
		q.Client, q.ClientAt = sp.PID, sp.PIDAt
		d.prevQueued[sp.Req.ID] = q
	}
	d.saveState()
	return nil
}

// spawnedOwner: when caller is the runner the guard started for job id, the agent session (and
// whether it was the human) that asked for it. Kept while the runner lives: a requeued job registers
// again from the same runner. Under d.mu.
func (d *Daemon) spawnedOwner(id string, caller int) (*Spawn, bool) {
	sp, ok := d.st.Spawns[id]
	if !ok || sp.PID != caller || !sysinfo.Same(sp.PID, sp.PIDAt) {
		return nil, false
	}
	return sp, true
}

// respawnLost starts again the runner of a guard-started job that vanished: not open here, not
// finished, its runner gone (it died while no guard was up to see it), for up to maxRespawns times.
func (d *Daemon) respawnLost(now time.Time) {
	if now.Sub(d.started) < respawnGrace {
		return // the runners still alive re-register first
	}
	for id, sp := range d.st.Spawns {
		if j, ok := d.jobs[id]; ok && j.State != "done" {
			continue
		}
		if _, done := d.st.Receipts[id]; done {
			delete(d.st.Spawns, id)
			continue
		}
		if sysinfo.Same(sp.PID, sp.PIDAt) || now.Sub(sp.At) < respawnGrace {
			continue // alive, or just started and not registered yet
		}
		if sp.Respawns >= maxRespawns {
			logf("job %s: its runner was lost %d times; not starting it again", id, sp.Respawns+1)
			delete(d.st.Spawns, id)
			continue
		}
		sp.Respawns++
		if err := d.startRunner(sp, now); err != nil {
			logf("job %s: its runner was lost and couldn't be started again: %v", id, err)
			continue
		}
		logf("job %s: its runner was lost (the guard restarted under it); started again (pid %d), same id and place in line", id, sp.PID)
	}
}

const (
	respawnGrace = 15 * time.Second
	maxRespawns  = 3
)

// requeueLost: a waiting job whose guard-started runner died (not cancelled: a cancel ends the job
// first) leaves the open jobs, remembered as queued since it was submitted, so respawnLost starts
// its runner again and it comes back with its age. False for a job the guard didn't start, or one
// whose runner was already started again maxRespawns times.
func (d *Daemon) requeueLost(j *job) bool {
	sp := d.st.Spawns[j.ID]
	if sp == nil || sp.Respawns >= maxRespawns {
		return false
	}
	if d.prevQueued == nil {
		d.prevQueued = map[string]OpenJob{}
	}
	d.prevQueued[j.ID] = OpenJob{Client: sp.PID, ClientAt: sp.PIDAt, Seen: j.Created}
	delete(d.jobs, j.ID)
	logf("%s: its runner (pid %d) died while it waited; starting it again, same place in line", j.Name, sp.PID)
	sp.At = time.Time{} // no grace: it registered long ago
	return true
}
