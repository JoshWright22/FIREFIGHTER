package usage

import (
	"cmp"
	"encoding/json"
	"slices"
	"strconv"
)

// Buckets are a histogram's non-empty buckets, lowest first. The guard holds thousands of histograms
// of one to a few buckets: a map for each took several times the memory of what is in it. In JSON it
// is the object a map[int]float64 would be.
type Buckets []Bucket

// Bucket is one bucket and its decayed weight.
type Bucket struct {
	K int
	W float64
}

func (b *Buckets) add(k int, w float64) {
	i, ok := slices.BinarySearchFunc(*b, k, func(x Bucket, k int) int { return cmp.Compare(x.K, k) })
	if ok {
		(*b)[i].W += w
		return
	}
	if len(*b) == cap(*b) && len(*b) < 8 {
		*b = slices.Grow(*b, 1) // short lists grow by one: most never pass a few
	}
	*b = slices.Insert(*b, i, Bucket{k, w})
}

func (b Buckets) MarshalJSON() ([]byte, error) {
	out := make([]byte, 0, 2+26*len(b))
	out = append(out, '{')
	for i, x := range b {
		if i > 0 {
			out = append(out, ',')
		}
		out = append(out, '"')
		out = strconv.AppendInt(out, int64(x.K), 10)
		out = append(out, '"', ':')
		out = strconv.AppendFloat(out, x.W, 'g', -1, 64)
	}
	return append(out, '}'), nil
}

func (b *Buckets) UnmarshalJSON(j []byte) error {
	var m map[int]float64
	if err := json.Unmarshal(j, &m); err != nil {
		return err
	}
	*b = nil
	if len(m) == 0 {
		return nil
	}
	*b = make(Buckets, 0, len(m))
	for k, w := range m {
		*b = append(*b, Bucket{k, w})
	}
	slices.SortFunc(*b, func(x, y Bucket) int { return cmp.Compare(x.K, y.K) })
	return nil
}
