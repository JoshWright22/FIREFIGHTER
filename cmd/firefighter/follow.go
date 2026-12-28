package main

// `firefighter run` from an agent's shell, for a job long enough to meet the shell's time limit: the
// guard runs the job and this process relays it (internal/daemon/outlive.go).

import (
	"errors"
	"io"
	"os"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/JoshWright22/firefighter/internal/client"
	"github.com/JoshWright22/firefighter/internal/daemon"
	"github.com/JoshWright22/firefighter/internal/sysinfo"
	"github.com/JoshWright22/firefighter/internal/ui"
)

// followMinutes: a shorter job is started again cheaply, and keeps its wait (comeback.go).
const followMinutes = 10

// followable: the job can run away from this process. Its input must be empty (what an agent's shell
// gives a command), since the runner has none to pass on, and it isn't a step of another job.
func followable(r *runFlags) bool {
	return runtime.GOOS == "windows" && r.log == "" && r.minutes >= followMinutes &&
		os.Getenv("FIREFIGHTER_JOB_ID") == "" && sysinfo.EmptyStdin()
}

// relay copies what a growing file gained since the last call.
type relay struct {
	path string
	to   io.Writer
	from *os.File
}

func (l *relay) copy() {
	if l.from == nil {
		f, err := os.Open(l.path)
		if err != nil {
			return
		}
		l.from = f
	}
	_, _ = io.Copy(l.to, l.from)
}

// follow has the guard run the job and relays it to its end. ok is false when the guard doesn't take
// it (a human's terminal, an older guard): the caller runs the job itself.
func follow(r *runFlags, argv []string) (code int, err error, ok bool) {
	c, err := client.Connect()
	if err != nil {
		return 0, nil, false
	}
	cwd, _ := os.Getwd()
	id := r.id
	if id == "" {
		id = daemon.NewID()
	}
	args := detachArgs(r, argv)
	if r.quiet {
		args = append([]string{"--quiet"}, args...)
	}
	h, err := c.Host(daemon.SpawnRequest{ID: id, Args: args, Cwd: cwd, Env: os.Environ()})
	if err != nil {
		return 0, nil, false
	}
	id = h.ID
	switch {
	case h.Joined:
		ui.Note("%s: this same command is still in firefighter from a shell that reached its time limit; following it, output from the start. To start over: firefighter cancel %s", id, id)
	case !r.quiet:
		ui.Note("%s: if your shell's time limit stops this command, the job goes on: run the same command again, or `firefighter wait %s`. Stopping it any other way stops the job", id, id)
	}
	interrupt := make(chan os.Signal, 1)
	signal.Notify(interrupt, stopSignals...)
	defer signal.Stop(interrupt)
	watchLauncher(false)
	out := []*relay{{path: daemon.LogPath(id), to: os.Stdout}, {path: daemon.ErrPath(id), to: os.Stderr}}
	copyAll := func() {
		for _, l := range out {
			l.copy()
		}
	}
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for n := 1; ; n++ {
		select {
		case <-interrupt:
			_, _ = c.Act(id, "cancel", daemon.Act{Project: callerProject()})
			return 130, errors.New("cancelled"), true
		case <-tick.C:
		}
		alive := sysinfo.Same(h.PID, h.PIDAt)
		copyAll() // after the check: what it wrote before it ended is there
		if !alive {
			break
		}
		if n%8 == 0 && launcher.gone() {
			return 130, errors.New("the process that started this run exited"), true // the guard decides
		}
	}
	if b, err := os.ReadFile(daemon.ExitPath(id)); err == nil {
		if code, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
			return code, nil, true
		}
	}
	// It was stopped, or lost and started again by the guard: the receipt says how it ended.
	code, err = wait([]string{id})
	return code, err, true
}

// leaveExit records how a runner the guard started ended, for its follower.
func leaveExit(r *runFlags, code int, err error) {
	if r.log == "" || r.id == "" {
		return
	}
	if err != nil && code == 0 {
		code = 1 // as main exits
	}
	_ = os.WriteFile(daemon.ExitPath(r.id), []byte(strconv.Itoa(code)), 0o600)
}
