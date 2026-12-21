package cache

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/banyan-vcs/git-cdn/internal/nativegit"
	"gitlab.com/banyan-vcs/git-cdn/internal/protocol"
)

func TestNewCachesUseReftable(t *testing.T) {
	s, l, _ := populatedLease(t, 32)
	defer l.Release()
	require.Equal(t, "reftable", maintenanceGit(t, s.Git, l.Dir, "config", "--get", "extensions.refStorage"))
}

// gitView builds a ref view the way Git builds a repository: reftable, and
// ref by ref through update-ref.
func gitView(t *testing.T, g *nativegit.Runner, dir, objects string, snapshot protocol.Snapshot, roots []string) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, g.InitBare(ctx, dir))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "objects", "info", "alternates"), []byte(objects+"\n"), 0600))
	var updates strings.Builder
	for _, ref := range snapshot.Refs {
		switch {
		case ref.Name == "HEAD" && ref.Symref != "":
			require.NoError(t, g.SetHead(ctx, dir, "ref: "+ref.Symref+"\n"))
		case slices.Contains(roots, ref.OID) && ref.Name == "HEAD":
			require.NoError(t, g.SetHead(ctx, dir, ref.OID+"\n"))
		case slices.Contains(roots, ref.OID):
			fmt.Fprintf(&updates, "update %s %s\n", ref.Name, ref.OID)
		}
	}
	if updates.Len() > 0 {
		require.NoError(t, g.Run(ctx, dir, strings.NewReader(updates.String()), io.Discard, nil, "update-ref", "--stdin"))
	}
}

// viewListing is what a client sees of a view: every ref with its peeled
// object, HEAD, and the advertisement upload-pack gives over it.
func viewListing(t *testing.T, g *nativegit.Runner, dir string) string {
	t.Helper()
	head, err := g.Head(context.Background(), dir)
	require.NoError(t, err)
	return strings.Join([]string{
		maintenanceGit(t, g, dir, "for-each-ref", "--format=%(refname) %(objectname) %(objecttype) %(*objectname) %(*objecttype)"),
		head,
		maintenanceGit(t, g, dir, "ls-remote", "--symref", dir),
	}, "\n")
}

// The service writes a view itself. What Git then advertises from it has to
// match what Git writes for the same refs: a HEAD that is a symref or
// detached or absent, an annotated tag the snapshot carries without a peeled
// value, and a ref the roots do not authorize, which stays out.
func TestViewListsWhatGitBuilds(t *testing.T) {
	s, l, roots := populatedLease(t, 32)
	defer l.Release()
	root := roots[len(roots)-1]
	// A tag object in the scope, under no ref: only the view names it.
	object := "object " + root + "\ntype commit\ntag v1\ntagger Git CDN <git-cdn@example.invalid> 1700000000 +0000\n\nannotated\n"
	output, err := s.Git.Output(context.Background(), l.Dir, object, "hash-object", "-w", "-t", "tag", "--stdin")
	require.NoError(t, err)
	tag := strings.TrimSpace(string(output))
	authorized := []string{root, tag}
	refs := []protocol.Ref{
		{Name: "refs/heads/main", OID: root},
		{Name: "refs/heads/other", OID: roots[0]},
		{Name: "refs/tags/v1", OID: tag},
	}
	for _, head := range []protocol.Ref{
		{Name: "HEAD", OID: root, Symref: "refs/heads/main"},
		{Name: "HEAD", OID: root},
		{Name: "HEAD", OID: roots[0]},
		{},
	} {
		snapshot := protocol.Snapshot{Refs: append([]protocol.Ref{head}, refs...)}
		if head == (protocol.Ref{}) {
			snapshot.Refs = refs
		}
		view, err := l.View(context.Background(), snapshot, authorized)
		require.NoError(t, err)
		t.Cleanup(func() { os.RemoveAll(view) })
		built := t.TempDir()
		objects := filepath.Join(l.Dir, "objects")
		gitView(t, s.Git, built, objects, snapshot, authorized)
		require.Equal(t, viewListing(t, s.Git, built), viewListing(t, s.Git, view), "HEAD %+v", head)
	}
}

