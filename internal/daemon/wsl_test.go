package daemon

import (
	"testing"
	"time"

	"github.com/JoshWright22/firefighter/internal/sysinfo"
)

// 12/17 (robotics-loop): a job's .cmd ran `wsl.exe -- bash run.sh`; three JAX processes used about
// 10 of 16 CPUs inside the WSL VM. The VM's CPU counted as the human's, and pausing the job froze
// only wsl.exe while the Linux processes ran on.

func TestShareVMCPUGoesToWSLJobs(t *testing.T) {
	meas := map[string]measured{
		"a": {cpuSec: map[int]float64{10: 1}, wsl: true},
		"b": {cpuSec: map[int]float64{20: 1}, wsl: true},
		"c": {cpuSec: map[int]float64{30: 1}},
	}
	governed := map[int]bool{}
	shareVMCPU(meas, func() float64 { return 100 }, governed)
	if meas["a"].cpuSec[vmCPUKey] != 50 || meas["b"].cpuSec[vmCPUKey] != 50 {
		t.Fatalf("the VM's CPU is split between the WSL jobs: %v %v", meas["a"].cpuSec, meas["b"].cpuSec)
	}
	if _, ok := meas["c"].cpuSec[vmCPUKey]; ok {
		t.Fatal("a job that doesn't run wsl.exe gets none of it")
	}
	if !governed[vmCPUKey] {
		t.Fatal("the VM is marked governed, so the human's CPU leaves vmmem out")
	}

	called := false
	none := map[string]measured{"c": {cpuSec: map[int]float64{30: 1}}}
	g2 := map[int]bool{}
	shareVMCPU(none, func() float64 { called = true; return 100 }, g2)
	if called || g2[vmCPUKey] {
		t.Fatal("no WSL job: the VM isn't read and stays the human's")
	}
}

func TestWSLJobCountsVMCPUAndGetsSignals(t *testing.T) {
	d := testDaemon(t)
	d.wslQ = make(chan wslCmd, 16)
	now := time.Now()
	j := d.addRunning("robotics", 2, now.Add(-time.Minute))
	j.CPUs = 4
	members := map[int]int64{4242: 1}
	tickAt := func(at time.Time, vmSec float64, dt time.Duration) {
		m := map[string]measured{j.ID: {members: members, cpuSec: map[int]float64{4242: 0.1}, ramGB: 2, wsl: true}}
		shareVMCPU(m, func() float64 { return vmSec }, map[int]bool{})
		d.applyMeasurements(m, at, dt)
	}
	tickAt(now, 1000, 0)
	if !j.wsl {
		t.Fatal("a job running wsl.exe is known as a WSL job")
	}
	tickAt(now.Add(5*time.Second), 1050, 5*time.Second) // the VM used 50 CPU-seconds in 5 s
	if j.cpuNow < 9.9 || j.cpuNow > 10.1 {
		t.Fatalf("the VM's 10 CPUs count as the job's: cpuNow %.2f", j.cpuNow)
	}

	d.enforceCPU()
	got := drainWSL(d)
	if len(got) != 2 || got[0].action != sysinfo.WSLNice || got[1].action != sysinfo.WSLPin || got[1].cpus != 4 || got[1].id != j.ID {
		t.Fatalf("its Linux processes get the lowest priority and are pinned to its declared 4 CPUs: %+v", got)
	}
	d.enforceCPU()
	if got := drainWSL(d); len(got) != 0 {
		t.Fatalf("pinned and niced once, not every tick: %+v", got)
	}
	j.wslNiceAt = time.Now().Add(-wslNiceEvery - time.Second)
	if got := drainWSL2(d); len(got) != 1 || got[0].action != sysinfo.WSLNice {
		t.Fatalf("new Linux processes are niced again every minute: %+v", got)
	}

	d.suspend(j)
	if got := drainWSL(d); len(got) != 1 || got[0].action != sysinfo.WSLStop {
		t.Fatalf("suspending it stops its Linux processes: %+v", got)
	}
	d.resume(j)
	if got := drainWSL(d); len(got) != 1 || got[0].action != sysinfo.WSLCont {
		t.Fatalf("resuming it continues them: %+v", got)
	}
	d.killJob(j, now)
	if got := drainWSL(d); len(got) == 0 || got[0].action != sysinfo.WSLKill {
		t.Fatalf("stopping it kills them: %+v", got)
	}
}

func TestWSLCPUs(t *testing.T) {
	for _, c := range []struct{ allow, declared, want int }{{12, 0, 12}, {12, 4, 4}, {3, 8, 3}} {
		if got := wslCPUs(c.allow, c.declared); got != c.want {
			t.Errorf("wslCPUs(%d, %d) = %d, want %d", c.allow, c.declared, got, c.want)
		}
	}
}

func drainWSL2(d *Daemon) []wslCmd {
	d.enforceCPU()
	return drainWSL(d)
}

func drainWSL(d *Daemon) []wslCmd {
	var out []wslCmd
	for {
		select {
		case c := <-d.wslQ:
			out = append(out, c)
		default:
			return out
		}
	}
}
