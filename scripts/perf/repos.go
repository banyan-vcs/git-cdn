package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

// driverEnv is the environment of every Git command the driver runs outside
// a measured clone: no system or user configuration, so a repository does
// not depend on the image or on the host.
var driverEnv = []string{
	"PATH=" + os.Getenv("PATH"), "HOME=/root", "LANG=C.UTF-8", "TZ=UTC",
	"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0",
	"GIT_AUTHOR_NAME=perf", "GIT_AUTHOR_EMAIL=perf@example.test",
	"GIT_COMMITTER_NAME=perf", "GIT_COMMITTER_EMAIL=perf@example.test",
}

func gitRun(dir, stdin string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = driverEnv
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var out, problem bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &problem
	if err := cmd.Run(); err != nil {
		text := problem.String()
		if len(text) > 400 {
			text = text[len(text)-400:]
		}
		return out.String(), fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(text))
	}
	return out.String(), nil
}

// shape describes a synthetic repository. Text files change a few lines at a
// time, so their history compresses by deltas the way source code does;
// binary files are incompressible and are replaced whole. The refs beyond
// main are spread over the history.
type shape struct {
	name           string
	commits        int
	files          int
	binaries       int
	binaryKiB      int
	binaryVersions int
	branches       int
	tags           int
	// base names a repository whose history this one shares, with more
	// refs: a large repository is expensive to build and cheap to copy.
	base string
}

var shapes = []shape{
	{name: "small", commits: 30, files: 12, branches: 1, tags: 3},
	{name: "medium", commits: 2000, files: 400, binaries: 20, binaryKiB: 64, binaryVersions: 4, branches: 20, tags: 40},
	{name: "large", commits: 12000, files: 1500, binaries: 30, binaryKiB: 1536, binaryVersions: 4, branches: 60, tags: 120},
	{name: "wide", commits: 500, files: 30, branches: 2000, tags: 8000},
	{name: "bigwide", base: "large", branches: 400, tags: 1600},
	// huge is left out of the default set: it is for the upper end of the
	// packet budget, where a clone is one want per ref.
	{name: "huge", commits: 500, files: 30, branches: 12000, tags: 48000},
}

func shapeByName(name string) (shape, bool) {
	for _, s := range shapes {
		if s.name == name {
			return s, true
		}
	}
	return shape{}, false
}

type repoInfo struct {
	Name    string  `json:"name"`
	Commits int     `json:"commits"`
	Refs    int     `json:"refs"`
	PackMiB float64 `json:"pack_mib"`
	AdKiB   float64 `json:"ad_kib"`
}

var authors = []string{
	"Ada Lovelace <ada@example.test>", "Grace Hopper <grace@example.test>",
	"Alan Turing <alan@example.test>", "Margaret Hamilton <margaret@example.test>",
	"Edsger Dijkstra <edsger@example.test>", "Barbara Liskov <barbara@example.test>",
}

var words = strings.Fields(`alpha bravo charlie delta echo foxtrot golf hotel india juliet kilo lima mike
november oscar papa quebec romeo sierra tango uniform victor whiskey xray yankee zulu one two three four
five six seven eight nine ten red orange yellow green blue violet white black short long quick slow late
early strong weak loud quiet hard soft open close read write build test deploy merge commit push pull review
release sprint canvas harbor lantern meadow orbit pebble quill ripple summit timber velvet window anchor`)

// renderLine writes a line of about seventy characters determined by seed
// alone: the same seed is always the same line, so an unchanged line stays
// byte-identical between two versions of a file.
func renderLine(seed uint64, out *strings.Builder) {
	x := seed*0x9E3779B97F4A7C15 | 1
	for i := 0; i < 9; i++ {
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
		out.WriteString(words[x&63])
		out.WriteByte(' ')
	}
	out.WriteByte('\n')
}

