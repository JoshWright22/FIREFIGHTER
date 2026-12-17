package main

import (
	"strings"
	"testing"
)

func TestWSLEnvPassesTheJobIntoWSL(t *testing.T) {
	env := []string{"PATH=x", "WSLENV=USERPROFILE/p", "FIREFIGHTER_JOB_ID=0a1b2c3d", "FIREFIGHTER_PAUSE_FILE=C:\\p"}
	env = append(env, threadEnv(4)...)
	out := wslEnv(env)
	var w string
	n := 0
	for _, e := range out {
		if strings.HasPrefix(e, "WSLENV=") {
			w, n = strings.TrimPrefix(e, "WSLENV="), n+1
		}
	}
	if n != 1 {
		t.Fatalf("one WSLENV: %v", out)
	}
	for _, want := range []string{"USERPROFILE/p", "FIREFIGHTER_JOB_ID", "FIREFIGHTER_PAUSE_FILE/p", "OMP_NUM_THREADS", "XLA_FLAGS", "FIREFIGHTER_CPUS"} {
		found := false
		for _, f := range strings.Split(w, ":") {
			found = found || f == want
		}
		if !found {
			t.Errorf("WSLENV %q lacks %s", w, want)
		}
	}
	if threadEnv(0) != nil {
		t.Error("no --cpus: thread pools untouched")
	}
}
