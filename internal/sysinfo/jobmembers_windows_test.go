//go:build windows

package sysinfo

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A process whose parent exits before the guard ever saw it is out of reach by parent (Git's sh
// runs `sh inner.sh` through such a fork); the client's Job Object still holds it.
func TestMembersFindOrphansInTheClientsJob(t *testing.T) {
	if !containSelf() {
		t.Skip("no nested Job Objects here")
	}
	// The root stays up; an inner cmd starts a ping and exits at once, orphaning it.
	root := exec.Command("cmd", "/c", "cmd /c start /b ping -n 30 127.0.0.1 >nul & ping -n 30 127.0.0.1 >nul")
	if err := root.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = Kill(root.Process.Pid); releaseSelf(nil) }()
	rootPID := root.Process.Pid
	created := Created(rootPID)
	pings := func(m map[int]int64) int {
		n := 0
		for p := range m {
			if strings.EqualFold(Name(p), "ping.exe") {
				n++
			}
		}
		return n
	}
	deadline := time.Now().Add(10 * time.Second)
	for pings(Members(rootPID, created, nil, os.Getpid(), Children())) < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("the orphaned ping never showed up in the job: %v", Members(rootPID, created, nil, os.Getpid(), Children()))
		}
		time.Sleep(100 * time.Millisecond)
	}
	if got := pings(Members(rootPID, created, nil, 0, Children())); got != 1 {
		t.Fatalf("by parent alone: %d pings, want 1 (the orphan is out of reach)", got)
	}
	m := Members(rootPID, created, nil, os.Getpid(), Children())
	if _, self := m[os.Getpid()]; self {
		t.Fatal("the client itself counted as the job's")
	}
	if got := JobMembers(os.Getpid(), os.Getpid()+1e6); got != nil {
		t.Fatalf("a root outside the job listed %v", got)
	}
}

// Git's sh asks for breakaway on every process it starts: with the client's job allowing it, the
// inner sh and its ping left the job and no walk found them (12/25, live: 1 of 5 processes seen).
func TestGitShWorkStaysInTheClientsJob(t *testing.T) {
	sh := `C:\Program Files\Git\usr\bin\sh.exe`
	if _, err := os.Stat(sh); err != nil {
		t.Skip("no Git sh here")
	}
	if !containSelf() {
		t.Skip("no nested Job Objects here")
	}
	defer releaseSelf(nil)
	dir := t.TempDir()
	outer, inner := filepath.Join(dir, "outer.sh"), filepath.Join(dir, "inner.sh")
	if err := os.WriteFile(outer, []byte("D=$(cd \"$(dirname \"$0\")\" && pwd)\nsh \"$D/inner.sh\"\necho outer-done\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(inner, []byte("ping -n 20 127.0.0.1 >/dev/null\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	root := exec.Command(sh, filepath.ToSlash(outer))
	if err := root.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = Kill(root.Process.Pid) }()
	created := Created(root.Process.Pid)
	deadline := time.Now().Add(10 * time.Second)
	for {
		found := false
		for p := range Members(root.Process.Pid, created, nil, os.Getpid(), Children()) {
			found = found || strings.EqualFold(Name(p), "ping.exe")
		}
		if found {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the inner sh's ping never showed up: in job %v", JobMembers(os.Getpid(), root.Process.Pid))
		}
		time.Sleep(100 * time.Millisecond)
	}
	// A guard or detached runner started through the open door still leaves the job.
	closeDoor := AllowBreakaway()
	out := exec.Command("cmd", "/c", "exit 0")
	Detach(out, true)
	err := out.Start()
	closeDoor()
	if err != nil {
		t.Fatalf("breakaway start refused with the door open: %v", err)
	}
	_ = out.Wait()
	shut := exec.Command("cmd", "/c", "exit 0")
	Detach(shut, true)
	if err := shut.Start(); err == nil {
		_ = shut.Wait()
		t.Fatal("breakaway allowed with the door shut")
	}
}
