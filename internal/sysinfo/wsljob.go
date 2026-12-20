package sysinfo

// Jobs whose work runs inside WSL (12/17, robotics-loop: a job's .cmd ran `wsl.exe -- bash run.sh`,
// three JAX processes took about 10 of 16 CPUs inside the VM, the VM's CPU counted as the human's,
// and pausing the job froze only wsl.exe on the Windows side while the Linux processes ran on).
// The client passes FIREFIGHTER_JOB_ID into WSL (WSLENV), so the job's Linux processes carry it;
// these find them by it and stop, continue, kill or pin them.

import (
	"fmt"
	"strings"
)

// WSLAction is what WSLJob does to a job's Linux processes.
type WSLAction string

const (
	WSLStop WSLAction = "STOP"
	WSLCont WSLAction = "CONT"
	WSLKill WSLAction = "KILL"
	WSLPin  WSLAction = "PIN"  // taskset to the first n CPUs of the VM
	WSLNice WSLAction = "NICE" // lowest CPU priority (nice 19) and idle I/O, like a job on Windows
)

// wslJobScript is the root shell script run in each running distro: every process whose
// environment has FIREFIGHTER_JOB_ID=<id> gets the signal (or affinity). id is 8 hex characters
// (validated by the caller) and the action comes from the fixed set above, so nothing an agent
// typed reaches the shell.
func wslJobScript(id string, action WSLAction, cpus int) (string, error) {
	if len(id) != 8 || strings.Trim(id, "0123456789abcdef") != "" {
		return "", fmt.Errorf("bad job id %q", id)
	}
	var do string
	switch action {
	case WSLStop, WSLCont, WSLKill:
		do = "kill -" + string(action) + ` "$p" 2>/dev/null`
	case WSLNice:
		do = `renice -n 19 -p "$p" >/dev/null 2>&1; ionice -c 3 -p "$p" >/dev/null 2>&1`
	case WSLPin:
		if cpus < 1 {
			return "", fmt.Errorf("pin needs at least 1 CPU")
		}
		do = fmt.Sprintf(`taskset -a -p -c 0-%d "$p" >/dev/null 2>&1`, cpus-1)
	default:
		return "", fmt.Errorf("unknown action %q", action)
	}
	return `for e in /proc/[0-9]*/environ; do ` +
		`if tr '\0' '\n' < "$e" 2>/dev/null | grep -qx 'FIREFIGHTER_JOB_ID=` + id + `'; then ` +
		`p=${e#/proc/}; p=${p%/environ}; ` + do + `; fi; done; true`, nil
}