// randomBytes fills data from a deterministic stream of incompressible
// bytes: the successive 64-bit words of a mixing generator.
func randomBytes(seed uint64, data []byte) {
	x := seed*0x9E3779B97F4A7C15 | 1
	for len(data) >= 8 {
		x += 0x9E3779B97F4A7C15
		y := (x ^ (x >> 30)) * 0xBF58476D1CE4E5B9
		y = (y ^ (y >> 27)) * 0x94D049BB133111EB
		binary.LittleEndian.PutUint64(data, y^(y>>31))
		data = data[8:]
	}
	for i := range data {
		x += 0x9E3779B97F4A7C15
		data[i] = byte(x >> (8 * (i & 7)))
	}
}

func binaryBlob(seed uint64, size int) []byte {
	data := make([]byte, size)
	randomBytes(seed, data)
	return data
}

// generateRepository builds dir as a bare repository of the shape. The same
// shape and seed always produce the same history.
func generateRepository(dir string, s shape, seed uint64) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if s.base == "" {
		if _, err := gitRun("", "", "init", "--bare", "--quiet", "--initial-branch=main", dir); err != nil {
			return err
		}
		if err := importHistory(dir, s, seed); err != nil {
			return err
		}
	} else if err := linkCopy(filepath.Join(filepath.Dir(dir), s.base+".git"), dir); err != nil {
		return err
	}
	list, err := gitRun("", "", "-C", dir, "rev-list", "refs/heads/main")
	if err != nil {
		return err
	}
	commits := strings.Fields(list)
	rng := rand.New(rand.NewPCG(seed, 11))
	var updates strings.Builder
	for b := 1; b < s.branches; b++ {
		fmt.Fprintf(&updates, "update refs/heads/topic-%04d %s\n", b, commits[rng.IntN(len(commits))])
	}
	for t := 0; t < s.tags; t++ {
		fmt.Fprintf(&updates, "update refs/tags/v%05d %s\n", t, commits[rng.IntN(len(commits))])
	}
	if updates.Len() > 0 {
		if _, err := gitRun("", updates.String(), "-C", dir, "update-ref", "--stdin"); err != nil {
			return err
		}
	}
	if s.base == "" {
		if _, err := gitRun("", "", "-C", dir, "repack", "-a", "-d", "-f", "-q", "--window=50", "--depth=50"); err != nil {
			return err
		}
	}
	// An origin of the kind a CDN sits in front of: clients may filter and
	// may ask for any commit by ID.
	for _, setting := range [][2]string{{"uploadpack.allowFilter", "true"}, {"uploadpack.allowAnySHA1InWant", "true"}} {
		if _, err := gitRun("", "", "-C", dir, "config", setting[0], setting[1]); err != nil {
			return err
		}
	}
	_, err = gitRun("", "", "-C", dir, "commit-graph", "write", "--reachable", "--no-progress")
	return err
}

// importHistory writes the history to git fast-import. Files are kept as
// lists of line seeds, so a commit changes a few lines without every
// version of every file being held in memory.
func importHistory(dir string, s shape, seed uint64) error {
	cmd := exec.Command("git", "-C", dir, "fast-import", "--quiet", "--done")
	cmd.Env = driverEnv
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	var problem bytes.Buffer
	cmd.Stdout, cmd.Stderr = &problem, &problem
	if err := cmd.Start(); err != nil {
		return err
	}
	writer := bufio.NewWriterSize(stdin, 1<<20)
	err = writeHistory(writer, s, seed)
	writer.Flush()
	stdin.Close()
	if waitErr := cmd.Wait(); err == nil {
		err = waitErr
	}
	if err != nil {
		text := problem.String()
		if len(text) > 400 {
			text = text[len(text)-400:]
		}
		return fmt.Errorf("fast-import: %w: %s", err, strings.TrimSpace(text))
	}
	return nil
}

