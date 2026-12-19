package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"gitlab.com/banyan-vcs/git-cdn/internal/protocol"
)

// target is one end a client can address: the node, or the origin itself.
type target struct {
	name, base string
}

func (t target) url(repo string) string { return t.base + "/" + repo }

// sample is one measured client command.
type sample struct {
	Ms        int64          `json:"ms"`
	TTFB      int64          `json:"ttfb_ms"`
	Discovery int64          `json:"discovery_ms"`
	LsRefs    int            `json:"ls_refs"`
	Posts     int            `json:"posts"`
	PostMs    int64          `json:"post_ms"`
	Followups int            `json:"followups,omitempty"` // fetch rounds after the first
	FollowMiB float64        `json:"follow_mib,omitempty"`
	Bytes     int64          `json:"bytes"`
	ReqBytes  int64          `json:"req_bytes"`
	HTTP      int            `json:"http"`
	Cache     string         `json:"cache,omitempty"`
	Pack      string         `json:"pack,omitempty"`
	Err       string         `json:"err,omitempty"`
	Extra     map[string]any `json:"extra,omitempty"`
	// Timed marks a sample whose Ms is its own command's time, where the
	// case had setup work before it.
	Timed bool `json:"-"`
}

type caseResult struct {
	Set         string             `json:"set"`
	Name        string             `json:"name"`
	Question    string             `json:"question"`
	Target      string             `json:"target"`
	Repo        string             `json:"repo,omitempty"`
	Concurrency int                `json:"concurrency"`
	Start       time.Time          `json:"start"`
	End         time.Time          `json:"end"`
	Samples     []sample           `json:"samples"`
	Node        map[string]float64 `json:"node,omitempty"`
	Skipped     string             `json:"skipped,omitempty"`
	// Iters has one entry per repetition; Samples holds Conc entries for
	// each, in the same order.
	Iters []iteration `json:"iters,omitempty"`
}

type results struct {
	Profile string            `json:"profile"`
	Notes   map[string]string `json:"notes,omitempty"`
	Env     map[string]any    `json:"env"`
	Repos   []repoInfo        `json:"repos"`
	Cases   []*caseResult     `json:"cases"`
}

type options struct {
	sets              []string
	cases             []string
	shapes            []string
	concurrency       []int
	bigConcurrency    []int
	replayConcurrency []int
	repeats           int
}

