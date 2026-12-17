package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// containerStat is the cgroup accounting of the container this runs in: the
// CPU time every process in it used, in user code and in the kernel, and
// how long its quota held it back; the memory it holds and has held at most
// — the page cache of the files it wrote included; and the resident set of
// its main process. The driver reads its own; the node and the origin are
// asked over HTTP, so a repetition's cost on each side is known to the
// millisecond, where docker stats samples once a second.
type containerStat struct {
	CPUUsec       int64 `json:"cpu_usec"`
	UserUsec      int64 `json:"user_usec"`
	SystemUsec    int64 `json:"system_usec"`
	ThrottledUsec int64 `json:"throttled_usec"`
	MemBytes      int64 `json:"mem_bytes"`
	PeakBytes     int64 `json:"peak_bytes"`
	RSSBytes      int64 `json:"rss_bytes"`
}

const (
	cpuStatPath    = "/sys/fs/cgroup/cpu.stat"
	memCurrentPath = "/sys/fs/cgroup/memory.current"
	memPeakPath    = "/sys/fs/cgroup/memory.peak"
	mainStatusPath = "/proc/1/status"
)

func readContainerStat() containerStat {
	return parseContainerStat(read(cpuStatPath), read(memCurrentPath), read(memPeakPath), read(mainStatusPath))
}

func read(path string) []byte {
	data, _ := os.ReadFile(path)
	return data
}

// parseContainerStat reads what the cgroup files and the main process's
// status say. Every figure is optional: a file that is missing, on a system
// without cgroup v2 or outside a container of its own, leaves it at zero.
func parseContainerStat(cpu, mem, peak, status []byte) containerStat {
	var s containerStat
	for _, line := range strings.Split(string(cpu), "\n") {
		name, value, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		n, _ := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
		switch name {
		case "usage_usec":
			s.CPUUsec = n
		case "user_usec":
			s.UserUsec = n
		case "system_usec":
			s.SystemUsec = n
		case "throttled_usec":
			s.ThrottledUsec = n
		}
	}
	s.MemBytes = firstNumber(mem)
	s.PeakBytes = firstNumber(peak)
	for _, line := range strings.Split(string(status), "\n") {
		if fields := strings.Fields(line); len(fields) == 3 && fields[0] == "VmRSS:" {
			if kb, err := strconv.ParseInt(fields[1], 10, 64); err == nil && fields[2] == "kB" {
				s.RSSBytes = kb * 1024
			}
		}
	}
	return s
}

func firstNumber(data []byte) int64 {
	fields := strings.Fields(string(data))
	if len(fields) == 0 {
		return 0
	}
	n, _ := strconv.ParseInt(fields[0], 10, 64)
	return n
}

// statCommand serves the accounting of the container it runs in, for the one
// whose main program is not this tool: the node under test starts it beside
// itself, and the driver asks it before and after every repetition.
func statCommand(args []string) error {
	fs := flag.NewFlagSet("stat", flag.ExitOnError)
	listen := fs.String("listen", ":8099", "listen address")
	fs.Parse(args)
	mux := http.NewServeMux()
	mux.HandleFunc("/statz", statHandler)
	fmt.Fprintf(os.Stderr, "perf stat: listening on %s\n", *listen)
	return (&http.Server{Addr: *listen, Handler: mux, ReadHeaderTimeout: time.Minute}).ListenAndServe()
}

func statHandler(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(readContainerStat())
}
