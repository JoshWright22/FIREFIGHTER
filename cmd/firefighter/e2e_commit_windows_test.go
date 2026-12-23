package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// orphanHog: as the job, start a middle process and wait; the middle one starts the grandchild and
// exits at once (re-parented, like small-verilog's ivl.exe whose iverilog was killed); the
// grandchild commits mb MB, 64 MB at a time, and writes how far it got.
func orphanHog(mbArg, file string) int {
	self, _ := os.Executable()
	switch os.Getenv("FF_HOG_ROLE") {
	case "":
		c := exec.Command(self)
		c.Env = append(os.Environ(), "FF_HOG_ROLE=middle")
		if c.Run() != nil {
			return 1
		}
		time.Sleep(4 * time.Second) // the grandchild works while the job lives
		return 0
	case "middle":
		c := exec.Command(self)
		c.Env = append(os.Environ(), "FF_HOG_ROLE=grand")
		if c.Start() != nil {
			return 1
		}
		return 0
	}
	mb, _ := strconv.Atoi(mbArg)
	got := 0
	for got < mb {
		if _, err := windows.VirtualAlloc(0, 64<<20, windows.MEM_COMMIT|windows.MEM_RESERVE, windows.PAGE_READWRITE); err != nil {
			_ = os.WriteFile(file, []byte(fmt.Sprintf("refused at %d MB", got)), 0o644)
			return 0
		}
		got += 64
	}
	_ = os.WriteFile(file, []byte(fmt.Sprintf("committed %d MB", got)), 0o644)
	time.Sleep(10 * time.Second)
	return 0
}

// 12/23 14:13-14:22: small-verilog's job declared 1.5 GB; three orphaned ivl.exe of its tree held
// 52 GB of commit, the page file filled the disk and Windows ran out of memory. The job object
// limits the whole tree's commit, orphans included: past it their allocations fail.
func TestARunawayOrphanHitsTheJobsCommitLimit(t *testing.T) {
	e := newEnv(t, nil)
	out := filepath.Join(e.home, "hog.txt")
	e.extra = append(e.extra, "FIREFIGHTER_JOB_COMMIT_GB=0.5")
	if o, code := e.job("orphanhog:2048:"+out, "--minutes", "1", "--name", "runaway"); code != 0 {
		t.Fatalf("the job itself ends ok: %d\n%s", code, o)
	}
	got := readFile(out)
	if !strings.HasPrefix(got, "refused at") {
		t.Fatalf("the orphan's 2 GB commit must stop near the 0.5 GB limit: %q", got)
	}
	if n, _ := strconv.Atoi(strings.Fields(got)[2]); n > 512 {
		t.Fatalf("refused past the limit: %q", got)
	}
}
