//go:build windows

package sysinfo

import (
	"errors"
	"os/exec"
	"testing"
	"time"
)

// 12/25 20:31: a crashed headless Godot test (0xc06d007f) put an "Application Error" box on Josh's
// screen, and the box kept the process, its RAM and its slot until someone clicked. A process in a
// job's Job Object that resets its own error mode and then crashes must just end with its code.
func TestACrashInAJobEndsWithoutABox(t *testing.T) {
	py, err := exec.LookPath("python")
	if err != nil {
		t.Skip("no python here to crash on purpose")
	}
	if !containSelf() {
		t.Skip("no nested Job Objects here")
	}
	defer releaseSelf(nil)
	// SetErrorMode(0) turns the crash box back on for itself; then a real access violation in C.
	crash := exec.Command(py, "-c", "import ctypes, faulthandler; ctypes.windll.kernel32.SetErrorMode(0); faulthandler._read_null()")
	if err := crash.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- crash.Wait() }()
	select {
	case err := <-done:
		var ee *exec.ExitError
		if !errors.As(err, &ee) || uint32(ee.ExitCode()) != 0xC0000005 {
			t.Fatalf("want exit 0xC0000005 (access violation), got %v", err)
		}
	case <-time.After(20 * time.Second):
		_ = Kill(crash.Process.Pid)
		t.Fatal("the crashed process stayed alive: a crash box is waiting for a click")
	}
}