func runCommand(args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	direct := fs.String("direct", "http://origin:80/git", "base URL of the origin as a client addresses it")
	cdn := fs.String("cdn", "http://node:8080", "base URL of the node")
	nodeStat := fs.String("node-stat", "http://node:8099/statz", "where the node's container reports its CPU and memory; empty does not ask")
	originStat := fs.String("origin-stat", "http://origin/statz", "the same for the origin's container")
	repos := fs.String("repos", "/srv/git", "repository root, shared with the origin")
	work := fs.String("work", "/work", "directory for client repositories and seeds")
	out := fs.String("out", "/out", "output directory")
	profile := fs.String("profile", "lan", "label recorded with the results")
	sets := fs.String("sets", "clone,stampede,shallow,partial,fetch,mixed,maint,scale", "scenario sets to run, comma-separated")
	shapesFlag := fs.String("shapes", "small,medium,large,wide,bigwide", "repository shapes to run them on")
	concurrency := fs.String("concurrency", "1,4,16", "client counts of the Git-client concurrency sweeps")
	bigConcurrency := fs.String("big-concurrency", "1,4", "the same for large repositories, where one clone is seconds of client CPU")
	replayConcurrency := fs.String("replay-concurrency", "16,64,256", "client counts of the sweeps that resend a recorded request instead of running Git")
	repeats := fs.Int("repeats", 3, "repetitions of each concurrency level")
	cases := fs.String("cases", "", "only the cases with these names, comma-separated; empty runs every case of the sets")
	reuse := fs.Bool("reuse", false, "keep repositories that already exist under -repos")
	notes := map[string]string{}
	fs.Func("note", "key=value, recorded with the results", func(note string) error {
		key, value, ok := strings.Cut(note, "=")
		if !ok {
			return fmt.Errorf("note %q is not key=value", note)
		}
		notes[key] = value
		return nil
	})
	fs.Parse(args)

	o := options{repeats: max(1, *repeats)}
	var err error
	for _, name := range strings.Split(*sets, ",") {
		if name = strings.TrimSpace(name); name != "" {
			o.sets = append(o.sets, name)
		}
	}
	for _, name := range strings.Split(*shapesFlag, ",") {
		if name = strings.TrimSpace(name); name != "" {
			if _, ok := shapeByName(name); !ok {
				return fmt.Errorf("unknown repository shape %q", name)
			}
			o.shapes = append(o.shapes, name)
		}
	}
	for _, name := range strings.Split(*cases, ",") {
		if name = strings.TrimSpace(name); name != "" {
			o.cases = append(o.cases, name)
		}
	}
	if o.concurrency, err = parseCounts(*concurrency); err != nil {
		return err
	}
	if o.bigConcurrency, err = parseCounts(*bigConcurrency); err != nil {
		return err
	}
	if o.replayConcurrency, err = parseCounts(*replayConcurrency); err != nil {
		return err
	}
	if err := os.MkdirAll(*work, 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(*out, 0o755); err != nil {
		return err
	}
	clients, err := newClients()
	if err != nil {
		return err
	}
	res := &results{Profile: *profile, Notes: notes, Env: map[string]any{
		"git":                gitVersion(),
		"cpus":               cpuQuota(),
		"sets":               o.sets,
		"shapes":             o.shapes,
		"concurrency":        o.concurrency,
		"big_concurrency":    o.bigConcurrency,
		"replay_concurrency": o.replayConcurrency,
		"repeats":            o.repeats,
	}}
	s := &suite{
		direct:   target{name: "origin", base: strings.TrimSuffix(*direct, "/")},
		cdn:      target{name: "node", base: strings.TrimSuffix(*cdn, "/")},
		repos:    *repos,
		work:     *work,
		clients:  clients,
		seeds:    map[string]*seed{},
		requests: map[string]*request{},
		metrics:  &metrics{url: strings.TrimSuffix(*cdn, "/") + "/metrics", client: &http.Client{Timeout: 30 * time.Second}},
		usage:    &containerUsage{node: *nodeStat, origin: *originStat, client: &http.Client{Timeout: 5 * time.Second}},
		res:      res,
		o:        o,
	}
	began := time.Now()
	if err := s.generate(*reuse); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "repositories ready in %s\n", time.Since(began).Round(time.Millisecond))
	s.run()
	data, err := json.MarshalIndent(res, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(*out, "results.json"), append(data, '\n'), 0o644); err != nil {
		return err
	}
	failed := 0
	for _, c := range res.Cases {
		for _, one := range c.Samples {
			if one.Err != "" {
				failed++
			}
		}
	}
	fmt.Fprintf(os.Stderr, "done: %d cases, %d failed commands; results in %s\n", len(res.Cases), failed, filepath.Join(*out, "results.json"))
	return nil
}

func gitVersion() string {
	out, err := exec.Command("git", "--version").Output()
	if err != nil {
		return err.Error()
	}
	return strings.TrimSpace(string(out))
}

func parseCounts(text string) ([]int, error) {
	var counts []int
	for _, field := range strings.Split(text, ",") {
		if field = strings.TrimSpace(field); field == "" {
			continue
		}
		n, err := strconv.Atoi(field)
		if err != nil || n < 1 {
			return nil, fmt.Errorf("invalid client count %q", field)
		}
		counts = append(counts, n)
	}
	sort.Ints(counts)
	return counts, nil
}

type suite struct {
	direct, cdn target
	repos, work string
	metrics     *metrics
	usage       *containerUsage
	res         *results
	clients     *clients
	seeds       map[string]*seed
	requests    map[string]*request
	o           options
}

func (s *suite) wants(set string) bool {
	for _, name := range s.o.sets {
		if name == set {
			return true
		}
	}
	return false
}

func (s *suite) has(shape string) bool {
	for _, name := range s.o.shapes {
		if name == shape {
			return true
		}
	}
	return false
}

// sweep is the client counts a shape's concurrency sweeps run at.
func (s *suite) sweep(sh shape) []int {
	if big(sh.name) {
		return s.o.bigConcurrency
	}
	return s.o.concurrency
}

// replaySweep is the same for the replay clients, which cost the client
// machine little more than the transfer: they scale to a clone storm.
func (s *suite) replaySweep(sh shape) []int {
	var counts []int
	for _, c := range s.o.replayConcurrency {
		if !big(sh.name) || c <= 64 {
			counts = append(counts, c)
		}
	}
	return counts
}

