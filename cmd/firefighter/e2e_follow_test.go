package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"
)

// An agent's command whose shell hits its time limit leaves its job running; one stopped at any
// other moment takes its job with it, as before (internal/daemon/outlive.go).
func TestAJobOutlivesItsShellsLimitOnly(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("the guard starts runners on Windows only")
	}
	t.Setenv("FIREFIGHTER_JOB_ID", "") // the suite may itself be a firefighter job
	e := newEnv(t, nil)
	self, _ := os.Executable()
	// This test is the agent, and its "shell" stops commands at 18 seconds.
	const limit = 18 * time.Second
	conf := filepath.Join(e.home, "firefighter.toml")
	toml := strings.Replace(readFile(conf), "[guard]\n",
		"[guard]\nshell_limits = [0.3]\nagent_parents = ['"+strings.TrimSuffix(filepath.Base(self), ".exe")+"']\n", 1)
	if err := os.WriteFile(conf, []byte(toml), 0o600); err != nil {
		t.Fatal(err)
	}
	e.status() // the guard is up

	start := func(helper, name string) (*exec.Cmd, *bytes.Buffer) {
		c := e.cmd([]string{"FF_HELPER=" + helper}, "run", "--minutes", "20", "--name", name, "--", self)
		var errs bytes.Buffer
		c.Stderr = &errs
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		return c, &errs
	}
	idOf := func(name string) string {
		var id string
		eventually(t, name+" starts", limit, func() bool {
			if m := regexp.MustCompile(name + ` \[[^\]]*\] ([0-9a-f]{8}): CPU`).FindStringSubmatch(e.log()); m != nil {
				id = m[1]
			}
			return id != "" && strings.Contains(e.log(), name+": started")
		})
		return id
	}

	// A normal run: its output, its errors and its exit code come through, apart.
	out, err := e.cmd([]string{"FF_HELPER=exit:3"}, "run", "--minutes", "20", "--name", "plain", "--", self).Output()
	ee, _ := err.(*exec.ExitError)
	if ee == nil || ee.ExitCode() != 3 || strings.TrimSpace(string(out)) != "helper-out" || !strings.Contains(string(ee.Stderr), "curtain call") {
		t.Fatalf("a followed job looks like any other: %v\nstdout %q", err, out)
	}
	if !strings.Contains(e.log(), "runner started by the guard") {
		t.Fatal("the guard should have run it")
	}

	keptFile, stopFile := filepath.Join(e.home, "kept.txt"), filepath.Join(e.home, "stopped.txt")
	stopped, _ := start("sleep:40000:"+stopFile, "stopped")
	kept, _ := start("sleep:40000:"+keptFile, "kept")
	began := time.Now()
	idOf("stopped")
	_ = stopped.Process.Kill()
	_ = stopped.Wait()
	eventually(t, "a job stopped early ends", 10*time.Second, func() bool { return strings.Contains(e.log(), "stopped: lost") })

	id := idOf("kept")
	time.Sleep(time.Until(began.Add(limit)))
	_ = kept.Process.Kill()
	_ = kept.Wait()
	eventually(t, "a job whose shell hit its limit goes on", 10*time.Second, func() bool {
		return strings.Contains(e.log(), "job "+id+": its shell")
	})

	// The agent runs the same command again: the same job, not a second one.
	again, errs := start("sleep:40000:"+keptFile, "kept")
	if err := again.Wait(); err != nil {
		t.Fatalf("the second command ends with the job: %v\n%s", err, errs)
	}
	if got := readFile(keptFile); !strings.Contains(errs.String(), "following it") || strings.Count(got, "start") != 1 || !strings.Contains(got, "end") {
		t.Fatalf("one run, seen through:\n%s\n%s", errs, got)
	}
	if strings.Contains(readFile(stopFile), "end") {
		t.Fatal("the stopped job ran on")
	}
}
