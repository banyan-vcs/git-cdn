// Package histogram counts how long things take, in whole microseconds
// under fixed upper bounds, and hands the counts to the renderer of
// /metrics. Every sample stays an integer, like the rest of the export.
package histogram

import (
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Bounds are the upper bounds of the buckets, in microseconds: close
// together where a warm response is prepared, far apart where a clone
// streams or a collection runs. histogram_quantile reads the first bucket
// from zero, so a fast path has a number to show.
var Bounds = [...]int64{50, 100, 250, 500, 1000, 2500, 5000, 10000, 25000, 50000, 100000, 250000, 500000,
	1000000, 2500000, 5000000, 10000000, 30000000, 60000000, 300000000}

// A Histogram counts observations. The zero value is ready to use, and
// every method is safe for concurrent use.
type Histogram struct {
	// buckets holds the observations of each range: bucket i those of at
	// most Bounds[i] microseconds, the last one the rest.
	buckets [len(Bounds) + 1]atomic.Int64
	sum     atomic.Int64
	count   atomic.Int64
}

// Observe counts a duration.
func (h *Histogram) Observe(d time.Duration) {
	us := d.Microseconds()
	h.buckets[bucket(us)].Add(1)
	h.sum.Add(us)
	h.count.Add(1)
}

// bucket is the bucket us microseconds fall in. A bound includes what is
// equal to it, as Prometheus reads le.
func bucket(us int64) int {
	for i, bound := range Bounds {
		if us <= bound {
			return i
		}
	}
	return len(Bounds)
}

// Bucket is how many observations fell in bucket i, which is not a
// cumulative count.
func (h *Histogram) Bucket(i int) int64 { return h.buckets[i].Load() }

// Sum is the microseconds observed in all, Count the observations.
func (h *Histogram) Sum() int64   { return h.sum.Load() }
func (h *Histogram) Count() int64 { return h.count.Load() }

// A Group is one Histogram per combination of label values, the first
// observation of a combination creating its histogram.
type Group struct {
	mu     sync.RWMutex
	series map[string]*Series
}

// Observe counts a duration under the values of the group's labels.
func (g *Group) Observe(d time.Duration, values ...string) {
	key := strings.Join(values, "\xff")
	g.mu.RLock()
	s := g.series[key]
	g.mu.RUnlock()
	if s == nil {
		g.mu.Lock()
		if g.series == nil {
			g.series = make(map[string]*Series)
		}
		if s = g.series[key]; s == nil {
			s = &Series{Values: append([]string(nil), values...), Histogram: &Histogram{}}
			g.series[key] = s
		}
		g.mu.Unlock()
	}
	s.Histogram.Observe(d)
}

// Series is every histogram of the group, by label values in sorted order
// so that /metrics reads the same way each time. A combination appears
// once it was observed.
func (g *Group) Series() []Series {
	g.mu.RLock()
	all := make([]Series, 0, len(g.series))
	for _, s := range g.series {
		all = append(all, *s)
	}
	g.mu.RUnlock()
	slices.SortFunc(all, func(a, b Series) int { return slices.Compare(a.Values, b.Values) })
	return all
}

// Series is the histogram of one combination of a Group's label values.
type Series struct {
	Values    []string
	Histogram *Histogram
}