func writeHistory(w *bufio.Writer, s shape, seed uint64) error {
	rng := rand.New(rand.NewPCG(seed, 1))
	type textFile struct {
		path  string
		lines []uint64
	}
	files := make([]textFile, 0, s.files)
	newText := func() textFile {
		lines := make([]uint64, 20+rng.IntN(40))
		for i := range lines {
			lines[i] = rng.Uint64()
		}
		return textFile{path: fmt.Sprintf("src/module%02d/file%04d.c", len(files)%40, len(files)), lines: lines}
	}
	initial := max(2, s.files/4)
	for len(files) < initial {
		files = append(files, newText())
	}
	grow := 0
	if s.files > initial {
		grow = s.commits / (s.files - initial)
	}
	const lineCap = 160
	type binary struct {
		path  string
		intro int
	}
	binaries := make([]binary, s.binaries)
	versions := make([]int, s.binaries)
	for j := range binaries {
		binaries[j] = binary{path: fmt.Sprintf("assets/blob%03d.bin", j), intro: 1 + j*3}
		versions[j] = -1
	}
	const blobMark = 1 << 20
	mark, blobs := 0, 0
	var content strings.Builder
	for c := 1; c <= s.commits; c++ {
		changed := make([]bool, len(files))
		if c == 1 {
			for i := range changed {
				changed[i] = true
			}
		} else {
			for k := 0; k < 2+rng.IntN(4); k++ {
				i := rng.IntN(len(files))
				changed[i] = true
				file := &files[i]
				if len(file.lines) < lineCap && rng.IntN(3) != 0 {
					for added := rng.IntN(3) + 1; added > 0; added-- {
						file.lines = append(file.lines, rng.Uint64())
					}
				} else {
					file.lines[rng.IntN(len(file.lines))] = rng.Uint64()
				}
			}
			if len(files) < s.files && grow > 0 && c%grow == 0 {
				files = append(files, newText())
				changed = append(changed, true)
			}
		}
		// Every blob is emitted before the commit that names it: a blob
		// command ends the commit section it would appear inside.
		var changes strings.Builder
		for i := range files {
			if !changed[i] {
				continue
			}
			content.Reset()
			for _, line := range files[i].lines {
				renderLine(line, &content)
			}
			blobs++
			writeBlob(w, blobMark+blobs, []byte(content.String()))
			fmt.Fprintf(&changes, "M 100644 :%d %s\n", blobMark+blobs, files[i].path)
		}
		for j := range binaries {
			if c < binaries[j].intro {
				continue
			}
			version := 0
			if c > binaries[j].intro {
				version = 1 + (c-binaries[j].intro)*(s.binaryVersions-1)/(s.commits-binaries[j].intro)
			}
			if version == versions[j] {
				continue
			}
			versions[j] = version
			blobs++
			writeBlob(w, blobMark+blobs, binaryBlob(seed^uint64(j)<<32^uint64(version), s.binaryKiB<<10))
			fmt.Fprintf(&changes, "M 100644 :%d %s\n", blobMark+blobs, binaries[j].path)
		}
		mark++
		fmt.Fprintf(w, "commit refs/heads/main\nmark :%d\n", mark)
		who := authors[c%len(authors)]
		stamp := 1704067200 + int64(c)*60
		fmt.Fprintf(w, "author %s %d +0000\ncommitter %s %d +0000\n", who, stamp, who, stamp)
		message := fmt.Sprintf("change %d\n", c)
		fmt.Fprintf(w, "data %d\n%s", len(message), message)
		if c > 1 {
			fmt.Fprintf(w, "from :%d\n", mark-1)
		}
		w.WriteString(changes.String())
		w.WriteString("\n")
	}
	_, err := w.WriteString("done\n")
	return err
}

// writeBlob emits a blob under its mark.
func writeBlob(w *bufio.Writer, mark int, data []byte) {
	fmt.Fprintf(w, "blob\nmark :%d\ndata %d\n", mark, len(data))
	w.Write(data)
	w.WriteString("\n")
}

// linkCopy makes target a second repository with the same content as
// source, sharing its object files: a repository the CDN has not seen
// costs no disk.
func linkCopy(source, target string) error {
	return filepath.WalkDir(source, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		relative, _ := filepath.Rel(source, path)
		to := filepath.Join(target, relative)
		switch {
		case d.IsDir():
			return os.MkdirAll(to, 0o755)
		case d.Type()&os.ModeSymlink != 0:
			link, err := os.Readlink(path)
			if err != nil {
				return err
			}
			return os.Symlink(link, to)
		case !d.Type().IsRegular():
			return nil
		}
		if err := os.Link(path, to); err != nil {
			return copyFile(path, to)
		}
		return nil
	})
}

