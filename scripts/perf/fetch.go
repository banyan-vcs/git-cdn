package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// fetchSpec is a case on clients that already have the repository. Every
// iteration advances the origin, the warm clients fetch, and then the
// measured clients fetch together.
type fetchSpec struct {
	set, name, question string
	target              target
	repo                string
	conc, reps          int
	warm                int      // clients that fetch first and are not measured
	cloneArgs           []string // how the clients were cloned
	setup               func(dir string) error
	prepare             func() (string, error)
	fetch               func(value string) []string
}

func (s *suite) fetchCase(f fetchSpec) {
	root := filepath.Join(s.work, "clients", f.set+"-"+f.name+"-"+f.target.name)
	if err := os.RemoveAll(root); err != nil {
		return
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return
	}
	skip := func(reason string) {
		s.res.Cases = append(s.res.Cases, &caseResult{Set: f.set, Name: f.name, Question: f.question, Target: f.target.name,
			Repo: f.repo, Concurrency: f.conc, Skipped: reason})
		fmt.Fprintf(os.Stderr, "%-34s %-6s skipped: %s\n", f.set+"/"+f.name, f.target.name, reason)
		os.RemoveAll(root)
	}
	count := f.conc + f.warm
	dirs := make([]string, count)
	for i := range dirs {
		dirs[i] = filepath.Join(root, strconv.Itoa(i))
		args := append([]string{"clone", "--quiet"}, append(append([]string{}, f.cloneArgs...), f.target.url(f.repo), dirs[i])...)
		if m, stderr, err := s.clients.run(root, args...); err != nil {
			skip("client clone: " + outcome(m, err, stderr).Err)
			return
		}
		if f.setup != nil {
			if err := f.setup(dirs[i]); err != nil {
				skip("client setup: " + err.Error())
				return
			}
		}
	}
	defer os.RemoveAll(root)
	s.runCase(caseSpec{
		set: f.set, name: f.name, question: f.question, target: f.target, repo: f.repo, conc: f.conc, reps: f.reps,
		before: func(int) (string, error) {
			value, err := f.prepare()
			if err != nil {
				return "", err
			}
			for w := f.conc; w < count; w++ {
				s.clients.run(dirs[w], f.fetch(value)...)
			}
			return value, nil
		},
		fn: func(i, _ int, _, _, value string) sample {
			m, stderr, err := s.clients.run(dirs[i], f.fetch(value)...)
			return outcome(m, err, stderr)
		},
	})
}

// The functions below advance an origin repository for the fetch cases.
// They work through the seed clone, so the origin receives what a push
// would deliver.

var updates int64

func (s *suite) push(sh shape, text, binary int) func() (string, error) {
	sd := s.seedFor(sh.name)
	return func() (string, error) {
		commit, err := sd.commit(fmt.Sprintf("perf update %d", updates+1), text, binary)
		if err != nil {
			return "", err
		}
		updates++
		return commit, sd.push("refs/heads/main:refs/heads/main")
	}
}

func (s *suite) pushMany(sh shape, commits, binary int) func() (string, error) {
	sd := s.seedFor(sh.name)
	return func() (string, error) {
		var commit string
		var err error
		for i := 0; i < commits; i++ {
			updates++
			commit, err = sd.commit(fmt.Sprintf("perf update %d", updates), 2, 0)
			if err != nil {
				return "", err
			}
		}
		updates++
		if _, err = sd.commit(fmt.Sprintf("perf update %d", updates), 2, binary); err != nil {
			return "", err
		}
		return commit, sd.push("refs/heads/main:refs/heads/main")
	}
}

// pushUnnamed pushes two commits and names the first: a commit no ref
// points at any more.
func (s *suite) pushUnnamed(sh shape) func() (string, error) {
	sd := s.seedFor(sh.name)
	return func() (string, error) {
		updates++
		first, err := sd.commit(fmt.Sprintf("perf update %d", updates), 2, 0)
		if err != nil {
			return "", err
		}
		updates++
		if _, err := sd.commit(fmt.Sprintf("perf update %d", updates), 2, 0); err != nil {
			return "", err
		}
		return first, sd.push("refs/heads/main:refs/heads/main")
	}
}

