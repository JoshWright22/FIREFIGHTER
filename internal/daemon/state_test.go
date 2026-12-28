package daemon

import (
	"fmt"
	"os"
	"reflect"
	"runtime"
	"testing"
	"time"

	"github.com/JoshWright22/firefighter/internal/policy"
	"github.com/JoshWright22/firefighter/internal/usage"
)

func bigState(commands int) saved {
	now := time.Now().Round(0)
	hist := func(v float64) *usage.Hist { h := usage.NewHist(0.05); h.Add(v, 1, now); return h }
	s := saved{Accounts: map[string]*policy.Account{"p": {Charged: 3, Bucket: 7}}, History: map[string]*History{},
		Receipts: map[string]*Receipt{}, Frozen: map[int]int64{12: 34}, Open: map[string]OpenJob{"a1": {Client: 5, ClientAt: 6}}}
	for i := 0; i < commands; i++ {
		s.History[fmt.Sprintf(`p|cmd "%d"`, i)] = &History{Runs: i + 1, PeakRAM: 1.5, Name: "train <é>\n", Last: now,
			RAM: hist(1.5), CPU: hist(2), Disk: hist(0.1), Mins: hist(4)}
		s.Receipts[fmt.Sprint(i)] = &Receipt{ID: fmt.Sprint(i), Project: "p", Outcome: "ok", Ended: now}
	}
	return s
}

// The streamed state.json reads back as what was saved, and is nothing special to read.
func TestStateRoundTrip(t *testing.T) {
	t.Setenv("FIREFIGHTER_HOME", t.TempDir())
	for _, n := range []int{0, 1, 50} {
		s := bigState(n)
		if err := s.write(); err != nil {
			t.Fatal(err)
		}
		got := load()
		if len(got.History) != n || len(got.Receipts) != n || got.Accounts["p"].Bucket != 7 || got.Frozen[12] != 34 || got.Open["a1"].Client != 5 {
			t.Fatalf("%d commands: read back %d history, %d receipts, %+v", n, len(got.History), len(got.Receipts), got)
		}
		for k, h := range s.History {
			g := got.History[k]
			if g == nil || g.Name != h.Name || g.Runs != h.Runs || !g.Last.Equal(h.Last) || !reflect.DeepEqual(g.RAM.Buckets, h.RAM.Buckets) {
				t.Fatalf("%q read back as %+v, saved %+v", k, g, h)
			}
		}
	}
}

// A file cut short in its bulk still gives back the frozen processes and the open jobs.
func TestSalvageOfAShortState(t *testing.T) {
	t.Setenv("FIREFIGHTER_HOME", t.TempDir())
	if err := bigState(50).write(); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(statePath())
	if err != nil {
		t.Fatal(err)
	}
	if s := salvage(b[:len(b)/2]); s.Frozen[12] != 34 || s.Open["a1"].Client != 5 {
		t.Fatalf("salvaged %+v", s)
	}
}

// Saving must not build the whole file in memory: it happens every 10 s, for as long as the guard runs.
func TestSavingStateTakesLittleMemory(t *testing.T) {
	t.Setenv("FIREFIGHTER_HOME", t.TempDir())
	s := bigState(3000)
	if err := s.write(); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(statePath())
	if err != nil {
		t.Fatal(err)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	if err := s.write(); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	if got := after.TotalAlloc - before.TotalAlloc; got > 3*uint64(fi.Size()) {
		t.Fatalf("saving a %d KB state allocated %d KB", fi.Size()>>10, got>>10)
	}
}
