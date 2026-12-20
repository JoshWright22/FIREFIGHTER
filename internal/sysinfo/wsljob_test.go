package sysinfo

import (
	"strings"
	"testing"
)

func TestWSLJobScript(t *testing.T) {
	s, err := wslJobScript("0a1b2c3d", WSLStop, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(s, "grep -qx 'FIREFIGHTER_JOB_ID=0a1b2c3d'") || !strings.Contains(s, `kill -STOP "$p"`) {
		t.Fatalf("stop finds the job's processes by its id: %s", s)
	}
	s, err = wslJobScript("0a1b2c3d", WSLPin, 4)
	if err != nil || !strings.Contains(s, `taskset -a -p -c 0-3 "$p"`) {
		t.Fatalf("pin to 4 CPUs: %s %v", s, err)
	}
	for _, bad := range []string{"", "0a1b2c3", "0A1B2C3D", "0a1b2c3d'; rm -rf / #", "zzzzzzzz"} {
		if _, err := wslJobScript(bad, WSLKill, 0); err == nil {
			t.Errorf("id %q must be refused: nothing an agent typed reaches the shell", bad)
		}
	}
	if _, err := wslJobScript("0a1b2c3d", "HUP; reboot", 0); err == nil {
		t.Error("only the fixed actions")
	}
	if _, err := wslJobScript("0a1b2c3d", WSLPin, 0); err == nil {
		t.Error("pin needs a CPU count")
	}
}

func TestWSLNiceScript(t *testing.T) {
	s, err := wslJobScript("0a1b2c3d", WSLNice, 0)
	if err != nil || !strings.Contains(s, `renice -n 19 -p "$p"`) || !strings.Contains(s, `ionice -c 3 -p "$p"`) {
		t.Fatalf("nice: lowest CPU priority and idle I/O: %s %v", s, err)
	}
}
