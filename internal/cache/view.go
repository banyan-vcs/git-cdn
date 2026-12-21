package cache

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"gitlab.com/banyan-vcs/git-cdn/internal/nativegit"
	"gitlab.com/banyan-vcs/git-cdn/internal/protocol"
)

// AncestorsAll reports whether every candidate commit is an ancestor of
// (or equal to) at least one root.
func (l *Lease) AncestorsAll(ctx context.Context, candidates, roots []string) bool {
	within, err := l.AncestorsWithin(ctx, candidates, roots)
	return err == nil && len(within) == len(uniqueOIDs(candidates))
}

// AncestorsWithin returns the candidates that are existing commits and
// ancestors of (or equal to) at least one root; the others are absent from
// the result. Two git processes decide any number of candidates: a cat-file
// --batch-check gate keeps the commit-only rule (rev-list would silently
// ignore non-commit revisions), then one rev-list takes the commits as
// positive stdin revisions and the roots as negated ones and prints exactly
// the commits that escape the roots' histories. Callers that only need a
// yes/no use AncestorsAll; callers that can drop the uncovered candidates —
// client haves naming unpushed work, tags outside the fetched history —
// use this to keep the rest on the local path.
func (l *Lease) AncestorsWithin(ctx context.Context, candidates, roots []string) (map[string]bool, error) {
	ctx = l.scope(ctx)
	candidates = uniqueOIDs(candidates)
	if len(candidates) == 0 {
		return nil, nil
	}
	if len(roots) == 0 {
		return nil, nil
	}
	output, err := l.store.Git.Output(ctx, l.Dir, strings.Join(candidates, "\n")+"\n", "cat-file", "--batch-check=%(objectname) %(objecttype)")
	if err != nil {
		return nil, err
	}
	var commits []string
	for _, line := range strings.Split(strings.TrimSpace(string(output)), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return nil, fmt.Errorf("invalid cached object response")
		}
		// Missing or non-commit candidates are never covered.
		if fields[1] == "commit" {
			commits = append(commits, fields[0])
		}
	}
	outside, err := l.commitsOutside(ctx, commits, roots)
	if err != nil {
		return nil, err
	}
	within := make(map[string]bool, len(commits))
	for _, commit := range commits {
		if !outside[commit] {
			within[commit] = true
		}
	}
	return within, nil
}

// commitsOutside returns the commits whose history is not contained in the
// union of the root histories. One rev-list answers for the whole batch; a
// batch whose escaping history overflows the metadata output limit is
// bisected until each part either fits or is a single commit — which is
// outside by construction, because a covered commit prints nothing.
func (l *Lease) commitsOutside(ctx context.Context, commits, roots []string) (map[string]bool, error) {
	ctx = l.scope(ctx)
	if len(commits) == 0 {
		return nil, nil
	}
	var in strings.Builder
	for _, commit := range commits {
		in.WriteString(commit)
		in.WriteString("\n")
	}
	for _, root := range roots {
		in.WriteString("^")
		in.WriteString(root)
		in.WriteString("\n")
	}
	output, err := l.store.Git.Output(ctx, l.Dir, in.String(), "rev-list", "--stdin")
	if err == nil {
		outside := make(map[string]bool)
		for _, line := range strings.Fields(string(output)) {
			outside[line] = true
		}
		return outside, nil
	}
	if !errors.Is(err, nativegit.ErrOutputLimit) {
		return nil, err
	}
	if len(commits) == 1 {
		return map[string]bool{commits[0]: true}, nil
	}
	middle := len(commits) / 2
	left, err := l.commitsOutside(ctx, commits[:middle], roots)
	if err != nil {
		return nil, err
	}
	right, err := l.commitsOutside(ctx, commits[middle:], roots)
	if err != nil {
		return nil, err
	}
	for commit := range right {
		left[commit] = true
	}
	return left, nil
}