// big names the shapes whose clone is seconds of client CPU: a sweep of
// 64 of them measures the client, not the node.
func big(name string) bool {
	return name == "large" || name == "wide" || name == "bigwide" || name == "huge"
}

func (s *suite) both() []target { return []target{s.direct, s.cdn} }

// generate builds the repositories that are missing. A shape with a base
// needs the base built first.
func (s *suite) generate(reuse bool) error {
	var names []string
	for _, name := range s.o.shapes {
		if sh, _ := shapeByName(name); sh.base != "" {
			names = append(names, sh.base)
		}
		names = append(names, name)
	}
	seen := map[string]bool{}
	for _, name := range names {
		if seen[name] {
			continue
		}
		seen[name] = true
		sh, _ := shapeByName(name)
		if reuse {
			if _, err := os.Stat(filepath.Join(s.repo(name+".git"), "objects", "pack")); err == nil {
				continue
			}
		}
		began := time.Now()
		if err := os.RemoveAll(s.repo(name + ".git")); err != nil {
			return err
		}
		if err := generateRepository(s.repo(name+".git"), sh, 20260101); err != nil {
			return fmt.Errorf("generate %s: %w", name, err)
		}
		fmt.Fprintf(os.Stderr, "generated %s in %s\n", name, time.Since(began).Round(time.Millisecond))
	}
	for _, name := range s.o.shapes {
		info, err := describeRepository(s.repo(name + ".git"))
		if err != nil {
			return err
		}
		info.AdKiB = float64(s.advertisementBytes(name)) / 1024
		s.res.Repos = append(s.res.Repos, info)
	}
	return nil
}

// advertisementBytes is the size of the v2 ref advertisement the origin
// sends for the repository: what the client's ls-refs carries and the
// node's probe downloads.
func (s *suite) advertisementBytes(name string) int64 {
	request, err := http.NewRequest(http.MethodPost, s.direct.url(name+".git")+"/git-upload-pack", bytes.NewReader(protocol.LSRefsRequest()))
	if err != nil {
		return 0
	}
	request.Header.Set("Git-Protocol", "version=2")
	request.Header.Set("Content-Type", "application/x-git-upload-pack-request")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return 0
	}
	defer response.Body.Close()
	data, _ := io.ReadAll(response.Body)
	return int64(len(data))
}

// cpuQuota is the CPU the driver container may use, from its cgroup; zero
// when the container is unlimited.
func cpuQuota() float64 {
	data, err := os.ReadFile("/sys/fs/cgroup/cpu.max")
	if err != nil {
		return 0
	}
	fields := strings.Fields(string(data))
	if len(fields) != 2 || fields[0] == "max" {
		return 0
	}
	quota, err := strconv.ParseFloat(fields[0], 64)
	period, err2 := strconv.ParseFloat(fields[1], 64)
	if err != nil || err2 != nil || period == 0 {
		return 0
	}
	return quota / period
}

func (s *suite) repo(name string) string { return filepath.Join(s.repos, name) }

func (s *suite) seedFor(name string) *seed {
	if s.seeds[name] == nil {
		// An error here surfaces in the first push of the cases using it.
		s.seeds[name], _ = newSeed(s.work, s.repo(name+".git"))
	}
	return s.seeds[name]
}

func (s *suite) run() {
	for _, name := range s.o.shapes {
		sh, _ := shapeByName(name)
		// The shapes that exist for their ref count take the fetch cases
		// that are about refs, and the everyday one.
		refsOnly := sh.name == "wide" || sh.name == "bigwide" || sh.name == "huge"
		if s.wants("clone") {
			s.setClone(sh)
		}
		if s.wants("stampede") && !refsOnly {
			s.setStampede(sh)
		}
		if s.wants("shallow") && !refsOnly {
			s.setShallow(sh)
		}
		if s.wants("partial") && !refsOnly {
			s.setPartial(sh)
		}
		if s.wants("fetch") {
			s.setFetch(sh, refsOnly)
		}
		if s.wants("maint") && (sh.name == "large" || sh.name == "bigwide") {
			s.setMaint(sh)
		}
	}
	if s.wants("mixed") && s.has("small") && s.has("large") {
		s.setMixed()
	}
	if s.wants("scale") && s.has("small") {
		s.setScale()
	}
}

