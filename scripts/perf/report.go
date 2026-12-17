package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"
)

func reportCommand(args []string) error {
	fs := flag.NewFlagSet("report", flag.ExitOnError)
	resultsPath := fs.String("results", "/out/results.json", "results.json written by run")
	logPath := fs.String("node-log", "", "the node's log, JSON lines, captured over the run")
	outPath := fs.String("out", "/out/report.md", "the Markdown report to write")
	fs.Parse(args)
	data, err := os.ReadFile(*resultsPath)
	if err != nil {
		return err
	}
	var res results
	if err := json.Unmarshal(data, &res); err != nil {
		return err
	}
	var events []event
	if *logPath != "" {
		if events, err = parseNodeLog(*logPath); err != nil {
			return err
		}
	}
	var out strings.Builder
	writeReport(&out, &res, events)
	if err := os.WriteFile(*outPath, []byte(out.String()), 0o644); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "report written to %s\n", *outPath)
	return nil
}

type event struct {
	at    time.Time
	level string
	msg   string
	attrs map[string]any
}

func parseNodeLog(path string) ([]event, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	var events []event
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 1<<20), 8<<20)
	for scanner.Scan() {
		var record map[string]any
		if json.Unmarshal(scanner.Bytes(), &record) != nil {
			continue
		}
		msg, _ := record["msg"].(string)
		stamp, _ := record["time"].(string)
		at, err := time.Parse(time.RFC3339Nano, stamp)
		if err != nil || msg == "" {
			continue
		}
		level, _ := record["level"].(string)
		delete(record, "msg")
		delete(record, "time")
		delete(record, "level")
		events = append(events, event{at: at, level: level, msg: msg, attrs: record})
	}
	sort.SliceStable(events, func(i, j int) bool { return events[i].at.Before(events[j].at) })
	return events, scanner.Err()
}

func number(attrs map[string]any, key string) float64 {
	value, _ := attrs[key].(float64)
	return value
}

func text(attrs map[string]any, key string) string {
	value, _ := attrs[key].(string)
	return value
}

// gitWork is what the node's Git processes of one command did in a window.
type gitWork struct {
	n         int
	ms, queue float64
	maxQueue  float64
	failed    int
}

// nodeWork is what the node did between two instants, read from its log.
type nodeWork struct {
	requests      map[string]int
	probes        int
	probeMs       float64
	probeMax      float64
	probeKiB      float64
	probeRefs     float64
	passed        map[string]int
	passedKiB     float64
	hydrations    int
	hydratedMs    []float64
	generations   int
	generatedMs   []float64
	reconciles    int
	reconcileMs   float64
	maintenance   map[string]int
	maintenanceMs float64
	git           map[string]*gitWork
	warnings      map[string]int
}

func newWork() *nodeWork {
	return &nodeWork{requests: map[string]int{}, passed: map[string]int{}, maintenance: map[string]int{}, git: map[string]*gitWork{}, warnings: map[string]int{}}
}

func workBetween(events []event, start, end time.Time) *nodeWork {
	w := newWork()
	i := sort.Search(len(events), func(i int) bool { return !events[i].at.Before(start) })
	for ; i < len(events) && !events[i].at.After(end); i++ {
		e := events[i]
		a := e.attrs
		switch e.msg {
		case "repository request completed":
			key := fmt.Sprintf("%s %s/%s %v", a["method"], a["cache_status"], a["pack_cache_status"], a["status"])
			w.requests[key]++
		case "upstream refs refreshed":
			w.probes++
			w.probeMs += number(a, "duration_ms")
			w.probeMax = max(w.probeMax, number(a, "duration_ms"))
			w.probeKiB += number(a, "response_bytes") / 1024
			w.probeRefs = max(w.probeRefs, number(a, "ref_count"))
		case "upstream passthrough completed":
			w.passed[text(a, "reason")]++
			w.passedKiB += number(a, "upstream_response_bytes") / 1024
		case "cache objects hydrated":
			w.hydrations++
			w.hydratedMs = append(w.hydratedMs, number(a, "duration_ms"))
		case "local pack generated":
			w.generations++
			w.generatedMs = append(w.generatedMs, number(a, "duration_ms"))
		case "cache refs reconciled":
			w.reconciles++
			w.reconcileMs += number(a, "duration_ms")
		case "cache maintenance completed":
			w.maintenance[text(a, "operation")]++
			w.maintenanceMs += number(a, "duration_ms")
		case "native Git command completed":
			g := w.git[text(a, "command")]
			if g == nil {
				g = &gitWork{}
				w.git[text(a, "command")] = g
			}
			g.n++
			g.ms += number(a, "duration_ms")
			g.queue += number(a, "queue_wait_ms")
			g.maxQueue = max(g.maxQueue, number(a, "queue_wait_ms"))
			if failed, ok := a["success"].(bool); ok && !failed {
				g.failed++
			}
		default:
			if e.level == "WARN" || e.level == "ERROR" {
				w.warnings[e.msg]++
			}
		}
	}
	return w
}