func (s *suite) forcePush(sh shape) func() (string, error) {
	sd := s.seedFor(sh.name)
	return func() (string, error) {
		base, err := sd.git("", "rev-parse", "HEAD~30")
		if err != nil {
			return "", err
		}
		if _, err := sd.git("", "update-ref", "refs/heads/main", strings.TrimSpace(base)); err != nil {
			return "", err
		}
		updates++
		commit, err := sd.commit(fmt.Sprintf("perf rewrite %d", updates), 3, 0)
		if err != nil {
			return "", err
		}
		return commit, sd.push("+refs/heads/main:refs/heads/main")
	}
}

// restoreMain puts the seed and the repository back on the history a force
// push rewrote, so the cases after it still fetch from the whole of it.
func (s *suite) restoreMain(sh shape, tip string) {
	if tip == "" {
		return
	}
	sd := s.seedFor(sh.name)
	if _, err := sd.git("", "update-ref", "refs/heads/main", tip); err != nil {
		fmt.Fprintf(os.Stderr, "restore %s: %v\n", sh.name, err)
		return
	}
	if err := sd.push("+refs/heads/main:refs/heads/main"); err != nil {
		fmt.Fprintf(os.Stderr, "restore %s: %v\n", sh.name, err)
	}
}

func (s *suite) pushBranches(sh shape, n int) func() (string, error) {
	sd := s.seedFor(sh.name)
	return func() (string, error) {
		var refs strings.Builder
		for i := 0; i < n; i++ {
			updates++
			commit, err := sd.commit(fmt.Sprintf("perf branch %d", updates), 1, 0)
			if err != nil {
				return "", err
			}
			fmt.Fprintf(&refs, "update refs/heads/bulk/%04d %s\n", i, commit)
		}
		if _, err := sd.git(refs.String(), "update-ref", "--stdin"); err != nil {
			return "", err
		}
		// Forced: on repositories an earlier run filled, the branches name
		// a chain of its own that this run's commits do not descend from.
		return "", sd.push("+refs/heads/bulk/*:refs/heads/bulk/*")
	}
}

var tags int

// pushTags pushes n tags. Every twentieth names a commit of its own on a
// side branch, so the fetch that follows has objects to get: a tag on a
// commit the client already has costs its ref advertisement and nothing
// else. The numbers and the side branch continue from what the origin
// holds, so the case also runs on repositories an earlier run filled.
func (s *suite) pushTags(sh shape, n int) func() (string, error) {
	sd := s.seedFor(sh.name)
	return func() (string, error) {
		out, err := sd.git("", "rev-list", "HEAD")
		if err != nil {
			return "", err
		}
		commits := strings.Fields(out)
		target := commits[0]
		// The seed's own branch after an earlier call of this run, else
		// what it cloned from the origin.
		for _, ref := range []string{"refs/heads/tagged", "refs/remotes/origin/tagged"} {
			if previous, err := sd.git("", "rev-parse", "--verify", "-q", ref); err == nil {
				target = strings.TrimSpace(previous)
				break
			}
		}
		out, err = sd.git("", "for-each-ref", "--format=%(refname:strip=2)", "refs/tags/perf-*")
		if err != nil {
			return "", err
		}
		for _, name := range strings.Fields(out) {
			var number int
			if _, err := fmt.Sscanf(name, "perf-%d", &number); err == nil && number > tags {
				tags = number
			}
		}
		var refs strings.Builder
		for i := 0; i < n; i++ {
			tags++
			if i%20 == 0 {
				updates++
				target, err = sd.commitOn(target, fmt.Sprintf("perf tagged %d", updates))
				if err != nil {
					return "", err
				}
			}
			fmt.Fprintf(&refs, "update refs/tags/perf-%06d %s\n", tags, target)
		}
		fmt.Fprintf(&refs, "update refs/heads/tagged %s\n", target)
		if _, err := sd.git(refs.String(), "update-ref", "--stdin"); err != nil {
			return "", err
		}
		return "", sd.push("refs/tags/perf-*:refs/tags/perf-*", "refs/heads/tagged:refs/heads/tagged")
	}
}

