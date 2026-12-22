package server

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gitlab.com/banyan-vcs/git-cdn/internal/config"
	"gitlab.com/banyan-vcs/git-cdn/internal/protocol"

	"github.com/stretchr/testify/require"
)

const streamPath = "/gitlab/Group/Repo.git/git-upload-pack"

// originInFront puts a server before the fixture's origin: wrap answers each
// request, or hands it to next for the origin's own answer.
func originInFront(t *testing.T, f *fixture, wrap func(w http.ResponseWriter, r *http.Request, next http.HandlerFunc)) *httptest.Server {
	t.Helper()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wrap(w, r, f.origin.Config.Handler.ServeHTTP)
	}))
	t.Cleanup(origin.Close)
	return origin
}

// answering records what the origin answers a request, for a wrapper that
// sends part of it and then decides how the answer ends.
func answering(w http.ResponseWriter, r *http.Request, next http.HandlerFunc) *httptest.ResponseRecorder {
	recorded := httptest.NewRecorder()
	next(recorded, r)
	for name, values := range recorded.Header() {
		w.Header()[name] = values
	}
	w.WriteHeader(recorded.Code)
	return recorded
}

func streamingCDN(t *testing.T, f *fixture, origin *httptest.Server, output *eventBuffer) (*Server, *httptest.Server) {
	t.Helper()
	return newCDNWithLogger(t, f, func(c *config.Config) { c.Upstreams["gitlab"] = config.Upstream{URL: origin.URL + "/root"} },
		slog.New(slog.NewJSONHandler(output, &slog.HandlerOptions{Level: slog.LevelDebug})))
}

func logged(t *testing.T, output *eventBuffer) string {
	t.Helper()
	output.Lock()
	defer output.Unlock()
	return output.String()
}

// packOf is the pack an upload-pack answer carries, without the side-band
// frames and the progress around it: what varies between two answers of the
// same request is the progress, not the pack.
func packOf(t *testing.T, answer []byte) []byte {
	t.Helper()
	var pack bytes.Buffer
	stream := &protocol.PackStream{Sink: &pack}
	require.NoError(t, stream.Feed(answer))
	require.NoError(t, stream.End())
	return pack.Bytes()
}

// The first full fetch of a repository is the origin's pack, relayed as it
// came, with Git indexing it for the cache meanwhile: the next identical
// request is answered from what that left.
func TestFirstFullFetchIsTheOriginPack(t *testing.T) {
	f := newFixture(t)
	body := fetchBody(f.tip)
	direct := responseBody(t, postFetch(t, f.origin.URL+"/root", "/Group/Repo.git/git-upload-pack", body, testAuthorization, nil))
	var output eventBuffer
	s, h := streamingCDN(t, f, f.origin, &output)
	fetches := f.fetches.Load()
	first := postFetch(t, h.URL, streamPath, body, testAuthorization, nil)
	require.EqualValues(t, "MISS", first.Header.Get("X-GitCDN-Cache-Status"))
	require.EqualValues(t, "MISS", first.Header.Get("X-GitCDN-Pack-Cache"))
	relayed := responseBody(t, first)
	require.Equal(t, packOf(t, direct), packOf(t, relayed), "the first client was not given the origin's pack")
	require.Contains(t, string(relayed), "packfile\n")
	require.Eventually(t, func() bool { return strings.Contains(logged(t, &output), `"msg":"cold fetch cached"`) }, 10*time.Second, 10*time.Millisecond)
	require.EqualValues(t, 1, s.hydrated.Load())
	second := postFetch(t, h.URL, streamPath, body, testAuthorization, nil)
	require.EqualValues(t, "HIT", second.Header.Get("X-GitCDN-Cache-Status"))
	require.EqualValues(t, "HIT", second.Header.Get("X-GitCDN-Pack-Cache"), "the relayed response was not kept")
	require.Equal(t, relayed, responseBody(t, second), "the kept response is not the one the first client received")
	require.EqualValues(t, fetches+1, f.fetches.Load(), "the origin served more than the relayed fetch")
	require.Contains(t, logged(t, &output), `"msg":"cold fetch streamed"`)
	require.Contains(t, logged(t, &output), `"msg":"cold fetch cached"`)
}

