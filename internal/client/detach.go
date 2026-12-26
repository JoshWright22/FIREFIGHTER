package client

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/JoshWright22/firefighter/internal/config"
	"github.com/JoshWright22/firefighter/internal/daemon"
	"github.com/JoshWright22/firefighter/internal/sysinfo"
)

// LogPath is where a detached job's output goes.
func LogPath(id string) string { return filepath.Join(config.Home(), "logs", id+".log") }

// Detached starts `firefighter run --id ID <runArgs...>` in the background with its output in a log
// file, and returns the job id at once. `firefighter wait ID` (or the firefighter_wait MCP tool)
// blocks until it ends and returns the receipt.
func Detached(runArgs []string, cwd string) (id, log string, err error) {
	return DetachedID(daemon.NewID(), runArgs, cwd)
}

// DetachedID is Detached with a given job id (one derived from a request id: a retried submit
// gets the same id, so it finds the job instead of queuing a second copy).
func DetachedID(id string, runArgs []string, cwd string) (string, string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", "", err
	}
	log := LogPath(id)
	if err := os.MkdirAll(filepath.Dir(log), 0o700); err != nil {
		return "", "", err
	}
	f, err := os.OpenFile(log, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600) // append: a retried request id must never wipe the running job's log
	if err != nil {
		return "", "", err
	}
	defer f.Close()
	if c, err := Connect(); err == nil {
		// The guard starts it (Windows: outside the agent's job object, so it outlives the agent's
		// session, and with no window). A guard that can't (older, or not Windows) says so: start it here.
		var out struct{ Log string }
		if err := c.do("POST", "/v1/spawn", daemon.SpawnRequest{ID: id, Args: runArgs, Cwd: cwd, Env: os.Environ()}, &out); err == nil {
			return id, log, nil
		} else if strings.Contains(err.Error(), "already") {
			return "", "", err
		}
	}
	args := append([]string{"run", "--id", id, "--log", log}, runArgs...)
	for _, breakaway := range []bool{true, false} {
		cmd := exec.Command(exe, args...)
		cmd.Dir, cmd.Stdout, cmd.Stderr = cwd, f, f
		cmd.Env = append(os.Environ(), "NO_COLOR=1")
		sysinfo.Detach(cmd, breakaway)
		closeDoor := sysinfo.AllowBreakaway()
		err = cmd.Start()
		closeDoor()
		if err == nil {
			_ = cmd.Process.Release()
			return id, log, nil
		}
	}
	return "", "", err
}

// Tail returns the last n bytes of a file.
func Tail(path string, n int64) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return ""
	}
	off := fi.Size() - n
	if off < 0 {
		off = 0
	}
	buf := make([]byte, fi.Size()-off)
	_, _ = f.ReadAt(buf, off)
	return string(buf)
}