// commitOn builds a commit on parent with parent's tree, moving no branch.
func (s *seed) commitOn(parent, message string) (string, error) {
	tree, err := s.git("", "rev-parse", parent+"^{tree}")
	if err != nil {
		return "", err
	}
	commit, err := s.git("", "commit-tree", strings.TrimSpace(tree), "-p", parent, "-m", message)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(commit), nil
}

// localCommits gives a client commits of its own that the origin has never
// seen: Git sends them as haves before anything the node knows.
func localCommits(n int) func(string) error {
	return func(dir string) error {
		tree, err := gitRun(dir, "", "rev-parse", "HEAD^{tree}")
		if err != nil {
			return err
		}
		parent, err := gitRun(dir, "", "rev-parse", "HEAD")
		if err != nil {
			return err
		}
		for i := 0; i < n; i++ {
			commit, err := gitRun(dir, "", "commit-tree", strings.TrimSpace(tree), "-p", strings.TrimSpace(parent), "-m", fmt.Sprintf("local %d", i))
			if err != nil {
				return err
			}
			parent = commit
		}
		_, err = gitRun(dir, "", "update-ref", "HEAD", strings.TrimSpace(parent))
		return err
	}
}

// behind leaves a client behind what it was cloned from by as many of the
// n commits as the history has, keeping the first few.
func behind(n int) func(string) error {
	return func(dir string) error {
		out, err := gitRun(dir, "", "rev-list", "--count", "HEAD")
		if err != nil {
			return err
		}
		var total int
		if _, err := fmt.Sscan(strings.TrimSpace(out), &total); err != nil {
			return err
		}
		n = min(n, total-5)
		if n < 1 {
			return fmt.Errorf("the history has %d commits, too few to fall behind", total)
		}
		old, err := gitRun(dir, "", "rev-parse", fmt.Sprintf("HEAD~%d", n))
		if err != nil {
			return err
		}
		old = strings.TrimSpace(old)
		if _, err := gitRun(dir, "", "update-ref", "refs/remotes/origin/main", old); err != nil {
			return err
		}
		_, err = gitRun(dir, "", "reset", "--hard", "-q", old)
		return err
	}
}

func (s *suite) fetchArgs(args ...string) func(string) []string {
	return func(string) []string { return append([]string{"fetch", "--quiet", "origin"}, args...) }
}

// ---------------------------------------------------------------------------
// fetch