// An origin that refuses the fetch, after it answered the refs probe, is
// relayed as it answered — and its refusal is no failed fetch of the scope.
func TestOriginRefusalOfAFirstFetchIsRelayed(t *testing.T) {
	f := newFixture(t)
	s, h := newCDN(t, f, nil)
	f.denyFetches.Store(true)
	r := postFetch(t, h.URL, streamPath, fetchBody(f.tip), testAuthorization, nil)
	refused, err := io.ReadAll(r.Body)
	require.NoError(t, err)
	require.EqualValues(t, http.StatusUnauthorized, r.StatusCode)
	require.EqualValues(t, `Basic realm="Origin"`, r.Header.Get("WWW-Authenticate"))
	require.EqualValues(t, "BYPASS", r.Header.Get("X-GitCDN-Cache-Status"))
	require.Equal(t, "fetch refused", string(refused))
	require.EqualValues(t, 0, s.hydrated.Load())
	f.denyFetches.Store(false)
	next := postFetch(t, h.URL, streamPath, fetchBody(f.tip), testAuthorization, nil)
	require.EqualValues(t, "MISS", next.Header.Get("X-GitCDN-Cache-Status"), "the refusal was counted against the scope")
	responseBody(t, next)
}

// An origin whose answer is not a pack leaves the request to the regular
// path: a fetch of its own, and a response generated from what it brought.
func TestFirstFetchThatIsNotAPackTakesTheRegularPath(t *testing.T) {
	f := newFixture(t)
	body := fetchBody(f.tip)
	var answered atomic.Bool
	origin := originInFront(t, f, func(w http.ResponseWriter, r *http.Request, next http.HandlerFunc) {
		data, err := io.ReadAll(r.Body)
		if err == nil {
			r.Body = io.NopCloser(bytes.NewReader(data))
			if bytes.Equal(data, body) && answered.CompareAndSwap(false, true) {
				w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
				w.WriteHeader(http.StatusOK)
				w.Write(protocol.NegotiationReply())
				return
			}
		}
		next(w, r)
	})
	var output eventBuffer
	s, h := streamingCDN(t, f, origin, &output)
	r := postFetch(t, h.URL, streamPath, body, testAuthorization, nil)
	require.EqualValues(t, "MISS", r.Header.Get("X-GitCDN-Cache-Status"))
	require.EqualValues(t, 1, bytes.Count(responseBody(t, r), []byte("packfile\n")))
	require.EqualValues(t, 1, s.hydrated.Load(), "the regular path did not hydrate")
	require.NotContains(t, logged(t, &output), `"msg":"cold fetch streamed"`)
}

// An answer the origin cuts off reaches the client cut off too, as a
// passthrough's would; nothing of it is published, and the scope backs off
// from the next attempt.
func TestFirstFetchTheOriginCutsOffIsNotCached(t *testing.T) {
	f := newFixture(t)
	body := fetchBody(f.tip)
	var cut atomic.Bool
	cut.Store(true)
	origin := originInFront(t, f, func(w http.ResponseWriter, r *http.Request, next http.HandlerFunc) {
		data, err := io.ReadAll(r.Body)
		if err == nil {
			r.Body = io.NopCloser(bytes.NewReader(data))
			if bytes.Equal(data, body) && cut.CompareAndSwap(true, false) {
				recorded := answering(w, r, next)
				w.Write(recorded.Body.Bytes()[:recorded.Body.Len()/2])
				w.(http.Flusher).Flush()
				panic(http.ErrAbortHandler)
			}
		}
		next(w, r)
	})
	s, h := streamingCDN(t, f, origin, &eventBuffer{})
	fetches := f.fetches.Load()
	r := postFetch(t, h.URL, streamPath, body, testAuthorization, nil)
	require.EqualValues(t, http.StatusOK, r.StatusCode, "the cut-off answer had begun")
	_, err := io.ReadAll(r.Body)
	require.Error(t, err, "the client received a whole answer")
	require.EqualValues(t, fetches+1, f.fetches.Load(), "the cut-off request was sent again")
	next := postFetch(t, h.URL, streamPath, body, testAuthorization, nil)
	require.EqualValues(t, "BYPASS", next.Header.Get("X-GitCDN-Cache-Status"), "the scope did not back off from the broken fetch")
	require.EqualValues(t, 1, bytes.Count(responseBody(t, next), []byte("packfile\n")))
	require.EqualValues(t, 0, s.hydrated.Load())
}

