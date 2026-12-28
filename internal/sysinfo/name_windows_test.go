package sysinfo

import (
	"testing"

	"github.com/shirou/gopsutil/v4/process"
)

// The same names gopsutil gives, for every process running here, without its buffers.
func TestNameOfMatchesGopsutil(t *testing.T) {
	ps, err := process.Processes()
	if err != nil {
		t.Fatal(err)
	}
	same := 0
	for _, p := range ps {
		want, werr := p.Name()
		got, err := nameOf(p)
		if werr != nil || err != nil {
			continue // protected, or gone between the two questions
		}
		if got != want {
			t.Errorf("pid %d: %q, gopsutil says %q", p.Pid, got, want)
		}
		same++
	}
	if same < 5 {
		t.Fatalf("only %d processes compared", same)
	}
}