// caseSpec is one measured case: conc clients per iteration, each running
// fn in a fresh directory, all started together. before advances the world
// the clients then see — it pushes to the origin — and hands fn a value.
type caseSpec struct {
	set, name, question string
	target              target
	repo                string // one repository for every client
	cold                string // shape whose fresh copy every iteration gets
	conc, reps          int
	before              func(iter int) (string, error)
	fn                  func(i, iter int, dir, repo, value string) sample
}

func (s *suite) runCase(c caseSpec) {
	if selected := s.o.cases; len(selected) > 0 && !slices.Contains(selected, c.name) {
		return
	}
	result := &caseResult{Set: c.set, Name: c.name, Question: c.question, Target: c.target.name, Concurrency: c.conc}
	defer func() { s.res.Cases = append(s.res.Cases, result) }()
	before := s.metrics.snapshot()
	for iter := 0; iter < c.reps; iter++ {
		repo := c.repo
		if c.cold != "" {
			// The node's cache identity is the repository's path, so a
			// copy is new for each concurrency level and repetition.
			repo = fmt.Sprintf("%s-%s-c%d-%d.git", c.cold, c.name, c.conc, iter)
			os.RemoveAll(s.repo(repo))
			if err := linkCopy(s.repo(c.cold+".git"), s.repo(repo)); err != nil {
				result.Skipped = "cold copy: " + err.Error()
				return
			}
		}
		result.Repo = repo
		value, err := "", error(nil)
		if c.before != nil {
			value, err = c.before(iter)
		}
		samples := make([]sample, c.conc)
		start := make(chan struct{})
		var group sync.WaitGroup
		for i := range c.conc {
			group.Add(1)
			go func() {
				defer group.Done()
				defer func() {
					if recovered := recover(); recovered != nil {
						samples[i] = sample{Err: fmt.Sprint(recovered)}
					}
				}()
				dir := filepath.Join(s.work, "ops", strconv.FormatUint(opCounter.Add(1), 10))
				os.MkdirAll(dir, 0o755)
				defer os.RemoveAll(dir)
				<-start
				if err != nil {
					samples[i] = sample{Err: "prepare: " + err.Error()}
					return
				}
				at := time.Now()
				one := c.fn(i, iter, dir, repo, value)
				if !one.Timed {
					one.Ms = time.Since(at).Milliseconds()
				}
				samples[i] = one
			}()
		}
		// Every client is at the barrier before any is released.
		time.Sleep(300 * time.Millisecond)
		spent := s.usage.take()
		result.Start = time.Now()
		close(start)
		group.Wait()
		result.End = time.Now()
		after := s.usage.take()
		used := between(spent, after)
		result.Iters = append(result.Iters, iteration{Start: result.Start, End: result.End,
			NodeMS: used.node.total / 1000, OriginMS: used.origin.total / 1000, DriverMS: used.driver.total / 1000,
			NodeUserMS: used.node.user / 1000, NodeSysMS: used.node.system / 1000, NodeThrottledMS: used.node.throttled / 1000,
			NodeRSSKB: after.node.RSSBytes / 1024})
		result.Samples = append(result.Samples, samples...)
		if c.cold != "" {
			os.RemoveAll(s.repo(repo))
		}
	}
	result.Node = counterDelta(before, s.metrics.snapshot())
	if result.Skipped != "" {
		fmt.Fprintf(os.Stderr, "%-34s %-6s skipped: %s\n", c.set+"/"+c.name, c.target.name, result.Skipped)
		return
	}
	st := summarize(result.Samples)
	fmt.Fprintf(os.Stderr, "%-34s %-6s c=%-2d ok=%-3d fail=%-2d p50=%-7v p90=%-7v max=%-7v ttfb=%-6v %s\n",
		c.set+"/"+c.name, c.target.name, c.conc, st.ok, st.failed, ms(st.p50), ms(st.p90), ms(st.max), ms(st.ttfb50), st.mix)
}

