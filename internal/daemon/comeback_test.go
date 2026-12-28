package daemon

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/JoshWright22/firefighter/internal/policy"
)

// 12/25: waiting jobs left the line at exactly 30 and 120 minutes, their agents' shell time limits,
// and came back at the end of it.
func TestAJobWhoseClientStoppedKeepsItsWait(t *testing.T) {
	d := testDaemon(t)
	now := time.Now()
	again := func(j *job) *policy.Ticket {
		return &policy.Ticket{ID: NewID(), Project: j.Project, Name: j.Name, CmdHash: j.CmdHash, Created: now}
	}
	waited := func(tk *policy.Ticket) float64 { return now.Sub(tk.Created).Round(time.Second).Minutes() }

	j := d.addWaiting("elements page", 2, 5, 120*time.Minute)
	j.ClientPID, j.clientAt = 999999, 1 // killed by the shell
	d.reap(now)
	if d.jobs[j.ID].State != "done" {
		t.Fatalf("a job whose client is gone leaves the line: %s", d.jobs[j.ID].State)
	}

	other := again(j)
	other.CmdHash = "another command"
	d.comeBack(other, now)
	if waited(other) != 0 {
		t.Fatalf("another command takes no one's place: %.0f min", waited(other))
	}
	back := again(j)
	d.comeBack(back, now)
	if waited(back) != 120 {
		t.Fatalf("it keeps the 120 minutes it waited: %.0f", waited(back))
	}
	twin := again(j)
	d.comeBack(twin, now)
	if waited(twin) != 0 {
		t.Fatalf("a wait counts once: %.0f min", waited(twin))
	}

	// Its place is held for comebackWithin, and the time away isn't added to its wait.
	k := d.addWaiting("late", 2, 5, 40*time.Minute)
	k.ClientPID, k.clientAt = 999999, 1
	d.reap(now)
	left := d.left[comebackKey(k.Ticket)]
	left.at = now.Add(-10 * time.Minute)
	d.left[comebackKey(k.Ticket)] = left
	soon := again(k)
	d.comeBack(soon, now)
	if waited(soon) != 40 {
		t.Fatalf("10 minutes away add nothing: %.0f min", waited(soon))
	}
	left.at = now.Add(-comebackWithin - time.Minute)
	d.left[comebackKey(k.Ticket)] = left
	late := again(k)
	d.comeBack(late, now)
	if waited(late) != 0 {
		t.Fatalf("too late, it starts over: %.0f min", waited(late))
	}

	// A running job that lost its client had its turn: nothing to keep.
	r := d.addRunning("ran", 2, now.Add(-time.Hour))
	r.ClientPID, r.clientAt = 999999, 1
	d.reap(now)
	ran := again(r)
	d.comeBack(ran, now)
	if waited(ran) != 0 {
		t.Fatalf("a job that ran starts over: %.0f min", waited(ran))
	}
}

// The same through the API: the client cancels its own job as its shell stops it (runner.go), and the
// next submit takes the place; after someone else's cancel it doesn't.
func TestComingBackThroughTheAPI(t *testing.T) {
	d := testDaemon(t)
	d.snap.RAMAvailGB = 3.5 // nothing starts: the job stays in line
	cancel := func(j *job) {
		t.Helper()
		r := httptest.NewRequest("POST", "/v1/tickets/"+j.ID+"/cancel", strings.NewReader(`{"project":"p"}`))
		r.RemoteAddr = "127.0.0.1:5" // a caller that can't be looked up: -1
		r.SetPathValue("id", j.ID)
		r.SetPathValue("verb", "cancel")
		w := httptest.NewRecorder()
		d.act(w, r)
		if w.Code != 200 {
			t.Fatalf("cancel: %d %s", w.Code, w.Body)
		}
	}
	submit := func(j *job) float64 {
		t.Helper()
		b, _ := json.Marshal(policy.Ticket{Project: j.Project, Name: j.Name, CmdHash: j.CmdHash, RAMGB: 8, Minutes: 30})
		r := httptest.NewRequest("POST", "/v1/tickets", strings.NewReader(string(b)))
		r.RemoteAddr = "127.0.0.1:5"
		w := httptest.NewRecorder()
		d.create(w, r)
		var v struct{ ID string }
		if err := json.Unmarshal(w.Body.Bytes(), &v); w.Code != 200 || err != nil || d.jobs[v.ID] == nil {
			t.Fatalf("submit: %d %s", w.Code, w.Body)
		}
		return time.Since(d.jobs[v.ID].Created).Minutes()
	}

	own := d.addWaiting("own client", 8, 30, 30*time.Minute)
	own.ClientPID = -1 // the caller itself
	cancel(own)
	if got := submit(own); got < 29.9 || got > 31 {
		t.Fatalf("it comes back with its 30 minutes: %.1f", got)
	}
	asked := d.addWaiting("asked for", 8, 30, 30*time.Minute)
	asked.ClientPID = 4242
	cancel(asked)
	if got := submit(asked); got > 1 {
		t.Fatalf("a job cancelled on purpose starts over: %.1f", got)
	}
}
