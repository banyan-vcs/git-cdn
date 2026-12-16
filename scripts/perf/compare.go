package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"
)

// compareCommand puts two runs side by side: the same case on both ends,
// before and after a change to the node.
func compareCommand(args []string) error {
	fs := flag.NewFlagSet("compare", flag.ExitOnError)
	before := fs.String("before", "", "results.json of the run before the change")
	after := fs.String("after", "", "results.json of the run after it")
	outPath := fs.String("out", "", "Markdown file to write; standard output when empty")
	fs.Parse(args)
	if *before == "" || *after == "" {
		return fmt.Errorf("-before and -after are required")
	}
	var a, b results
	for _, pair := range []*results{&a, &b} {
		path := *before
		if pair == &b {
			path = *after
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(data, pair); err != nil {
			return err
		}
	}
	// A case's repetitions are recorded one after another, on a cold copy
	// of the repository each time, so they are gathered under the shape
	// of the repository: what stays the same between two runs.
	type key struct {
		shape, set, name, end string
		conc                  int
	}
	shapeOf := func(repo string) string {
		return strings.SplitN(strings.TrimSuffix(repo, ".git"), "-", 2)[0]
	}
	keyOf := func(c *caseResult) key {
		return key{shapeOf(c.Repo), c.Set, c.Name, c.Target, c.Concurrency}
	}
	gather := func(r *results) (map[key][]sample, []key) {
		g := map[key][]sample{}
		var order []key
		for _, c := range r.Cases {
			k := keyOf(c)
			if _, seen := g[k]; !seen {
				order = append(order, k)
			}
			g[k] = append(g[k], c.Samples...)
		}
		return g, order
	}
	earlier, _ := gather(&a)
	later, order := gather(&b)
	out := &strings.Builder{}
	fmt.Fprintf(out, "# git-cdn performance: before and after\n\nBefore: %s\n\nAfter: %s\n\n", *before, *after)
	fmt.Fprintf(out, "| Repository | Case | End | c | Before ok / fail | After ok / fail | p50 before | p50 after | p90 before | p90 after | TTFB before | TTFB after | MiB before | MiB after | Response before | Response after |\n")
	out.WriteString("| --- | --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | --- | --- |\n")
	// A case without a successful sample has no times to compare.
	at := func(value float64, ok int) string {
		if ok == 0 {
			return "—"
		}
		return ms(value)
	}
	for _, k := range order {
		old, ok := earlier[k]
		if !ok {
			continue
		}
		x, y := summarize(old), summarize(later[k])
		shape := k.shape
		if shape == "" {
			shape = "(several)"
		}
		fmt.Fprintf(out, "| %s | %s/%s | %s | %d | %d / %d | %d / %d | %s | %s | %s | %s | %s | %s | %.2f | %.2f | %s | %s |\n",
			shape, k.set, k.name, k.end, k.conc, x.ok, x.failed, y.ok, y.failed,
			at(x.p50, x.ok), at(y.p50, y.ok), at(x.p90, x.ok), at(y.p90, y.ok), at(x.ttfb50, x.ok), at(y.ttfb50, y.ok), x.mib, y.mib, x.mix, y.mix)
	}
	if *outPath == "" {
		_, err := fmt.Print(out.String())
		return err
	}
	return os.WriteFile(*outPath, []byte(out.String()), 0o644)
}