// outcome turns a command's result into a sample. A failed command keeps
// the end of its stderr: Git's own account of what went wrong, where the
// last line names the command that died and the ones before it say why.
func outcome(m measurement, err error, stderr string) sample {
	text := ""
	if err != nil {
		text = err.Error()
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			lines := strings.Split(strings.TrimSpace(stderr), "\n")
			var kept []string
			for i := len(lines) - 1; i >= 0 && len(kept) < 3; i-- {
				if line := strings.TrimSpace(lines[i]); line != "" {
					kept = append(kept, line)
				}
			}
			for i, j := 0, len(kept)-1; i < j; i, j = i+1, j-1 {
				kept[i], kept[j] = kept[j], kept[i]
			}
			if joined := strings.Join(kept, " | "); joined != "" {
				if len(joined) > 240 {
					joined = "…" + joined[len(joined)-239:]
				}
				text = joined
			}
		}
	}
	one := sample{Ms: m.ms, TTFB: m.ttfb, Discovery: m.discovery, LsRefs: m.lsRefs, Posts: m.posts, PostMs: m.postMs,
		Followups: m.followups, FollowMiB: float64(m.followBytes) / (1 << 20), Bytes: m.bytes,
		ReqBytes: m.requestBytes, HTTP: m.status, Cache: m.cache, Pack: m.pack, Err: text, Timed: true}
	if m.probes > 0 {
		one.Extra = map[string]any{"probes": m.probes}
	}
	return one
}

func (s *suite) clone(t target, repo, dir string, args ...string) (measurement, string, error) {
	return s.clients.run(dir, append([]string{"clone", "--quiet"}, append(append([]string{}, args...), t.url(repo), "clone")...)...)
}

func (s *suite) cloneCase(set, name, question string, t target, repo, cold string, conc, reps int, args ...string) {
	s.runCase(caseSpec{set: set, name: name, question: question, target: t, repo: repo, cold: cold, conc: conc, reps: reps,
		fn: func(_, _ int, dir, repo, _ string) sample {
			m, stderr, err := s.clone(t, repo, dir, args...)
			return outcome(m, err, stderr)
		}})
}

// request is the upload-pack request a real Git client sends for the
// clone, taken once by running that clone.
func (s *suite) request(t target, repo string, args ...string) (*request, error) {
	key := t.name + "|" + repo + "|" + strings.Join(args, " ")
	if r, ok := s.requests[key]; ok {
		return r, nil
	}
	dir := filepath.Join(s.work, "capture")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	defer os.RemoveAll(filepath.Join(dir, "clone"))
	_, trace, stderr, err := s.clients.runRecorded(dir, fmt.Sprintf("capture-%d", opCounter.Add(1)), true,
		append([]string{"clone", "--quiet", "--no-checkout"}, append(append([]string{}, args...), t.url(repo), "clone")...)...)
	if err != nil {
		return nil, fmt.Errorf("%s: %s", err, stderr)
	}
	r := trace.uploadPack()
	if r == nil {
		return nil, fmt.Errorf("no upload-pack request was captured")
	}
	s.requests[key] = &request{body: string(r.body), encoding: r.encoding}
	return s.requests[key], nil
}

// replayCase resends a recorded clone with clients that only transfer. A
// cold case records against the repository's original and replays against
// each iteration's copy: hard links make them the same repository.
func (s *suite) replayCase(set, name, question string, t target, repo, cold string, conc, reps int, args ...string) {
	recorded := repo
	if cold != "" {
		recorded = cold + ".git"
	}
	r, err := s.request(t, recorded, args...)
	if err != nil {
		s.res.Cases = append(s.res.Cases, &caseResult{Set: set, Name: name, Question: question, Target: t.name, Repo: recorded, Concurrency: conc, Skipped: "capture: " + err.Error()})
		fmt.Fprintf(os.Stderr, "%-34s %-6s skipped: capture: %s\n", set+"/"+name, t.name, err)
		return
	}
	s.runCase(caseSpec{set: set, name: name, question: question, target: t, repo: repo, cold: cold, conc: conc, reps: reps,
		fn: func(_, _ int, _, repo, _ string) sample {
			m, err := s.clients.replay(t.url(repo), r)
			return outcome(m, err, "")
		}})
}

// ---------------------------------------------------------------------------
// clone