func TestViewIsWrittenWithoutGit(t *testing.T) {
	var output cacheLogBuffer
	g, err := nativegit.New("git", 1, nativegit.WithLogger(slog.New(slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: slog.LevelDebug}))))
	require.NoError(t, err)
	s, err := Open(t.TempDir(), g, 1<<20)
	require.NoError(t, err)
	defer s.Close()
	l := testLease(t, s, "scope")
	defer l.Release()
	output.Lock()
	output.Reset()
	output.Unlock()
	root, outside := strings.Repeat("a", 40), strings.Repeat("b", 40)
	view, err := l.View(context.Background(), protocol.Snapshot{Refs: []protocol.Ref{
		{Name: "HEAD", OID: root, Symref: "refs/heads/main"},
		{Name: "refs/heads/z", OID: root},
		{Name: "refs/heads/out", OID: outside},
		{Name: "refs/heads/a", OID: root},
	}}, []string{root})
	require.NoError(t, err)
	defer os.RemoveAll(view)
	for _, event := range output.events(t) {
		require.NotEqual(t, "native Git command completed", event["msg"], "building the view ran Git")
	}
	packed, err := os.ReadFile(filepath.Join(view, "packed-refs"))
	require.NoError(t, err)
	require.Equal(t, "# pack-refs with: sorted \n"+root+" refs/heads/a\n"+root+" refs/heads/z\n", string(packed))
	head, err := os.ReadFile(filepath.Join(view, "HEAD"))
	require.NoError(t, err)
	require.Equal(t, "ref: refs/heads/main\n", string(head))
	alternates, err := os.ReadFile(filepath.Join(view, "objects", "info", "alternates"))
	require.NoError(t, err)
	require.Equal(t, filepath.Join(l.Dir, "objects")+"\n", string(alternates))
	_, err = os.Stat(filepath.Join(view, "reftable"))
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestExistingFilesCacheKeepsObjectsAndRefBackend(t *testing.T) {
	s, l, roots := populatedLease(t, 32, "files")
	defer l.Release()
	root := roots[len(roots)-1]
	hit, err := l.EnsureWith(context.Background(), []string{root}, func(context.Context, string, []string) error {
		t.Fatal("existing files cache unexpectedly fetched objects")
		return nil
	})
	require.NoError(t, err)
	require.True(t, hit)
	snapshot := protocol.Snapshot{Refs: []protocol.Ref{{Name: "HEAD", OID: root, Symref: "refs/heads/main"}, {Name: "refs/heads/main", OID: root}}}
	require.NoError(t, l.SyncRefs(context.Background(), snapshot))
	require.Equal(t, "refs/cache/upstream/heads/main", maintenanceGit(t, s.Git, l.Dir, "symbolic-ref", "HEAD"))
	_, err = os.Stat(filepath.Join(l.Dir, "reftable"))
	require.ErrorIs(t, err, os.ErrNotExist)
	require.True(t, l.complete(context.Background(), roots, false))
	s.repack.PackThreshold = 2
	_, err = l.Repack(context.Background())
	require.NoError(t, err)
	_, err = l.Collect(context.Background())
	require.NoError(t, err)
	require.True(t, l.complete(context.Background(), roots, false))
}

func TestReftableRefBudgetFailurePreservesRefsAndHead(t *testing.T) {
	s, l, roots := populatedLease(t, 32)
	defer l.Release()
	before := maintenanceGit(t, s.Git, l.Dir, "for-each-ref", "--format=%(refname) %(objectname)")
	head, err := s.Git.Head(context.Background(), l.Dir)
	require.NoError(t, err)
	s.maxBytes.Store(l.entry.size + 64)
	root := roots[len(roots)-1]
	err = l.SyncRefs(context.Background(), protocol.Snapshot{Refs: []protocol.Ref{{Name: "HEAD", OID: root, Symref: "refs/heads/main"}, {Name: "refs/heads/main", OID: root}}})
	require.ErrorIs(t, err, ErrCapacity)
	require.Equal(t, before, maintenanceGit(t, s.Git, l.Dir, "for-each-ref", "--format=%(refname) %(objectname)"))
	after, err := s.Git.Head(context.Background(), l.Dir)
	require.NoError(t, err)
	require.Equal(t, head, after)
	require.True(t, l.complete(context.Background(), roots, false))
	require.Zero(t, s.Stats().ReservedBytes)
}

func TestRefBudgetCoversLargeReftableTransactions(t *testing.T) {
	s, l, roots := populatedLease(t, 32)
	defer l.Release()
	for _, remove := range []bool{false, true} {
		var updates strings.Builder
		for i := range 5000 {
			if remove {
				fmt.Fprintf(&updates, "delete refs/cache/upstream/heads/branch-%05d\n", i)
			} else {
				fmt.Fprintf(&updates, "update refs/cache/upstream/heads/branch-%05d %s\n", i, roots[i%len(roots)])
			}
		}
		budget, err := refUpdateBudget(l.Dir, updates.Len())
		require.NoError(t, err)
		before, err := directorySize(filepath.Join(l.Dir, "reftable"))
		require.NoError(t, err)
		require.NoError(t, s.Git.Run(context.Background(), l.Dir, strings.NewReader(updates.String()), io.Discard, nil, "update-ref", "--stdin"))
		after, err := directorySize(filepath.Join(l.Dir, "reftable"))
		require.NoError(t, err)
		require.LessOrEqual(t, after-before, budget)
	}
}
