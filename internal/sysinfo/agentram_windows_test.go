//go:build windows

package sysinfo

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The process table read once: an "agent" (this test binary, by name) and a child it started are
// both found under it, with the RAM only they hold.
func TestAgentProgramsFindsAnAgentAndItsChildren(t *testing.T) {
	me := strings.TrimSuffix(strings.ToLower(filepath.Base(os.Args[0])), ".exe")
	cmd := exec.Command(filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe"), "/c", "pause")
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close(); _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	var self, child *AgentProg
	progs := AgentPrograms([]string{me})
	for i, p := range progs {
		switch p.PID {
		case os.Getpid():
			self = &progs[i]
		case cmd.Process.Pid:
			child = &progs[i]
		}
	}
	if self == nil || self.Root != os.Getpid() || self.GB <= 0 {
		t.Fatalf("the agent itself: %+v (of %d)", self, len(progs))
	}
	if child == nil || child.Root != os.Getpid() || child.RootCreated != self.RootCreated {
		t.Fatalf("its child: %+v", child)
	}
	for _, p := range progs {
		if p.Root != os.Getpid() {
			t.Fatalf("a process outside this agent counted under %q: %+v", me, p)
		}
	}
}