func (s *suite) setFetch(sh shape, refsOnly bool) {
	const set = "fetch"
	repo := sh.name + ".git"
	nothing := func() (string, error) { return "", nil }
	one := s.push(sh, 3, 0)
	shallow := []string{"--depth", "1"}
	for _, t := range s.both() {
		s.fetchCase(fetchSpec{set: set, name: "fetch-none", question: "git fetch with nothing new: the ref advertisement only",
			target: t, repo: repo, conc: 1, reps: s.o.repeats + 2, prepare: nothing, fetch: s.fetchArgs()})
		if refsOnly {
			s.fetchCase(fetchSpec{set: set, name: "fetch-branches", question: "git fetch after 100 branches were pushed",
				target: t, repo: repo, conc: 1, reps: 2, prepare: s.pushBranches(sh, 100), fetch: s.fetchArgs()})
			s.fetchCase(fetchSpec{set: set, name: "fetch-tags", question: "git fetch --tags after 200 tags were pushed",
				target: t, repo: repo, conc: 1, reps: 2, prepare: s.pushTags(sh, 200), fetch: s.fetchArgs("--tags")})
			s.fetchCase(fetchSpec{set: set, name: "fetch-1c", question: "git fetch after one commit was pushed: the node hydrates the new tip",
				target: t, repo: repo, conc: 1, reps: s.o.repeats + 2, prepare: one, fetch: s.fetchArgs()})
			s.fetchCase(fetchSpec{set: set, name: "fetch-1c-warm", question: "A second client fetches a commit that made the node hydrate already",
				target: t, repo: repo, warm: 1, conc: 1, reps: s.o.repeats, prepare: one, fetch: s.fetchArgs()})
			continue
		}
		for _, c := range s.sweep(sh) {
			s.fetchCase(fetchSpec{set: set, name: "fetch-none", question: "git fetch with nothing new: the ref advertisement only",
				target: t, repo: repo, conc: c, reps: 2, prepare: nothing, fetch: s.fetchArgs()})
		}
		s.fetchCase(fetchSpec{set: set, name: "fetch-1c", question: "git fetch after one commit was pushed: the node hydrates the new tip",
			target: t, repo: repo, conc: 1, reps: s.o.repeats + 2, prepare: one, fetch: s.fetchArgs()})
		s.fetchCase(fetchSpec{set: set, name: "fetch-1c-warm", question: "A second client fetches a commit that made the node hydrate already",
			target: t, repo: repo, warm: 1, conc: 1, reps: s.o.repeats, prepare: one, fetch: s.fetchArgs()})
		for _, c := range s.sweep(sh) {
			s.fetchCase(fetchSpec{set: set, name: "fetch-1c-par", question: "Clients fetch the same pushed commit together: one hydration serves them all",
				target: t, repo: repo, conc: c, reps: 2, prepare: one, fetch: s.fetchArgs()})
		}
		s.fetchCase(fetchSpec{set: set, name: "fetch-big", question: "git fetch after 100 commits and two replaced binary files were pushed",
			target: t, repo: repo, conc: 1, reps: 2, prepare: s.pushMany(sh, 100, 2), fetch: s.fetchArgs()})
		history := "" // main as it was before the force push rewrote it
		s.fetchCase(fetchSpec{set: set, name: "fetch-force", question: "git fetch after main was force-pushed to a rewritten history",
			target: t, repo: repo, conc: 1, reps: 2, prepare: func() (string, error) {
				if history == "" {
					tip, err := s.seedFor(sh.name).git("", "rev-parse", "refs/heads/main")
					if err != nil {
						return "", err
					}
					history = strings.TrimSpace(tip)
				}
				return s.forcePush(sh)()
			}, fetch: s.fetchArgs()})
		s.restoreMain(sh, history)
		s.fetchCase(fetchSpec{set: set, name: "fetch-unpushed", question: "git fetch from a client with 50 commits of its own, after one commit was pushed",
			target: t, repo: repo, setup: localCommits(50), conc: 1, reps: s.o.repeats, prepare: one, fetch: s.fetchArgs()})
		s.fetchCase(fetchSpec{set: set, name: "fetch-sha", question: "git fetch origin <commit> for a pushed commit that no ref names",
			target: t, repo: repo, conc: 1, reps: s.o.repeats, prepare: s.pushUnnamed(sh),
			fetch: func(value string) []string { return []string{"fetch", "--quiet", "origin", value} }})
		s.fetchCase(fetchSpec{set: set, name: "fetch-behind", question: "git fetch from a client 300 commits behind, after one commit was pushed",
			target: t, repo: repo, setup: behind(300), conc: 1, reps: s.o.repeats, prepare: one, fetch: s.fetchArgs()})
		s.fetchCase(fetchSpec{set: set, name: "fetch-depth1", question: "git fetch --depth 1 in a shallow clone after one commit was pushed, as CI does",
			target: t, repo: repo, cloneArgs: shallow, conc: 1, reps: s.o.repeats + 2, prepare: one, fetch: s.fetchArgs("--depth", "1")})
		for _, c := range s.sweep(sh) {
			s.fetchCase(fetchSpec{set: set, name: "fetch-depth1", question: "git fetch --depth 1 in a shallow clone after one commit was pushed, as CI does",
				target: t, repo: repo, cloneArgs: shallow, conc: c, reps: 2, prepare: one, fetch: s.fetchArgs("--depth", "1")})
		}
		s.fetchCase(fetchSpec{set: set, name: "fetch-deepen", question: "git fetch --deepen 10 in a shallow clone",
			target: t, repo: repo, cloneArgs: shallow, conc: 1, reps: 3, prepare: one, fetch: s.fetchArgs("--deepen", "10")})
		for _, c := range s.sweep(sh) {
			s.fetchCase(fetchSpec{set: set, name: "fetch-unshallow", question: "git fetch --unshallow: the whole history, from a shallow tip",
				target: t, repo: repo, cloneArgs: shallow, conc: c, reps: 1, prepare: nothing, fetch: s.fetchArgs("--unshallow")})
		}
		s.fetchCase(fetchSpec{set: set, name: "fetch-blobnone", question: "git fetch in a blob:none clone after one commit was pushed",
			target: t, repo: repo, cloneArgs: []string{"--filter=blob:none"}, conc: 1, reps: s.o.repeats, prepare: one, fetch: s.fetchArgs()})
		if sh.name == "large" {
			s.fetchCase(fetchSpec{set: set, name: "fetch-branches", question: "git fetch after 100 branches were pushed",
				target: t, repo: repo, conc: 1, reps: 2, prepare: s.pushBranches(sh, 100), fetch: s.fetchArgs()})
			s.fetchCase(fetchSpec{set: set, name: "fetch-tags", question: "git fetch --tags after 200 tags were pushed",
				target: t, repo: repo, conc: 1, reps: 2, prepare: s.pushTags(sh, 200), fetch: s.fetchArgs("--tags")})
		}
	}
}

