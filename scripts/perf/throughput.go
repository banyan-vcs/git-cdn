package main

import "strings"

// throughput is what the repetitions of one case delivered and cost: the
// bytes the clients received in one repetition, how long that took, and the
// CPU time each container spent per GiB of it. Zero where nothing was
// received or no repetition was accounted.
type throughput struct {
	mib, seconds, mibs       float64
	nodePerGib, originPerGib float64
	driverPerGib, nodeRSS    float64
	// The node's share in user code and in the kernel, and the time its
	// quota held it back.
	nodeUserPerGib, nodeSysPerGib, nodeThrottledPerGib float64
}

// repetitionThroughput measures one repetition from its window, the samples
// of that repetition and the CPU time accounted around it. Repetitions that
// received nothing are left out.
func repetitionThroughput(samples []sample, it iteration) (throughput, bool) {
	var t throughput
	var bytes int64
	for _, one := range samples {
		if one.Err == "" {
			bytes += one.Bytes
		}
	}
	if bytes == 0 || !it.End.After(it.Start) {
		return t, false
	}
	t.mib = float64(bytes) / (1 << 20)
	t.seconds = it.End.Sub(it.Start).Seconds()
	t.mibs = t.mib / t.seconds
	t.nodeRSS = float64(it.NodeRSSKB) / 1024
	gib := float64(bytes) / float64(uint64(1)<<30)
	t.nodePerGib = float64(it.NodeMS) / gib
	t.originPerGib = float64(it.OriginMS) / gib
	t.driverPerGib = float64(it.DriverMS) / gib
	t.nodeUserPerGib = float64(it.NodeUserMS) / gib
	t.nodeSysPerGib = float64(it.NodeSysMS) / gib
	t.nodeThrottledPerGib = float64(it.NodeThrottledMS) / gib
	return t, true
}

// caseRepetitions measures each repetition of a case.
func caseRepetitions(c *caseResult) []throughput {
	var rows []throughput
	for i, it := range c.Iters {
		lo := i * c.Concurrency
		if c.Concurrency <= 0 || lo+c.Concurrency > len(c.Samples) {
			break
		}
		if one, ok := repetitionThroughput(c.Samples[lo:lo+c.Concurrency], it); ok {
			rows = append(rows, one)
		}
	}
	return rows
}

// summarizeThroughput is the median over repetitions — the largest resident
// set among them.
func summarizeThroughput(rows []throughput) (throughput, bool) {
	if len(rows) == 0 {
		return throughput{}, false
	}
	median := func(pick func(throughput) float64) float64 {
		values := make([]float64, len(rows))
		for i, row := range rows {
			values[i] = pick(row)
		}
		return percentile(values, 0.5)
	}
	t := throughput{
		mib:                 median(func(r throughput) float64 { return r.mib }),
		seconds:             median(func(r throughput) float64 { return r.seconds }),
		mibs:                median(func(r throughput) float64 { return r.mibs }),
		nodePerGib:          median(func(r throughput) float64 { return r.nodePerGib }),
		originPerGib:        median(func(r throughput) float64 { return r.originPerGib }),
		driverPerGib:        median(func(r throughput) float64 { return r.driverPerGib }),
		nodeUserPerGib:      median(func(r throughput) float64 { return r.nodeUserPerGib }),
		nodeSysPerGib:       median(func(r throughput) float64 { return r.nodeSysPerGib }),
		nodeThrottledPerGib: median(func(r throughput) float64 { return r.nodeThrottledPerGib }),
	}
	for _, row := range rows {
		t.nodeRSS = max(t.nodeRSS, row.nodeRSS)
	}
	return t, true
}

func caseThroughput(c *caseResult) (throughput, bool) {
	return summarizeThroughput(caseRepetitions(c))
}

// shapeOf names the shape a case's repository was cut from: a copy for a
// cold case carries the shape's name and the case's own.
func shapeOf(repo string) string {
	return strings.SplitN(strings.TrimSuffix(repo, ".git"), "-", 2)[0]
}