func (s *suite) setClone(sh shape) {
	const set = "clone"
	repo := sh.name + ".git"
	s.runCase(caseSpec{set: set, name: "client-floor", question: "git clone of the repository's own file path: what the client costs with no network at all",
		target: target{name: "local"}, repo: repo, conc: 1, reps: s.o.repeats + 2, fn: func(_, _ int, dir, repo, _ string) sample {
			m, stderr, err := s.clients.run(dir, "clone", "--quiet", s.repo(repo), "clone")
			return outcome(m, err, stderr)
		}})
	// The first clone is measured on the repository itself: it leaves that
	// repository warm for the cases after it.
	s.cloneCase(set, "clone-cold", "First clone of a repository: the node hydrates it and generates the response", s.cdn, repo, "", 1, 1)
	s.cloneCase(set, "clone-warm", "Clone served from the stored response pack", s.cdn, repo, "", 1, s.o.repeats+2)
	for _, c := range s.sweep(sh) {
		s.cloneCase(set, "clone-warm", "Clone served from the stored response pack", s.cdn, repo, "", c, s.o.repeats)
	}
	for _, c := range s.replaySweep(sh) {
		s.replayCase(set, "clone-warm-replay", "The same clone sent by clients that only transfer it", s.cdn, repo, "", c, s.o.repeats)
	}
	s.cloneCase(set, "clone-direct", "Clone from the origin itself", s.direct, repo, "", 1, s.o.repeats+2)
	for _, c := range s.sweep(sh) {
		s.cloneCase(set, "clone-direct", "Clone from the origin itself", s.direct, repo, "", c, s.o.repeats)
	}
	for _, c := range s.replaySweep(sh) {
		s.replayCase(set, "clone-warm-replay", "The same clone sent by clients that only transfer it", s.direct, repo, "", c, s.o.repeats)
	}
}

// ---------------------------------------------------------------------------
// stampede

func (s *suite) setStampede(sh shape) {
	const set = "stampede"
	for _, c := range []int{8, 16} {
		s.cloneCase(set, "stampede-cold", "Clones of a repository the node has never seen, all started together", s.cdn, "", sh.name, c, 1)
	}
	for _, c := range s.replaySweep(sh) {
		s.replayCase(set, "stampede-cold-replay", "First clones of a repository the node has never seen, sent together by clients that only transfer", s.cdn, "", sh.name, c, 1)
	}
	const repositories = 16
	copies := make([]string, repositories)
	for i := range copies {
		copies[i] = fmt.Sprintf("%s-repos-%d.git", sh.name, i)
		if err := linkCopy(s.repo(sh.name+".git"), s.repo(copies[i])); err != nil {
			return
		}
	}
	defer func() {
		for _, copy := range copies {
			os.RemoveAll(s.repo(copy))
		}
	}()
	s.runCase(caseSpec{set: set, name: "stampede-repos", question: "One first clone of each of 16 repositories the node has never seen, all started together",
		target: s.cdn, conc: repositories, reps: 1, fn: func(i, _ int, dir, _, _ string) sample {
			m, stderr, err := s.clone(s.cdn, copies[i], dir)
			return outcome(m, err, stderr)
		}})
}

// ---------------------------------------------------------------------------
// shallow

func (s *suite) setShallow(sh shape) {
	const set = "shallow"
	repo := sh.name + ".git"
	depth := []string{"--depth", "1"}
	s.cloneCase(set, "depth1-cold", "git clone --depth 1 of a repository the node has never seen", s.cdn, "", sh.name, 1, 1, depth...)
	s.cloneCase(set, "depth1-warm", "git clone --depth 1 from the stored response pack", s.cdn, repo, "", 1, s.o.repeats+2, depth...)
	for _, c := range s.sweep(sh) {
		s.cloneCase(set, "depth1-warm", "git clone --depth 1 from the stored response pack", s.cdn, repo, "", c, s.o.repeats, depth...)
	}
	s.cloneCase(set, "depth1-direct", "git clone --depth 1 from the origin itself", s.direct, repo, "", 1, s.o.repeats+2, depth...)
	for _, c := range s.sweep(sh) {
		s.cloneCase(set, "depth1-direct", "git clone --depth 1 from the origin itself", s.direct, repo, "", c, s.o.repeats, depth...)
	}
	for _, t := range s.both() {
		for _, c := range s.replaySweep(sh) {
			s.replayCase(set, "depth1-warm-replay", "The same depth 1 clone sent by clients that only transfer it", t, repo, "", c, s.o.repeats, depth...)
		}
	}
	if !big(sh.name) {
		s.cloneCase(set, "depth50-warm", "git clone --depth 50", s.cdn, repo, "", 1, s.o.repeats, "--depth", "50")
	}
}

// ---------------------------------------------------------------------------
// partial

