package cache

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gitlab.com/banyan-vcs/git-cdn/internal/nativegit"
	"gitlab.com/banyan-vcs/git-cdn/internal/protocol"

	"github.com/stretchr/testify/require"
)

// Complete consults the refs/cache index before walking the object graph:
// a want inside an indexed closure skips the walk, and anything else falls
// back to the authoritative rev-list over the real objects.
func TestCompleteUsesIndexedRootsBeforeWalking(t *testing.T) {
	g, err := nativegit.New("git", 1)
	require.NoError(t, err)
	s, err := Open(t.TempDir(), g, 1<<20)
	require.NoError(t, err)
	defer s.Close()
	dir := filepath.Join(t.TempDir(), "repo.git")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	require.NoError(t, g.InitBare(ctx, dir))
	run := func(input string, args ...string) string {
		out, err := g.Output(ctx, dir, input, append([]string{"-c", "user.name=Test", "-c", "user.email=test@example.invalid"}, args...)...)
		require.NoError(t, err, strings.Join(args, " "))
		return strings.TrimSpace(string(out))
	}
	tree := run("", "mktree")
	commit := func(message string, parents ...string) string {
		args := []string{"commit-tree", tree, "-m", message}
		for _, parent := range parents {
			args = append(args, "-p", parent)
		}
		return run("", args...)
	}
	a1 := commit("a1")
	a2 := commit("a2", a1)
	side := commit("side", a1)
	lease := &Lease{Dir: dir, store: s, entry: newEntry("indexed")}
	lease.entry.size = rootsIndexMinScopeBytes

	require.False(t, lease.rootsCover(ctx, []string{a2}), "no indexed refs yet")
	require.True(t, lease.Complete(ctx, []string{a2}), "fallback walk sees the real objects")

	run("", "update-ref", "refs/cache/roots/"+a1, a1)
	require.True(t, lease.rootsCover(ctx, []string{a1}), "want equal to an indexed root is covered")
	require.False(t, lease.rootsCover(ctx, []string{a2}), "want beyond the indexed root is not covered")

	run("", "update-ref", "refs/cache/roots/"+a2, a2)
	require.True(t, lease.rootsCover(ctx, []string{a2}), "ancestor of an indexed root is covered")
	require.True(t, lease.rootsCover(ctx, []string{a1, a2}), "every want must be covered")
	require.False(t, lease.rootsCover(ctx, []string{side}), "sibling history outside the index")

	run("", "update-ref", "-d", "refs/cache/roots/"+a2)
	run("", "update-ref", "-d", "refs/cache/roots/"+a1)
	require.True(t, lease.Complete(ctx, []string{a2}), "without index entries the walk decides")
}

