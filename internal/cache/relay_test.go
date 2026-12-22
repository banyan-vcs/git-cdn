package cache

import (
	"bytes"
	"context"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"gitlab.com/banyan-vcs/git-cdn/internal/protocol"

	"github.com/stretchr/testify/require"
)

// relayed wraps a pack the way upload-pack answers a v2 fetch: the packfile
// section, and the pack in side-band frames with a progress frame first.
func relayed(pack []byte) []byte {
	var answer bytes.Buffer
	answer.Write(protocol.Encode("packfile\n"))
	answer.Write(protocol.Encode("\x02counting objects"))
	for len(pack) > 0 {
		take := min(len(pack), 700)
		answer.Write(protocol.Encode(string(append([]byte{1}, pack[:take]...))))
		pack = pack[take:]
	}
	answer.WriteString("0000")
	return answer.Bytes()
}

// A hydration begun and ingested in two steps publishes what a relay fed
// Git, as Ensure does for a fetch in one: the root is cached afterwards.
func TestIngestIndexesARelayedPack(t *testing.T) {
	s, l, work := scopeLease(t, 4)
	defer l.Release()
	require.NoError(t, os.WriteFile(filepath.Join(work, "data"), []byte("relayed\n"), 0600))
	maintenanceGit(t, s.Git, work, "add", "data")
	maintenanceGit(t, s.Git, work, "commit", "-q", "-m", "relayed")
	root := maintenanceGit(t, s.Git, work, "rev-parse", "HEAD")
	pack, err := s.Git.Output(context.Background(), work, root+"\n", "pack-objects", "--revs", "--stdout")
	require.NoError(t, err)

	hit, h, err := l.BeginHydration(context.Background(), []string{root})
	require.NoError(t, err)
	require.False(t, hit, "the scope held the root")
	require.True(t, h.Fresh())
	reader, sink := io.Pipe()
	stream := &protocol.PackStream{Sink: sink}
	fed := make(chan error, 1)
	go func() {
		var failure error
		for _, piece := range relayed(pack) {
			if failure = stream.Feed([]byte{piece}); failure != nil {
				break
			}
		}
		if failure == nil {
			failure = stream.End()
		}
		sink.CloseWithError(failure)
		fed <- failure
	}()
	stage := h.stage
	err = l.Ingest(context.Background(), h, []string{root}, func(ctx context.Context, stage string, _ []string) error {
		defer reader.Close()
		return s.Git.Run(ctx, stage, reader, io.Discard, nil, "index-pack", "--stdin", "--fix-thin", "--strict")
	})
	require.NoError(t, err)
	require.NoError(t, <-fed)
	_, err = os.Stat(stage)
	require.True(t, os.IsNotExist(err), "the staging repository stayed")
	hit, err = l.Ensure(context.Background(), (&url.URL{Scheme: "file", Path: work}).String(), nil, []string{root})
	require.NoError(t, err)
	require.True(t, hit, "the relayed pack was not published")
}

// A hydration given up before its fetch leaves nothing behind: the staging
// repository goes, and the roots are missing as before.
func TestHydrationGivenUpLeavesNothing(t *testing.T) {
	s, l, work := scopeLease(t, 4)
	defer l.Release()
	populateScope(t, s.Git, l, work, 1)
	maintenanceGit(t, s.Git, work, "commit", "-q", "--allow-empty", "-m", "unfetched")
	root := maintenanceGit(t, s.Git, work, "rev-parse", "HEAD")
	hit, h, err := l.BeginHydration(context.Background(), []string{root})
	require.NoError(t, err)
	require.False(t, hit)
	require.False(t, h.Fresh(), "the scope held a revision")
	l.DropHydration(h)
	l.DropHydration(h)
	_, err = os.Stat(h.stage)
	require.True(t, os.IsNotExist(err), "the staging repository stayed")
	require.False(t, l.Complete(context.Background(), []string{root}))
}

// Work detached from a request keeps the request's context values, is
// bounded in time, and is waited for by Close; a closing store takes none,
// nor does one without Git.
func TestDetachedWorkEndsWithTheStore(t *testing.T) {
	s, l, _ := scopeLease(t, 4)
	l.Release()
	type marker struct{}
	ctx := context.WithValue(context.Background(), marker{}, "kept")
	var kept any
	var bounded bool
	started, ended := make(chan struct{}), make(chan struct{})
	took := s.Detached(ctx, time.Minute, func(ctx context.Context) {
		kept, bounded = ctx.Value(marker{}), false
		if _, ok := ctx.Deadline(); ok {
			bounded = true
		}
		close(started)
		<-ctx.Done()
		close(ended)
	})
	require.True(t, took, "the store took no work")
	<-started
	require.Equal(t, "kept", kept, "the detached context lost the request's values")
	require.True(t, bounded, "the detached context has no deadline")
	require.NoError(t, s.Close())
	select {
	case <-ended:
	default:
		t.Fatal("Close returned while the detached work was running")
	}
	require.False(t, s.Detached(ctx, time.Minute, func(context.Context) {}), "a closing store took work")
	require.False(t, testStore(t, 1<<20).Detached(ctx, time.Minute, func(context.Context) {}), "a store without Git took work")
}