func (w *nodeWork) gitCount() (n int, ms, queue float64, failed int) {
	for _, g := range w.git {
		n += g.n
		ms += g.ms
		queue += g.queue
		failed += g.failed
	}
	return n, ms, queue, failed
}

// gitBreakdown names each Git command with its count and total time.
func (w *nodeWork) gitBreakdown() string {
	var commands []string
	for command := range w.git {
		commands = append(commands, command)
	}
	sort.Strings(commands)
	parts := make([]string, 0, len(commands))
	for _, command := range commands {
		g := w.git[command]
		parts = append(parts, fmt.Sprintf("%s×%d %s", command, g.n, ms(g.ms)))
	}
	return strings.Join(parts, ", ")
}

func (w *nodeWork) passedCount() int {
	var n int
	for _, count := range w.passed {
		n += count
	}
	return n
}

func (w *nodeWork) passedReasons() string {
	var reasons []string
	for reason, count := range w.passed {
		reasons = append(reasons, fmt.Sprintf("%s×%d", reason, count))
	}
	sort.Strings(reasons)
	return strings.Join(reasons, " ")
}

func total(values []float64) float64 {
	var sum float64
	for _, value := range values {
		sum += value
	}
	return sum
}

func writeReport(out *strings.Builder, res *results, events []event) {
	fmt.Fprintf(out, "# git-cdn performance run: %s\n\n", res.Profile)
	cpus, _ := res.Env["cpus"].(float64)
	fmt.Fprintf(out, "Git on the client, the origin and the driver image: %v. Driver CPU quota: %.1f. Concurrency sweep: %v; large repositories: %v. %v repetitions per level.\n\n",
		res.Env["git"], cpus, res.Env["concurrency"], res.Env["big_concurrency"], res.Env["repeats"])
	var keys []string
	for key := range res.Notes {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		fmt.Fprintf(out, "- %s: %s\n", key, res.Notes[key])
	}
	if len(keys) > 0 {
		out.WriteString("\n")
	}
	if len(res.Repos) > 0 {
		out.WriteString("| Repository | Commits | Refs | Pack MiB | Advertisement KiB |\n| --- | ---: | ---: | ---: | ---: |\n")
		for _, r := range res.Repos {
			fmt.Fprintf(out, "| %s | %d | %d | %.1f | %.0f |\n", r.Name, r.Commits, r.Refs, r.PackMiB, r.AdKiB)
		}
		out.WriteString("\n")
	}
	sets := []string{}
	seen := map[string]bool{}
	for _, c := range res.Cases {
		if !seen[c.Set] {
			seen[c.Set] = true
			sets = append(sets, c.Set)
		}
	}
	for _, set := range sets {
		fmt.Fprintf(out, "## %s\n\n", set)
		if hasLog := len(events) > 0; hasLog {
			out.WriteString("| Case | End | c | ok | fail | p50 | p90 | max | TTFB p50 | MiB | POSTs | Later fetches | Response | Probes | Hydrations | Generated | Git procs | Git time | Queue |\n")
			out.WriteString("| --- | --- | ---: | ---: | ---: | --- | --- | --- | --- | --- | --- | ---: | ---: | --- | --- | --- | --- |\n")
		} else {
			out.WriteString("| Case | End | c | ok | fail | p50 | p90 | max | TTFB p50 | MiB | POSTs | Later fetches | Response |\n| --- | --- | ---: | ---: | ---: | --- | --- | --- | --- | --- | ---: | ---: | --- | --- | --- | --- |\n")
		}
		for _, c := range res.Cases {
			if c.Set != set {
				continue
			}
			st := summarize(c.Samples)
			if c.Skipped != "" || c.Samples == nil {
				fmt.Fprintf(out, "| %s | %s | %d | skipped: %s |\n", c.Name, c.Target, c.Concurrency, c.Skipped)
				continue
			}
			if len(events) == 0 {
				fmt.Fprintf(out, "| %s | %s | %d | %d | %d | %s | %s | %s | %s | %.2f | %.1f | %s | %s |\n",
					c.Name, c.Target, c.Concurrency, st.ok, st.failed, ms(st.p50), ms(st.p90), ms(st.max), ms(st.ttfb50), st.mib, st.posts, later(st), st.mix)
				continue
			}
			w := workBetween(events, c.Start, c.End)
			n, gms, queue, _ := w.gitCount()
			fmt.Fprintf(out, "| %s | %s | %d | %d | %d | %s | %s | %s | %s | %.2f | %.1f | %s | %s | %d | %d | %d | %d | %s | %s |\n",
				c.Name, c.Target, c.Concurrency, st.ok, st.failed, ms(st.p50), ms(st.p90), ms(st.max), ms(st.ttfb50), st.mib, st.posts, later(st), st.mix,
				w.probes, w.hydrations, w.generations, n, ms(gms), ms(queue))
		}
		out.WriteString("\n")
		if len(events) == 0 {
			continue
		}
		out.WriteString("Node detail: what reached the origin and what the node's Git did.\n\n")
		out.WriteString("| Case | End | c | Probe ms | Probe max | Probe KiB | Hydrated ms | Generated ms | Passed | Passed MiB | Reconciles | Maintenance | Warnings | Git commands |\n")
		out.WriteString("| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | --- | ---: | ---: | --- | --- | ---: | --- |\n")
		for _, c := range res.Cases {
			if c.Set != set || c.Samples == nil {
				continue
			}
			w := workBetween(events, c.Start, c.End)
			warnings := ""
			if len(w.warnings) > 0 {
				var parts []string
				for msg, n := range w.warnings {
					parts = append(parts, fmt.Sprintf("%s×%d", msg, n))
				}
				sort.Strings(parts)
				warnings = strings.Join(parts, ", ")
			}
			fmt.Fprintf(out, "| %s | %s | %d | %s | %s | %.0f | %s | %s | %s | %.1f | %d | %s | %s | %s |\n",
				c.Name, c.Target, c.Concurrency, ms(w.probeMs), ms(w.probeMax), w.probeKiB, ms(total(w.hydratedMs)), ms(total(w.generatedMs)),
				w.passedReasons(), w.passedKiB/1024, w.reconciles, ms(w.maintenanceMs), warnings, w.gitBreakdown())
		}
		out.WriteString("\n")
	}

	// Origin against node, for the cases measured on both.
	type pair struct {
		shape, name  string
		conc         int
		origin, node *caseResult
	}
	pairs := map[string]*pair{}
	var order []*pair
	for _, c := range res.Cases {
		if c.Samples == nil || c.Skipped != "" {
			continue
		}
		shape := shapeOf(c.Repo)
		k := fmt.Sprintf("%s/%s/%d", shape, c.Name, c.Concurrency)
		p := pairs[k]
		if p == nil {
			p = &pair{shape: shape, name: c.Name, conc: c.Concurrency}
			pairs[k] = p
			order = append(order, p)
		}
		if c.Target == "origin" {
			p.origin = c
		} else if c.Target == "node" {
			p.node = c
		}
	}
	sort.Slice(order, func(i, j int) bool {
		if order[i].shape != order[j].shape {
			return order[i].shape < order[j].shape
		}
		if order[i].name != order[j].name {
			return order[i].name < order[j].name
		}
		return order[i].conc < order[j].conc
	})
	out.WriteString("## Origin against node\n\nThe same case on both ends. Ratio is the node's median over the origin's; below 1 the node was faster.\n\n")
	out.WriteString("| Repository | Case | c | Origin p50 | Node p50 | Ratio | Origin TTFB | Node TTFB | Origin p90 | Node p90 |\n| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |\n")
	for _, p := range order {
		if p.origin == nil || p.node == nil {
			continue
		}
		o, n := summarize(p.origin.Samples), summarize(p.node.Samples)
		nodeP50, ratio := ms(n.p50), "—"
		switch {
		case n.ok == 0:
			nodeP50 = "failed"
		case o.p50 > 0:
			ratio = fmt.Sprintf("%.2f", n.p50/o.p50)
		}
		fmt.Fprintf(out, "| %s | %s | %d | %s | %s | %s | %s | %s | %s | %s |\n", p.shape, p.name, p.conc, ms(o.p50), nodeP50, ratio, ms(o.ttfb50), ms(n.ttfb50), ms(o.p90), ms(n.p90))
	}
	out.WriteString("\n")

	// Throughput: one repetition at a time, with the CPU each container spent.
	var accounted []*caseResult
	for _, c := range res.Cases {
		if _, ok := caseThroughput(c); ok {
			accounted = append(accounted, c)
		}
	}
	if len(accounted) > 0 {
		out.WriteString("## Throughput\n\nOne repetition at a time: what the clients received together and how long that took, then the CPU time each container spent per GiB of it. The figures are whole containers, the origin's upload-pack processes and the node's Git included; the node's is split into user code and kernel. Wall is the repetition's median. Node RSS is the node process's resident set when a repetition ended, at its largest.\n\n")
		out.WriteString("| Repository | Case | End | c | MiB | Wall | MiB/s | Node ms/GiB | user | kernel | Origin ms/GiB | Driver ms/GiB | Node RSS MiB |\n| --- | --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |\n")
		for _, c := range accounted {
			t, _ := caseThroughput(c)
			fmt.Fprintf(out, "| %s | %s | %s | %d | %.1f | %s | %.0f | %.0f | %.0f | %.0f | %.0f | %.0f | %.0f |\n",
				shapeOf(c.Repo), c.Name, c.Target, c.Concurrency, t.mib, ms(t.seconds*1000), t.mibs,
				t.nodePerGib, t.nodeUserPerGib, t.nodeSysPerGib, t.originPerGib, t.driverPerGib, t.nodeRSS)
		}
		out.WriteString("\n")
	}

	// Failures, with what Git said.
	var failures []string
	for _, c := range res.Cases {
		counts := map[string]int{}
		for _, one := range c.Samples {
			if one.Err != "" {
				counts[one.Err]++
			}
		}
		var messages []string
		for message := range counts {
			messages = append(messages, message)
		}
		sort.Strings(messages)
		for _, message := range messages {
			failures = append(failures, fmt.Sprintf("| %s | %s | %d | %d | %s |", c.Set+"/"+c.Name, c.Target, c.Concurrency, counts[message], message))
		}
	}
	out.WriteString("## Failures\n\n")
	if len(failures) == 0 {
		out.WriteString("None.\n")
	} else {
		out.WriteString("| Case | End | c | n | Git's last word |\n| --- | --- | ---: | ---: | --- |\n")
		for _, line := range failures {
			out.WriteString(line + "\n")
		}
	}
	out.WriteString("\n")

	// Long single-client series: maintenance spikes show as outliers here.
	for _, c := range res.Cases {
		if c.Samples == nil || c.Concurrency != 1 || len(c.Samples) < 10 {
			continue
		}
		fmt.Fprintf(out, "## Series: %s/%s on the %s\n\nMilliseconds per iteration.\n\n", c.Set, c.Name, c.Target)
		for start := 0; start < len(c.Samples); start += 20 {
			stop := min(start+20, len(c.Samples))
			var cells []string
			for _, one := range c.Samples[start:stop] {
				if one.Err != "" {
					cells = append(cells, "X")
				} else {
					cells = append(cells, fmt.Sprint(one.Ms))
				}
			}
			fmt.Fprintf(out, "%3d: %s\n", start, strings.Join(cells, " "))
		}
		out.WriteString("\n")
	}
}