func copyFile(source, target string) error {
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(target)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func describeRepository(dir string) (repoInfo, error) {
	var info repoInfo
	out, err := gitRun("", "", "-C", dir, "rev-list", "--count", "--all")
	if err != nil {
		return info, err
	}
	fmt.Sscan(strings.TrimSpace(out), &info.Commits)
	out, err = gitRun("", "", "-C", dir, "for-each-ref", "--format=%(refname)")
	if err != nil {
		return info, err
	}
	info.Refs = len(strings.Fields(out))
	packs, _ := filepath.Glob(filepath.Join(dir, "objects", "pack", "*.pack"))
	var bytes int64
	for _, pack := range packs {
		if stat, err := os.Stat(pack); err == nil {
			bytes += stat.Size()
		}
	}
	info.Name = strings.TrimSuffix(filepath.Base(dir), ".git")
	info.PackMiB = float64(bytes) / (1 << 20)
	return info, nil
}

// seed is a working clone of an origin repository, used to advance the
// origin's history for the fetch scenarios. Commits are built with
// plumbing, without a checkout.
type seed struct {
	dir   string
	bare  string
	text  []string
	blobs []string
}

func newSeed(work, bare string) (*seed, error) {
	dir := filepath.Join(work, "seeds", strings.TrimSuffix(filepath.Base(bare), ".git"))
	if err := os.RemoveAll(dir); err != nil {
		return nil, err
	}
	if _, err := gitRun("", "", "clone", "--quiet", "--no-checkout", bare, dir); err != nil {
		return nil, err
	}
	s := &seed{dir: dir, bare: bare}
	out, err := gitRun(dir, "", "ls-tree", "-r", "--name-only", "HEAD")
	if err != nil {
		return nil, err
	}
	for _, path := range strings.Fields(out) {
		if strings.HasSuffix(path, ".bin") {
			s.blobs = append(s.blobs, path)
		} else {
			s.text = append(s.text, path)
		}
	}
	sort.Strings(s.text)
	return s, nil
}

func (s *seed) git(stdin string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = s.dir
	cmd.Env = append(append([]string{}, driverEnv...), "GIT_INDEX_FILE="+filepath.Join(s.dir, "perf-index"))
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var out, problem bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &problem
	if err := cmd.Run(); err != nil {
		return out.String(), fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(problem.String()))
	}
	return out.String(), nil
}

// commit advances main by one commit carrying message. Text files gain a
// line; binary files are replaced.
func (s *seed) commit(message string, text, binary int) (string, error) {
	if _, err := s.git("", "read-tree", "HEAD"); err != nil {
		return "", err
	}
	var entries strings.Builder
	put := func(path, content string) error {
		blob, err := s.git(content, "hash-object", "-w", "--stdin")
		if err != nil {
			return err
		}
		fmt.Fprintf(&entries, "100644 %s\t%s\n", strings.TrimSpace(blob), path)
		return nil
	}
	for i := 0; i < text && i < len(s.text); i++ {
		path := s.text[(i*7919+len(s.text))%len(s.text)]
		old, err := s.git("", "cat-file", "blob", "HEAD:"+path)
		if err != nil {
			return "", err
		}
		if err := put(path, old+fmt.Sprintf("line added by perf at %d\n", i)); err != nil {
			return "", err
		}
	}
	for i := 0; i < binary && len(s.blobs) > 0; i++ {
		path := s.blobs[i%len(s.blobs)]
		if err := put(path, string(binaryBlob(rand.Uint64(), 256<<10))); err != nil {
			return "", err
		}
	}
	if _, err := s.git(entries.String(), "update-index", "--index-info"); err != nil {
		return "", err
	}
	tree, err := s.git("", "write-tree")
	if err != nil {
		return "", err
	}
	commit, err := s.git("", "commit-tree", strings.TrimSpace(tree), "-p", "HEAD", "-m", message)
	if err != nil {
		return "", err
	}
	commit = strings.TrimSpace(commit)
	if _, err := s.git("", "update-ref", "refs/heads/main", commit); err != nil {
		return "", err
	}
	return commit, nil
}

func (s *seed) push(spec ...string) error {
	_, err := gitRun(s.dir, "", append([]string{"push", "--quiet", s.bare}, spec...)...)
	return err
}
