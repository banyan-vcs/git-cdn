package main

import (
	"fmt"
	"math"
	"sort"
	"strings"
)

type summary struct {
	ok, failed   int
	p50, p90     float64
	max, mean    float64
	ttfb50       float64
	discovery50  float64
	mib, posts   float64 // per command
	followups    float64 // later fetch rounds per command
	followMiB    float64 // and their response
	p50Discovery float64
	mix          string
}

func summarize(samples []sample) summary {
	var s summary
	var ms, ttfb, discovery []float64
	var bytes, posts, followups, followBytes float64
	statuses := map[string]int{}
	for _, one := range samples {
		if one.Err != "" {
			s.failed++
			continue
		}
		s.ok++
		ms = append(ms, float64(one.Ms))
		ttfb = append(ttfb, float64(one.TTFB))
		discovery = append(discovery, float64(one.Discovery))
		bytes += float64(one.Bytes)
		posts += float64(one.Posts)
		followups += float64(one.Followups)
		followBytes += one.FollowMiB
		status := one.Cache
		if status == "" {
			status = "none"
		}
		if one.Pack != "" {
			status += "/" + one.Pack
		}
		statuses[status]++
	}
	if s.ok > 0 {
		s.p50, s.p90, s.max, s.mean = percentile(ms, 0.5), percentile(ms, 0.9), percentile(ms, 1), mean(ms)
		s.ttfb50, s.p50Discovery = percentile(ttfb, 0.5), percentile(discovery, 0.5)
		s.mib, s.posts = bytes/float64(s.ok)/(1<<20), posts/float64(s.ok)
		s.followups, s.followMiB = followups/float64(s.ok), followBytes/float64(s.ok)
	}
	s.discovery50 = s.p50Discovery
	var parts []string
	for status, n := range statuses {
		parts = append(parts, fmt.Sprintf("%s×%d", status, n))
	}
	sort.Strings(parts)
	s.mix = strings.Join(parts, " ")
	return s
}

func mean(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	var total float64
	for _, value := range values {
		total += value
	}
	return total / float64(len(values))
}

// percentile is the smallest value at or above the fraction of the samples.
func percentile(values []float64, fraction float64) float64 {
	if len(values) == 0 {
		return 0
	}
	sorted := append([]float64(nil), values...)
	sort.Float64s(sorted)
	index := int(math.Ceil(fraction*float64(len(sorted)))) - 1
	return sorted[max(0, min(index, len(sorted)-1))]
}

// later prints the fetch rounds that followed a command's own: how many
// per command, and the size of their responses.
func later(s summary) string {
	if s.followups == 0 {
		return "—"
	}
	return fmt.Sprintf("×%.1f, %.2f MiB", s.followups, s.followMiB)
}

// ms prints a duration: milliseconds up to a second, then seconds.
func ms(value float64) string {
	if value >= 1000 {
		return fmt.Sprintf("%.2fs", value/1000)
	}
	return fmt.Sprintf("%.0fms", value)
}
