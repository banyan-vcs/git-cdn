package main

import (
	"encoding/json"
	"io"
	"net/http"
	"time"
)

// iteration is one repetition of a case: its window, and what the three
// containers spent inside it. The CPU figures are whole containers — the
// node's Git processes and the origin's upload-pack included. The node's
// time is also split into user code and kernel, and the time its quota
// held it back is kept apart: a figure of one container alone cannot say
// whether a byte cost the node its own work or the kernel's.
type iteration struct {
	Start, End                 time.Time
	NodeMS, OriginMS, DriverMS int64 // CPU time in milliseconds
	NodeUserMS, NodeSysMS      int64 // the node's, in user code and in the kernel
	NodeThrottledMS            int64 // the node's, waiting for its quota
	NodeRSSKB                  int64 // the node process's resident set when the repetition ended
}

// usage reads the cgroup accounting of the three containers: this one
// directly, the node and the origin at their statz endpoints. An endpoint
// left empty is never asked and reads as zero.
type containerUsage struct {
	node, origin string
	client       *http.Client
}

type usageSample struct{ node, origin, driver containerStat }

// spent is the CPU time of one container between two samples.
type spent struct {
	total, user, system, throttled int64 // microseconds
}

type usageDelta struct {
	node, origin, driver spent
}

func (u *containerUsage) take() usageSample {
	if u == nil {
		return usageSample{}
	}
	return usageSample{node: u.ask(u.node), origin: u.ask(u.origin), driver: readContainerStat()}
}

func (u *containerUsage) ask(url string) containerStat {
	var stat containerStat
	if url == "" {
		return stat
	}
	response, err := u.client.Get(url)
	if err != nil {
		return stat
	}
	defer response.Body.Close()
	json.NewDecoder(io.LimitReader(response.Body, 4096)).Decode(&stat)
	return stat
}

// between is what the containers spent from one sample to the next.
func between(before, after usageSample) usageDelta {
	used := func(a, b containerStat) spent {
		return spent{total: b.CPUUsec - a.CPUUsec, user: b.UserUsec - a.UserUsec,
			system: b.SystemUsec - a.SystemUsec, throttled: b.ThrottledUsec - a.ThrottledUsec}
	}
	return usageDelta{node: used(before.node, after.node), origin: used(before.origin, after.origin), driver: used(before.driver, after.driver)}
}
