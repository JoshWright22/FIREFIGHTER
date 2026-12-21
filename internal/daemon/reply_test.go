package daemon

import (
	"encoding/json"
	"math"
	"net/http/httptest"
	"strings"
	"testing"
)

// 96 replies failed whole (500, "couldn't encode the reply") on one NaN somewhere in them. The client
// gets its answer with the number as 0, and the daemon's own values stay as they were.
func TestReplyWithANaNStillAnswers(t *testing.T) {
	type job struct {
		ID   string  `json:"id"`
		Rate float64 `json:"rate"`
	}
	type view struct {
		Jobs  []*job             `json:"jobs"`
		ByID  map[string]job     `json:"by_id"`
		Score float64            `json:"score"`
		Any   any                `json:"any"`
		Ok    map[string]float64 `json:"ok"`
	}
	live := &job{ID: "a", Rate: math.NaN()}
	v := view{Jobs: []*job{live}, ByID: map[string]job{"b": {ID: "b", Rate: math.Inf(1)}}, Score: 2.5,
		Any: map[string]float64{"x": math.NaN()}, Ok: map[string]float64{"y": 1}}
	w := httptest.NewRecorder()
	reply(w, v)
	if w.Code != 200 {
		t.Fatalf("reply failed: %d %s", w.Code, w.Body)
	}
	var got view
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Jobs[0].Rate != 0 || got.ByID["b"].Rate != 0 || got.Score != 2.5 || got.Ok["y"] != 1 || got.Jobs[0].ID != "a" {
		t.Fatalf("answer: %s", w.Body)
	}
	if !math.IsNaN(live.Rate) || !math.IsInf(v.ByID["b"].Rate, 1) || !math.IsNaN(v.Any.(map[string]float64)["x"]) {
		t.Fatal("the daemon's own values must not change")
	}
	if !strings.Contains(w.Body.String(), `"x":0`) {
		t.Fatalf("a NaN inside an interface is scrubbed too: %s", w.Body)
	}
}
