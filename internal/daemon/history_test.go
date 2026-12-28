package daemon

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// Josh 12/25: a page to see how the PC is used by agents. The guard records a line a minute: what
// each project and the human used, the reserve, and where each job stood and why.
func TestHistoryRecordsWhoUsedWhatEachMinute(t *testing.T) {
	d := testDaemon(t)
	run := d.addRunning("train", 6, time.Now().Add(-10*time.Minute))
	run.cpuNow, run.vramGB, run.gpuUtil = 4, 5, 70
	w := d.addWaiting("scorer", 40, 30, time.Minute)
	d.snap.CPUBusy, d.snap.GPUs[0].UsedGB, d.snap.GPUs[0].Util = 6, 7, 90
	d.agentProgs = map[string]float64{"hub-apply": 2} // its headless Chrome, outside every job: not the human's
	m0 := time.Unix((time.Now().Unix()/60)*60, 0)
	for s := 0; s < 60; s += 2 {
		d.sampleHistory(m0.Add(time.Duration(s)*time.Second), 2)
	}
	d.sampleHistory(m0.Add(61*time.Second), 2) // the minute closes
	kept := func() []Sample { return d.historySince(time.Unix(0, 0)) }
	hist := kept()
	if len(hist) != 1 {
		t.Fatalf("%d samples", len(hist))
	}
	s := hist[0]
	if s.CPU["p"] != 4 || s.CPU["you"] != 2 || s.Mem["p"] != 6 || s.Mem["you"] != 4 || s.Mem["outside"] != 2 || s.Out["hub-apply"] != 2 || s.VMem["p"] != 5 || s.VMem["you"] != 2 || s.GPU["you"] != 20 {
		t.Fatalf("who used what: %+v", s)
	}
	if s.Wait != [2]int{1, 0} || s.Res[1] != round1(d.ramFloor()) || s.RAM != 32 {
		t.Fatalf("wait/reserve: %+v", s)
	}
	var mw *Mark
	for i := range s.Jobs {
		if s.Jobs[i].ID == w.ID {
			mw = &s.Jobs[i]
		}
	}
	if mw == nil || mw.S != "waiting" || mw.W == "" || mw.N != "scorer" {
		t.Fatalf("waiting job's mark: %+v", s.Jobs)
	}
	// Its reason goes out once; the next minute's mark leaves it out, and a page that starts there
	// gets it filled in.
	for s := 62; s < 122; s += 2 {
		d.sampleHistory(m0.Add(time.Duration(s)*time.Second), 2)
	}
	if hist = kept(); len(hist) != 2 {
		t.Fatalf("%d samples", len(hist))
	}
	for _, mk := range hist[1].Jobs {
		if mk.ID == w.ID && mk.W != "" {
			t.Fatalf("reason sent again: %+v", mk)
		}
	}
	from := d.historySince(time.Unix(hist[1].T*60, 0))
	if len(from) != 1 {
		t.Fatalf("since: %d", len(from))
	}
	for _, mk := range from[0].Jobs {
		if mk.ID == w.ID && mk.W != mw.W {
			t.Fatalf("reason not carried to the page's first minute: %+v", mk)
		}
	}
	// It survives a guard restart, which drops what is older than a day and a line cut short.
	b, err := os.ReadFile(historyPath())
	if err != nil {
		t.Fatal(err)
	}
	old := fmt.Sprintf("{\"t\":%d,\"u\":\"away\"}\n", time.Now().Unix()/60-historyKeep-5)
	if err := os.WriteFile(historyPath(), []byte(old+string(b)+`{"t":99999999,"u":"aw`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := trimHistory(time.Now()); err != nil {
		t.Fatal(err)
	}
	if after, _ := os.ReadFile(historyPath()); string(after) != string(b) {
		t.Fatalf("trimmed to %s, want %s", after, b)
	}
	if got := kept(); len(got) != 2 || got[0].CPU["p"] != 4 {
		t.Fatalf("reloaded: %+v", got)
	}
}

// The page and its data open with the page's key only, read-only; the key opens nothing else.
func TestViewPageNeedsItsKeyAndOpensNothingElse(t *testing.T) {
	d := testDaemon(t)
	d.Token = "secret-token"
	h := d.routes()
	get := func(path string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", path, nil)
		r.Host = "127.0.0.1:1"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	k := ViewKey(d.Token)
	if w := get("/view?k=" + k); w.Code != 200 || !strings.Contains(w.Body.String(), "<svg id=\"cpu\"") || !strings.Contains(w.Header().Get("Content-Security-Policy"), "default-src 'none'") {
		t.Fatalf("page: %d %s", w.Code, w.Header())
	}
	w := get("/view/data?k=" + k)
	var vd ViewData
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &vd) != nil || vd.Status.Machine["cpus"] != 16 {
		t.Fatalf("data: %d %s", w.Code, w.Body)
	}
	if w := get("/view?k=wrong"); w.Code != 403 || !strings.Contains(w.Body.String(), "firefighter view") {
		t.Fatalf("wrong key: %d %s", w.Code, w.Body)
	}
	if w := get("/v1/status?k=" + k); w.Code != 403 {
		t.Fatalf("the page's key opened the API: %d", w.Code)
	}
	if k == d.Token || len(k) != 32 {
		t.Fatalf("key %q", k)
	}
}
