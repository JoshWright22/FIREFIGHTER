package usage

import (
	"encoding/json"
	"math"
	"math/rand"
	"reflect"
	"testing"
	"time"
)

// Buckets hold what a map would, in order, and read and write the JSON older versions do.
func TestBucketsAreAMapInJSON(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	h, m, now := NewHist(0.05), map[int]float64{}, time.Now()
	for i := 0; i < 500; i++ {
		v := math.Exp(r.Float64()*12 - 4)
		h.Add(v, 0.5, now)
		m[h.bucket(v)] += 0.5
	}
	b, err := json.Marshal(h.Buckets)
	if err != nil {
		t.Fatal(err)
	}
	var back map[int]float64
	if err := json.Unmarshal(b, &back); err != nil || !reflect.DeepEqual(back, m) {
		t.Fatalf("%v: a map reads %v, want %v", err, back, m)
	}
	old, _ := json.Marshal(m)
	var got Buckets
	if err := json.Unmarshal(old, &got); err != nil || !reflect.DeepEqual(got, h.Buckets) {
		t.Fatalf("%v: read %v, want %v", err, got, h.Buckets)
	}
	h.Scale(1e-9)
	if len(h.Buckets) != 0 || h.Weight != 0 || h.Percentile(0.9) != 0 || h.Max() != 0 {
		t.Fatalf("faded to %+v", h)
	}
}
