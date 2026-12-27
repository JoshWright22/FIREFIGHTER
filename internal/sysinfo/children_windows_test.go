package sysinfo

import (
	"os"
	"testing"
	"time"

	"github.com/shirou/gopsutil/v4/process"
)

// The one list names the same children as asking the OS per process, and a pid that was reused
// after the list was taken is not taken for a member.
func TestChildrenListMatchesAsking(t *testing.T) {
	ps, err := process.Processes()
	if err != nil {
		t.Skip(err)
	}
	stable := func(ids []int, before int64) map[int]bool {
		out := map[int]bool{}
		for _, p := range ids {
			if c := Created(p); c != 0 && c < before {
				out[p] = true
			}
		}
		return out
	}
	before := time.Now().Add(-2 * time.Second).UnixMilli()
	kids, asked, parents := Children(), 0, 0
	for _, p := range ps {
		if asked >= 120 {
			break
		}
		asked++
		// Read both, then drop what exited meanwhile: only processes alive in both readings count.
		list, now := kids.of(int(p.Pid)), childrenNow(int(p.Pid))
		a, b := stable(list, before), stable(now, before)
		if len(b) > 0 {
			parents++
		}
		for k := range b {
			if !a[k] && Created(k) != 0 {
				t.Errorf("child %d of %d is missing from the list", k, p.Pid)
			}
		}
		for k := range a {
			if !b[k] && Created(k) != 0 {
				t.Errorf("the list names %d a child of %d, the OS doesn't", k, p.Pid)
			}
		}
	}
	if parents == 0 {
		t.Skip("no process with children")
	}

	me := os.Getpid()
	parent := os.Getppid()
	reused := Kids{of: func(p int) []int {
		if p == parent {
			return []int{me}
		}
		return nil
	}, takenMS: Created(me) - 1} // the list is older than the process that has this pid now
	if m := Members(parent, Created(parent), nil, 0, reused); m[me] != 0 {
		t.Error("a process started after the list was taken counts as a member")
	}
	reused.takenMS = time.Now().UnixMilli()
	if m := Members(parent, Created(parent), nil, 0, reused); m[me] == 0 {
		t.Error("a child on the list is not a member")
	}
}

func BenchmarkChildrenAsked(b *testing.B) {
	for i := 0; i < b.N; i++ {
		childrenNow(os.Getpid())
	}
}

func BenchmarkChildrenList(b *testing.B) {
	for i := 0; i < b.N; i++ {
		Children().of(os.Getpid())
	}
}
