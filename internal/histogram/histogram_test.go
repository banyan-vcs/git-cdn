package histogram

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A bound includes what is equal to it, the last bucket is open, and sum
// and count follow the observations.
func TestObserveSortsDurationsIntoBuckets(t *testing.T) {
	var h Histogram
	for _, us := range []int64{0, 50, 51, 500, 1000, 999999, 300000001} {
		h.Observe(time.Duration(us) * time.Microsecond)
	}
	// 0 and 50 fall in the first bucket and 51 in the second; 500 and
	// 1000 fall on their bounds; 999999 in the bucket up to a millisecond;
	// 300000001 past the last bound.
	require.Equal(t, []int64{2, 1, 0, 1, 1, 0, 0, 0, 0, 0, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 1}, buckets(&h))
	require.EqualValues(t, 0+50+51+500+1000+999999+300000001, h.Sum())
	require.EqualValues(t, 7, h.Count())
}

func buckets(h *Histogram) []int64 {
	all := make([]int64, len(Bounds)+1)
	for i := range all {
		all[i] = h.Bucket(i)
	}
	return all
}

// A combination of label values gets its histogram from its first
// observation, and the group lists the combinations in sorted order.
func TestGroupKeepsOneHistogramPerCombination(t *testing.T) {
	var g Group
	g.Observe(3*time.Millisecond, "hydration")
	g.Observe(7*time.Millisecond, "objects")
	g.Observe(time.Millisecond, "pack")
	g.Observe(2*time.Millisecond, "hydration")
	g.Observe(4*time.Millisecond, "fetch", "HIT")
	g.Observe(5*time.Millisecond, "fetch", "MISS")
	all := g.Series()
	require.Equal(t, [][]string{{"fetch", "HIT"}, {"fetch", "MISS"}, {"hydration"}, {"objects"}, {"pack"}}, values(all))
	require.Equal(t, []int64{1, 1, 2, 1, 1}, counts(all))
	require.EqualValues(t, 5000, all[2].Histogram.Sum())
}

func values(all []Series) [][]string {
	names := make([][]string, len(all))
	for i, s := range all {
		names[i] = s.Values
	}
	return names
}

func counts(all []Series) []int64 {
	total := make([]int64, len(all))
	for i, s := range all {
		total[i] = s.Histogram.Count()
	}
	return total
}

// First observations of the same combination made together create one
// histogram, and none of the observations is lost.
func TestGroupCreatesAHistogramOnceUnderConcurrency(t *testing.T) {
	var g Group
	const observed = 64
	var wg sync.WaitGroup
	for i := range observed {
		wg.Add(1)
		go func() {
			defer wg.Done()
			g.Observe(time.Duration(i)*time.Millisecond, "fetch")
		}()
	}
	wg.Wait()
	all := g.Series()
	require.Len(t, all, 1)
	require.EqualValues(t, observed, all[0].Histogram.Count())
}