// ---------------------------------------------------------------------------
// maint: pushes accumulate packs until the node repacks

func (s *suite) setMaint(sh shape) {
	s.fetchCase(fetchSpec{set: "maint", name: "maint-fetch", question: "Forty pushes, each followed by one fetch: packs accumulate until the node repacks",
		target: s.cdn, repo: sh.name + ".git", conc: 1, reps: 40, prepare: s.push(sh, 2, 0), fetch: s.fetchArgs()})
}

// ---------------------------------------------------------------------------
// mixed: a small repository's clones while the node is busy with a large one

func (s *suite) setMixed() {
	const set = "mixed"
	small, large := "small.git", "large.git"
	s.cloneCase(set, "small-idle", "Warm clones of a small repository while the node has nothing else to do", s.cdn, small, "", 16, 2)
	cold := "large-mixed-cold-0.git"
	if err := linkCopy(s.repo(large), s.repo(cold)); err != nil {
		return
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.clone(s.cdn, cold, s.work)
	}()
	time.Sleep(300 * time.Millisecond)
	s.cloneCase(set, "small-during-cold", "Warm clones of a small repository while a large repository is being hydrated", s.cdn, small, "", 16, 1)
	<-done
	os.RemoveAll(s.repo(cold))
	stop := make(chan struct{})
	var group sync.WaitGroup
	for i := 0; i < 4; i++ {
		group.Add(1)
		go func() {
			defer group.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				s.clone(s.cdn, large, s.work)
			}
		}()
	}
	time.Sleep(time.Second)
	s.cloneCase(set, "small-during-large", "Warm clones of a small repository while four large clones are streaming", s.cdn, small, "", 16, 1)
	close(stop)
	group.Wait()
}

// ---------------------------------------------------------------------------
// scale: many small repositories

func (s *suite) setScale() {
	const set, count = "scale", 100
	copies := make([]string, count)
	for i := range copies {
		copies[i] = fmt.Sprintf("small-scale-%03d.git", i)
		os.RemoveAll(s.repo(copies[i]))
		if err := linkCopy(s.repo("small.git"), s.repo(copies[i])); err != nil {
			return
		}
	}
	defer func() {
		for _, copy := range copies {
			os.RemoveAll(s.repo(copy))
		}
	}()
	for _, step := range []struct{ name, question string }{
		{"scale-cold", "A first clone of each of 100 small repositories, one after the other"},
		{"scale-warm", "The same hundred repositories cloned again"},
	} {
		s.runCase(caseSpec{set: set, name: step.name, question: step.question, target: s.cdn, conc: 1, reps: count,
			fn: func(_, iter int, dir, _, _ string) sample {
				m, stderr, err := s.clone(s.cdn, copies[iter], dir)
				return outcome(m, err, stderr)
			}})
	}
}