// TagChains reports which of the tags the scope can hand to upload-pack
// whole: the tag object is present and peels to the commit the snapshot
// names. A target under the fetched history needs nothing more — its
// closure is that history's — so the chain of tag objects is all that is
// asked about, and one batched query answers for every tag.
func (l *Lease) TagChains(ctx context.Context, tags []protocol.Ref) (map[string]bool, error) {
	if len(tags) == 0 {
		return nil, nil
	}
	ctx = l.scope(ctx)
	var in strings.Builder
	for _, ref := range tags {
		in.WriteString(ref.OID)
		in.WriteString("\n")
		in.WriteString(ref.OID)
		in.WriteString("^{}\n")
	}
	output, err := l.store.Git.Output(ctx, l.Dir, in.String(), "cat-file", "--batch-check=%(objectname) %(objecttype)")
	if err != nil {
		return nil, err
	}
	lines := strings.Split(strings.TrimSpace(string(output)), "\n")
	if len(lines) != 2*len(tags) {
		return nil, fmt.Errorf("invalid cached object response")
	}
	served := make(map[string]bool, len(tags))
	for i, ref := range tags {
		object := strings.Fields(lines[2*i])
		peeled := strings.Fields(lines[2*i+1])
		if len(object) != 2 || len(peeled) != 2 {
			return nil, fmt.Errorf("invalid cached object response")
		}
		target := ref.OID
		if ref.Peeled != "" {
			target = ref.Peeled
		}
		if object[0] == ref.OID && peeled[0] == target && peeled[1] == "commit" {
			served[ref.OID] = true
		}
	}
	return served, nil
}

func uniqueOIDs(values []string) []string {
	if len(values) < 2 {
		return values
	}
	seen := make(map[string]bool, len(values))
	unique := values[:0]
	for _, value := range values {
		if !seen[value] {
			seen[value] = true
			unique = append(unique, value)
		}
	}
	return unique
}

// View writes the request's ref view: a bare files-format repository whose
// one packed-refs file names the refs the roots authorize, over the scope's
// objects through alternates. It is written without Git. upload-pack is the
// only command that reads it, and a Git process costs a slot that hydration
// fetches hold for seconds.
func (l *Lease) View(_ context.Context, snapshot protocol.Snapshot, roots []string) (string, error) {
	view, err := os.MkdirTemp(l.store.Tmp, "view-")
	if err != nil {
		return "", err
	}
	if err := writeView(view, filepath.Join(l.Dir, "objects"), snapshot, roots); err != nil {
		os.RemoveAll(view)
		return "", err
	}
	return view, nil
}

func writeView(view, objects string, snapshot protocol.Snapshot, roots []string) error {
	allowed := make(map[string]bool, len(roots))
	for _, root := range roots {
		allowed[root] = true
	}
	for _, dir := range []string{"objects/info", "refs/heads", "refs/tags"} {
		if err := os.MkdirAll(filepath.Join(view, dir), 0700); err != nil {
			return err
		}
	}
	for _, file := range []struct{ name, body string }{
		{"HEAD", viewHead(snapshot.Refs, allowed)},
		{"config", "[core]\n\trepositoryformatversion = 0\n\tfilemode = true\n\tbare = true\n"},
		{filepath.Join("objects", "info", "alternates"), objects + "\n"},
		{"packed-refs", viewRefs(snapshot.Refs, allowed)},
	} {
		if err := os.WriteFile(filepath.Join(view, file.name), []byte(file.body), 0600); err != nil {
			return err
		}
	}
	return nil
}

// viewHead is the HEAD file: where the snapshot's HEAD points when the
// snapshot has one, else an unborn branch, as git init leaves it.
func viewHead(refs []protocol.Ref, allowed map[string]bool) string {
	for _, ref := range refs {
		if ref.Name != "HEAD" {
			continue
		}
		switch {
		case ref.Symref != "":
			return "ref: " + ref.Symref + "\n"
		case allowed[ref.OID]:
			return ref.OID + "\n"
		}
	}
	return "ref: refs/heads/master\n"
}

// viewRefs is the packed-refs file: the refs whose object is a root, in the
// byte order Git sorts refnames in. The header claims nothing about peeling.
// A file that claims peeled tags has to carry a peeled line for every tag —
// without it Git serves no peel for the tag — and the snapshot has a peeled
// value only when the client asked ls-refs for one. Claiming nothing leaves
// the peeling to Git, which reads the tag objects it advertises.
func viewRefs(refs []protocol.Ref, allowed map[string]bool) string {
	var listed []protocol.Ref
	for _, ref := range refs {
		if ref.Name != "HEAD" && allowed[ref.OID] {
			listed = append(listed, ref)
		}
	}
	slices.SortFunc(listed, func(a, b protocol.Ref) int { return strings.Compare(a.Name, b.Name) })
	var out strings.Builder
	out.WriteString("# pack-refs with: sorted \n")
	for _, ref := range listed {
		out.WriteString(ref.OID)
		out.WriteByte(' ')
		out.WriteString(ref.Name)
		out.WriteByte('\n')
	}
	return out.String()
}