// After the integrity walk finds a repository intact, hydration only has
// to verify what the new roots add: the refs the walk verified are left
// out, everything reachable from them counts as present, and the objects
// the roots add are still checked.
func TestIncrementalWalkCoversWhatTheRootsAdd(t *testing.T) {
	g, err := nativegit.New("git", 1)
	require.NoError(t, err)
	s, err := Open(t.TempDir(), g, 1<<20)
	require.NoError(t, err)
	defer s.Close()
	dir := filepath.Join(t.TempDir(), "repo.git")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	require.NoError(t, g.InitBare(ctx, dir))
	run := func(input string, args ...string) string {
		out, err := g.Output(ctx, dir, input, append([]string{"-c", "user.name=Test", "-c", "user.email=test@example.invalid"}, args...)...)
		require.NoError(t, err, strings.Join(args, " "))
		return strings.TrimSpace(string(out))
	}
	blob := func(text string) string { return run(text, "hash-object", "-w", "--stdin") }
	commit := func(parent, text string) string {
		tree := run(fmt.Sprintf("100644 blob %s\tfile.txt\n", blob(text)), "mktree")
		args := []string{"commit-tree", tree, "-m", text}
		if parent != "" {
			args = append(args, "-p", parent)
		}
		return run("", args...)
	}
	a1 := commit("", "one")
	a2 := commit(a1, "two")
	a3 := commit(a2, "three")
	a4 := commit(a3, "four")
	a5 := commit(a4, "five")
	side := commit(a1, "side")
	run("", "update-ref", "refs/cache/roots/"+a3, a3)
	run("", "update-ref", "refs/cache/upstream/heads/main", a3)
	lease := &Lease{Dir: dir, store: s, entry: newEntry("incremental")}
	refs, err := g.Output(ctx, dir, "", "for-each-ref", "--format=%(objectname)")
	require.NoError(t, err)
	verified := strings.Fields(string(refs))

	require.Equal(t, fmt.Sprintf("%s\n^%s\n", a4, a3), closureInput([]string{a4}, verified), "the verified refs are negated, once each")
	require.Equal(t, a4+"\n", closureInput([]string{a4}, make([]string, maxVerifiedRefs+1)), "too many refs to leave out: the whole closure")

	object := func(oid string) string { return filepath.Join(dir, "objects", oid[:2], oid[2:]) }
	third := run("three", "hash-object", "--stdin")
	require.NoError(t, os.Remove(object(third)))
	require.Error(t, lease.walk(ctx, dir, []string{a4}, nil), "the whole-closure walk sees the missing object")
	require.NoError(t, lease.walk(ctx, dir, []string{a4}, verified), "the walk takes the verified history as present")
	require.NoError(t, lease.walk(ctx, dir, []string{a5}, verified), "several new commits stop at the same refs")
	require.NoError(t, lease.walk(ctx, dir, []string{side}, verified), "a side history leaves the verified one out")
	fourth := run("four", "hash-object", "--stdin")
	require.NoError(t, os.Remove(object(fourth)))
	require.Error(t, lease.walk(ctx, dir, []string{a4}, verified), "an object the root adds is still checked")
	require.NoError(t, os.Remove(object(side)))
	require.Error(t, lease.walk(ctx, dir, []string{side}, verified), "the side history's own objects are checked")
	tag := run(fmt.Sprintf("object %s\ntype commit\ntag v3\ntagger Test <test@example.invalid> 1234567890 +0000\n\nannotated\n", a3), "mktag")
	run("", "update-ref", "refs/tags/v3", tag)
	require.NoError(t, lease.walk(ctx, dir, []string{tag}, verified), "a tag over verified history needs only itself")
	require.NoError(t, os.Remove(object(tag)))
	require.Error(t, lease.walk(ctx, dir, []string{tag}, verified), "a missing tag object is caught")
}

// An include-tag response carries the tags the scope holds whole: the tag
// object is there and peels to the commit the snapshot names. A tag whose
// chain lost a link is not the scope's to send.
func TestTagChainsNamesTheTagsServedWhole(t *testing.T) {
	g, err := nativegit.New("git", 1)
	require.NoError(t, err)
	s, err := Open(t.TempDir(), g, 1<<20)
	require.NoError(t, err)
	defer s.Close()
	dir := filepath.Join(t.TempDir(), "repo.git")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	require.NoError(t, g.InitBare(ctx, dir))
	run := func(input string, args ...string) string {
		out, err := g.Output(ctx, dir, input, args...)
		require.NoError(t, err, strings.Join(args, " "))
		return strings.TrimSpace(string(out))
	}
	tree := run("", "mktree")
	tip := run("", "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit-tree", tree, "-m", "tip")
	tag := func(target, kind, name string) string {
		return run(fmt.Sprintf("object %s\ntype %s\ntag %s\ntagger Test <test@example.invalid> 1234567890 +0000\n\n%s\n", target, kind, name, name), "mktag")
	}
	run("", "update-ref", "refs/tags/light", tip)
	inner := tag(tip, "commit", "v1")
	outer := tag(inner, "tag", "v2")
	lease := &Lease{Dir: dir, store: s, entry: newEntry("tags")}
	tags := []protocol.Ref{
		{Name: "refs/tags/light", OID: tip},
		{Name: "refs/tags/v1", OID: inner, Peeled: tip},
		{Name: "refs/tags/v2", OID: outer, Peeled: tip},
		{Name: "refs/tags/gone", OID: strings.Repeat("ab", 20), Peeled: tip},
	}
	served, err := lease.TagChains(ctx, tags)
	require.NoError(t, err)
	require.Equal(t, map[string]bool{tip: true, inner: true, outer: true}, served)

	require.NoError(t, os.Remove(filepath.Join(dir, "objects", inner[:2], inner[2:])))
	served, err = lease.TagChains(ctx, tags)
	require.NoError(t, err)
	require.Equal(t, map[string]bool{tip: true}, served, "a tag that no longer peels is not served")
	served, err = lease.TagChains(ctx, nil)
	require.NoError(t, err)
	require.Empty(t, served)
}
