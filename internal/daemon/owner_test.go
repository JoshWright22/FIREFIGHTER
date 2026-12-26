package daemon

import (
	"fmt"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/JoshWright22/firefighter/internal/sysinfo"
)

// A test guard whose test was killed stops by itself; while the test lives it keeps running.
func TestGuardStopsWhenItsTestIsGone(t *testing.T) {
	d := testDaemon(t)
	owner := exec.Command(os.Args[0], "-test.run=^TestHelperOwnerSleep$") // lives about a second
	owner.Env = append(os.Environ(), "FF_OWNER_SLEEP=1")
	if err := owner.Start(); err != nil {
		t.Fatal(err)
	}
	pid := owner.Process.Pid
	created := sysinfo.Created(pid)
	t.Setenv(ownerEnv, fmt.Sprintf("%d:%d", pid, created))
	if ownerGone(fmt.Sprintf("%d:%d", pid, created)) {
		t.Fatal("a live owner read as gone")
	}
	if ownerGone(fmt.Sprintf("%d:%d", os.Getpid(), sysinfo.Created(os.Getpid()))) {
		t.Fatal("this test read as gone")
	}
	if !ownerGone(fmt.Sprintf("%d:%d", os.Getpid(), sysinfo.Created(os.Getpid())+1)) {
		t.Fatal("a reused pid (another start time) read as the owner")
	}
	go d.watchOwner(50 * time.Millisecond)
	_ = owner.Wait()
	select {
	case <-d.stop:
	case <-time.After(5 * time.Second):
		t.Fatal("the guard kept running after its test was gone")
	}
}

// Not a test: the owner process TestGuardStopsWhenItsTestIsGone starts.
func TestHelperOwnerSleep(t *testing.T) {
	if os.Getenv("FF_OWNER_SLEEP") == "" {
		t.Skip("helper")
	}
	time.Sleep(time.Second)
}

// Without the variable, or with a bad one, nothing is watched.
func TestGuardWithoutOwnerKeepsRunning(t *testing.T) {
	d := testDaemon(t)
	for _, v := range []string{"", "x", "0:5"} {
		t.Setenv(ownerEnv, v)
		done := make(chan struct{})
		go func() { d.watchOwner(10 * time.Millisecond); close(done) }()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatalf("%q: watching a bad owner", v)
		}
	}
	select {
	case <-d.stop:
		t.Fatal("stopped with no owner")
	default:
	}
}