// A client that leaves while its answer is on the way is no failed fetch:
// the scope holds nothing, and does not back off.
func TestFirstFetchOfADepartedClientIsNoFailedFetch(t *testing.T) {
	f := newFixture(t)
	body := fetchBody(f.tip)
	release := make(chan struct{})
	var held atomic.Bool
	held.Store(true)
	origin := originInFront(t, f, func(w http.ResponseWriter, r *http.Request, next http.HandlerFunc) {
		data, err := io.ReadAll(r.Body)
		if err == nil {
			r.Body = io.NopCloser(bytes.NewReader(data))
			if bytes.Equal(data, body) && held.CompareAndSwap(true, false) {
				recorded := answering(w, r, next)
				half := recorded.Body.Len() / 2
				w.Write(recorded.Body.Bytes()[:half])
				w.(http.Flusher).Flush()
				select {
				case <-release:
				case <-r.Context().Done():
				}
				w.Write(recorded.Body.Bytes()[half:])
				return
			}
		}
		next(w, r)
	})
	s, h := streamingCDN(t, f, origin, &eventBuffer{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, h.URL+streamPath, bytes.NewReader(body))
	require.NoError(t, err)
	request.Header.Set("Authorization", testAuthorization)
	request.Header.Set("Git-Protocol", "version=2")
	request.Header.Set("Content-Type", "application/x-git-upload-pack-request")
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	// The first half is on its way; the client goes before the rest.
	_, err = io.ReadFull(response.Body, make([]byte, 1))
	require.NoError(t, err)
	cancel()
	close(release)
	response.Body.Close()
	next := postFetch(t, h.URL, streamPath, body, testAuthorization, nil)
	// The node may finish the answer before it learns that the client
	// left: the whole pack reached it then, and the cache keeps it.
	require.Contains(t, []string{"MISS", "HIT"}, next.Header.Get("X-GitCDN-Cache-Status"), "the departed client was counted as a failed fetch")
	require.EqualValues(t, 1, bytes.Count(responseBody(t, next), []byte("packfile\n")))
	require.Eventually(t, func() bool { return s.hydrated.Load() == 1 }, 10*time.Second, 10*time.Millisecond)
}

// A scope that holds objects already keeps the regular path for a full
// fetch: its own fetch moves only what is missing.
func TestFullFetchOfAPartlyCachedRepositoryIsNotRelayed(t *testing.T) {
	f := newFixture(t)
	f.commit(t, "second")
	testGit(t, f.work, "push", "--quiet", f.repo, "main")
	first := testGit(t, f.repo, "rev-parse", "main~1")
	var output eventBuffer
	s, h := streamingCDN(t, f, f.origin, &output)
	// A fetch of the earlier commit brought its history and nothing of the
	// tip's.
	earlier := postFetch(t, h.URL, streamPath, fetchBody(first), testAuthorization, nil)
	require.EqualValues(t, "MISS", earlier.Header.Get("X-GitCDN-Cache-Status"))
	responseBody(t, earlier)
	require.Eventually(t, func() bool { return s.hydrated.Load() == 1 }, 10*time.Second, 10*time.Millisecond)
	full := postFetch(t, h.URL, streamPath, fetchBody(f.tip), testAuthorization, nil)
	require.EqualValues(t, "MISS", full.Header.Get("X-GitCDN-Cache-Status"), "the earlier fetch had already brought the whole history")
	require.EqualValues(t, 1, bytes.Count(responseBody(t, full), []byte("packfile\n")))
	require.EqualValues(t, 1, strings.Count(logged(t, &output), `"msg":"cold fetch streamed"`), "the full fetch of a scope with objects was relayed")
	require.Contains(t, logged(t, &output), `"msg":"local pack generated"`)
}