func (s *suite) setPartial(sh shape) {
	const set = "partial"
	repo := sh.name + ".git"
	none := []string{"--filter=blob:none"}
	s.cloneCase(set, "blobnone-cold", "git clone --filter=blob:none of a repository the node has never seen", s.cdn, "", sh.name, 1, 1, none...)
	s.cloneCase(set, "blobnone-warm", "git clone --filter=blob:none from the stored response pack", s.cdn, repo, "", 1, s.o.repeats+2, none...)
	for _, c := range s.sweep(sh) {
		s.cloneCase(set, "blobnone-warm", "git clone --filter=blob:none from the stored response pack", s.cdn, repo, "", c, s.o.repeats, none...)
	}
	s.cloneCase(set, "blobnone-direct", "git clone --filter=blob:none from the origin itself", s.direct, repo, "", 1, s.o.repeats+2, none...)
	for _, c := range s.sweep(sh) {
		s.cloneCase(set, "blobnone-direct", "git clone --filter=blob:none from the origin itself", s.direct, repo, "", c, s.o.repeats, none...)
	}
	for _, t := range s.both() {
		for _, c := range s.replaySweep(sh) {
			s.replayCase(set, "blobnone-warm-replay", "The same blob:none clone sent by clients that only transfer it", t, repo, "", c, s.o.repeats, none...)
		}
	}
	s.cloneCase(set, "bloblimit-warm", "git clone --filter=blob:limit=10k", s.cdn, repo, "", 1, s.o.repeats, "--filter=blob:limit=10k")
	s.cloneCase(set, "tree0-warm", "git clone --filter=tree:0", s.cdn, repo, "", 1, s.o.repeats, "--filter=tree:0")

	// Lazy reads: the clone is setup, the read is the measurement. What a
	// lazy fetch asks for is not a ref, so the node cannot authorize it
	// locally and passes it to the origin.
	const blobs = 20
	for _, t := range s.both() {
		s.runCase(caseSpec{set: set, name: "blobnone-checkout", question: "git checkout of a blob:none clone: one lazy fetch for every blob of the tree",
			target: t, repo: repo, conc: 1, reps: s.o.repeats, fn: func(_, _ int, dir, repo, _ string) sample {
				clone, setup := s.lazyClone(t, repo, dir)
				m, stderr, err := s.clients.run(clone, "checkout", "-f", "main")
				one := outcome(m, err, stderr)
				one.Extra = map[string]any{"setup_ms": setup}
				return one
			}})
		s.runCase(caseSpec{set: set, name: "blobnone-lazy20", question: "Blobs of a blob:none clone read one at a time: each is a fetch of its own; the figures are per blob",
			target: t, repo: repo, conc: 1, reps: s.o.repeats, fn: func(_, _ int, dir, repo, _ string) sample {
				clone, setup := s.lazyClone(t, repo, dir)
				out, err := gitRun(clone, "", "ls-tree", "-r", "HEAD")
				if err != nil {
					return sample{Err: err.Error(), Timed: true}
				}
				var oids []string
				for _, line := range strings.Split(out, "\n") {
					fields := strings.Fields(line)
					if len(fields) >= 3 && strings.HasPrefix(fields[1], "blob") {
						if oids = append(oids, fields[2]); len(oids) == blobs {
							break
						}
					}
				}
				total, failure := measurement{}, ""
				for _, oid := range oids {
					m, stderr, err := s.clients.run(clone, "cat-file", "blob", oid)
					total.posts += m.posts
					total.discovery += m.discovery
					total.bytes += m.bytes
					total.requestBytes += m.requestBytes
					total.postMs += m.postMs
					total.ttfb += m.ttfb
					total.ms += m.ms
					total.status, total.cache, total.pack = m.status, m.cache, m.pack
					if err != nil && failure == "" {
						failure = strings.TrimSpace(stderr)
					}
				}
				n := int64(max(len(oids), 1))
				total.posts /= int(n)
				total.discovery /= n
				total.bytes /= n
				total.requestBytes /= n
				total.postMs /= n
				total.ttfb /= n
				total.ms /= n
				one := outcome(total, nil, "")
				one.Err = failure
				one.Extra = map[string]any{"setup_ms": setup, "blobs": len(oids)}
				return one
			}})
	}
}

// lazyClone makes a blob:none clone without a checkout, for a lazy read.
func (s *suite) lazyClone(t target, repo, dir string) (clone string, setupMs int64) {
	clone = filepath.Join(dir, "clone")
	m, _, _ := s.clients.run(dir, "clone", "--quiet", "--no-checkout", "--filter=blob:none", t.url(repo), clone)
	return clone, m.ms
}
