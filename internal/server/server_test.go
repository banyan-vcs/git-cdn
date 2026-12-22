package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"gitlab.com/banyan-vcs/git-cdn/internal/config"
	"gitlab.com/banyan-vcs/git-cdn/internal/nativegit"
	"gitlab.com/banyan-vcs/git-cdn/internal/protocol"
	"gitlab.com/banyan-vcs/git-cdn/internal/testlog"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCloneCacheAndIncrementalFetch(t *testing.T) {
	f := newFixture(t)
	s, h := newCDN(t, f, nil)
	cloneURL := h.URL + "/gitlab/Group/Repo.git"
	first, second := filepath.Join(t.TempDir(), "first"), filepath.Join(t.TempDir(), "second")
	testGit(t, "", "clone", "--quiet", cloneURL, first)
	{
		tip := testGit(t, first, "rev-parse", "HEAD")
		require.EqualValues(t, f.tip, tip, "tip %s != %s", tip, f.tip)
	}
	require.EqualValues(t, "v1", testGit(t, first, "tag"), "annotated tag lost")
	firstFetches, firstProbes := f.fetches.Load(), f.probes.Load()
	require.NotEqualValues(t, 0, firstFetches, "clone did not hydrate and serve locally: fetches=%d local=%d", firstFetches, s.local.Load())
	require.NotEqualValues(t, 0, s.local.Load(), "clone did not hydrate and serve locally: fetches=%d local=%d", firstFetches, s.local.Load())
	testGit(t, "", "clone", "--quiet", cloneURL, second)
	require.EqualValues(t, firstFetches, f.fetches.Load(), "hot clone fetched object data from upstream")
	require.False(t, f.probes.Load() <= firstProbes, "hot clone skipped live refs authorization")
	f.commit(t, "updated")
	testGit(t, f.work, "push", "--quiet", f.repo, "main")
	testGit(t, first, "fetch", "--quiet", "origin")
	require.EqualValues(t, f.tip, testGit(t, first, "rev-parse", "origin/main"), "incremental fetch did not discover updated tip")
	require.False(t, f.fetches.Load() <= firstFetches, "new tip was not hydrated")
	require.False(t, s.local.Load() < 3, "incremental fetch bypassed local upload-pack")
}

func TestDirectFetchRechecksAuthorizationOnCacheHit(t *testing.T) {
	f := newFixture(t)
	s, h := newCDN(t, f, nil)
	body := fetchBody(f.tip)
	for _, expected := range []string{"MISS", "HIT"} {
		r := postFetch(t, h.URL, "/gitlab/Group/Repo.git/git-upload-pack", body, testAuthorization, nil)
		require.EqualValues(t, expected, r.Header.Get("X-GitCDN-Cache-Status"))
		require.True(t, bytes.Contains(responseBody(t, r), []byte("packfile\n")), "missing pack section")
	}
	localBefore := s.local.Load()
	f.denied.Store(true)
	r := postFetch(t, h.URL, "/gitlab/Group/Repo.git/git-upload-pack", body, testAuthorization, nil)
	denied, _ := io.ReadAll(r.Body)
	require.EqualValues(t, 401, r.StatusCode, "revoked authorization served cached data: %d %s", r.StatusCode, denied)
	require.EqualValues(t, `Basic realm="Origin"`, r.Header.Get("WWW-Authenticate"), "revoked authorization served cached data: %d %s", r.StatusCode, denied)
	require.False(t, bytes.Contains(denied, []byte("PACK")), "revoked authorization served cached data: %d %s", r.StatusCode, denied)
	require.EqualValues(t, localBefore, s.local.Load(), "revoked authorization served cached data: %d %s", r.StatusCode, denied)
}

func TestCredentialsShareObjectsAndKeepAuthorizationIndependent(t *testing.T) {
	f := newFixture(t)
	s, h := newCDN(t, f, nil)
	for i, authorization := range []string{testAuthorization, "Bearer second-user"} {
		r := postFetch(t, h.URL, "/gitlab/Group/Repo.git/git-upload-pack", fetchBody(f.tip), authorization, nil)
		expected := "HIT"
		if i == 0 {
			expected = "MISS"
		}
		require.Equal(t, expected, r.Header.Get("X-GitCDN-Cache-Status"))
		responseBody(t, r)
	}
	awaitHydrations(t, s, 1)
	require.EqualValues(t, 1, s.store.Stats().Entries)
	require.EqualValues(t, 2, f.probes.Load())
	r := postFetch(t, h.URL, "/gitlab/Group/Repo.git/git-upload-pack", fetchBody(f.tip), "Bearer denied-user", nil)
	require.Equal(t, http.StatusUnauthorized, r.StatusCode)
	r.Body.Close()
	require.EqualValues(t, 2, s.local.Load())
}

func TestDeletedRefOIDGoesToOrigin(t *testing.T) {
	f := newFixture(t)
	s, h := newCDN(t, f, nil)
	old := f.tip
	responseBody(t, postFetch(t, h.URL, "/gitlab/Group/Repo.git/git-upload-pack", fetchBody(old), testAuthorization, nil))
	testGit(t, f.work, "checkout", "--quiet", "--orphan", "replacement")
	testGit(t, f.work, "rm", "-rf", "--quiet", ".")
	f.commit(t, "replacement")
	testGit(t, f.work, "push", "--quiet", "--force", f.repo, "HEAD:main")
	testGit(t, f.repo, "update-ref", "-d", "refs/tags/v1")
	before := s.local.Load()
	r := postFetch(t, h.URL, "/gitlab/Group/Repo.git/git-upload-pack", fetchBody(old), testAuthorization, nil)
	require.EqualValues(t, "BYPASS", r.Header.Get("X-GitCDN-Cache-Status"), "stale cached OID served locally")
	require.EqualValues(t, before, s.local.Load(), "stale cached OID served locally")
	responseBody(t, r)
}

func TestUnsupportedRequestsAndPushAreProxied(t *testing.T) {
	f := newFixture(t)
	s, h := newCDN(t, f, nil)
	// Shallow and filtered fetches now serve locally; the proxy contract for
	// genuinely unsupported shapes is pinned by the protocol tests and the
	// v0 alias test. This test keeps the push passthrough contract.
	clone := filepath.Join(t.TempDir(), "client")
	testGit(t, "", "clone", "--quiet", h.URL+"/gitlab/Group/Repo.git", clone)
	require.NoError(t, os.WriteFile(filepath.Join(clone, "pushed.txt"), []byte("push data\n"), 0600))
	testGit(t, clone, "add", "pushed.txt")
	testGit(t, clone, "commit", "--quiet", "-m", "through CDN")
	testGit(t, clone, "push", "--quiet", "origin", "main")
	require.EqualValues(t, "push data", testGit(t, f.repo, "show", "main:pushed.txt"), "push did not reach origin")
	require.NotEqualValues(t, 0, s.local.Load(), "ordinary clone did not use cache")
}

func TestCorruptCacheRepairsFromOrigin(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("hydrate publish renames hit Windows handle sharing quirks; covered on Linux and macOS")
	}
	f := newFixture(t)
	// The response pack cache would short-circuit identical requests; this
	// test exercises object-store repair, so it runs with the pack cache off.
	s, h := newCDN(t, f, func(c *config.Config) { c.MaxPackCacheBytes = -1 })
	responseBody(t, postFetch(t, h.URL, "/gitlab/Group/Repo.git/git-upload-pack", fetchBody(f.tip), testAuthorization, nil))
	awaitHydrations(t, s, 1)
	var removed int
	err := filepath.WalkDir(filepath.Join(s.store.Root, "repos"), func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if strings.HasSuffix(path, ".pack") {
			removed++
			return os.Remove(path)
		}
		return nil
	})
	require.NoError(t, err, "cannot remove cached pack: %v", err)
	require.NotEqualValues(t, 0, removed, "cannot remove cached pack: %v", err)
	r := postFetch(t, h.URL, "/gitlab/Group/Repo.git/git-upload-pack", fetchBody(f.tip), testAuthorization, nil)
	require.EqualValues(t, "MISS", r.Header.Get("X-GitCDN-Cache-Status"), "cache repair failed: %v", r.Header)
	responseBody(t, r)
}

func TestLocalResponseFailureFallsBackBeforeHeaders(t *testing.T) {
	f := newFixture(t)
	s, h := newCDN(t, f, func(c *config.Config) { c.MaxResponseBytes = 16 })
	// The first fetch of a repository relays the origin's pack, which no
	// limit of the node's own responses bounds. The objects are cached
	// meanwhile; the next request generates from them and fails.
	path := "/gitlab/Group/Repo.git/git-upload-pack"
	responseBody(t, postFetch(t, h.URL, path, fetchBody(f.tip), testAuthorization, nil))
	require.Eventually(t, func() bool { return s.hydrated.Load() == 1 }, 10*time.Second, 10*time.Millisecond)
	r := postFetch(t, h.URL, path, fetchBody(f.tip), testAuthorization, nil)
	require.EqualValues(t, "BYPASS", r.Header.Get("X-GitCDN-Cache-Status"), "failed local pack was committed")
	body := responseBody(t, r)
	require.EqualValues(t, 1, bytes.Count(body, []byte("packfile\n")), "fallback appended a second response")
	require.EqualValues(t, 1, s.local.Load(), "fallback appended a second response")
}

// The origin may close an idle keep-alive connection just as the node takes
// it for a passthrough — after a local attempt that took a while — and
// answer nothing. The request was read and is lost: the transport does not
// send a POST again on its own. The node holds the body of such a request
// and sends it once more.
func TestPassthroughIsSentAgainAfterALostConnection(t *testing.T) {
	f := newFixture(t)
	body := fetchBody(f.tip)
	var dropped atomic.Bool
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/git-upload-pack") {
			data, err := io.ReadAll(r.Body)
			if assert.NoError(t, err) {
				r.Body = io.NopCloser(bytes.NewReader(data))
				// The passthrough carries the client's own request; the
				// hydration and the probe carry others.
				if bytes.Equal(data, body) && dropped.CompareAndSwap(false, true) {
					conn, _, err := w.(http.Hijacker).Hijack()
					if assert.NoError(t, err) {
						assert.NoError(t, conn.Close())
						return
					}
				}
			}
		}
		f.origin.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(origin.Close)
	// Too small for any response: the local generation fails and the
	// request passes through.
	s, h := newCDN(t, f, func(c *config.Config) {
		c.Upstreams["gitlab"] = config.Upstream{URL: origin.URL + "/root"}
		c.MaxResponseBytes = 16
	})
	// The first fetch of a repository is relayed, not passed through. A
	// request of another shape fills the cache, so the one under test takes
	// the path whose failed generation passes through.
	responseBody(t, postFetch(t, h.URL, "/gitlab/Group/Repo.git/git-upload-pack", fetchBody(f.tip, "ofs-delta"), testAuthorization, nil))
	awaitHydrations(t, s, 1)
	response := postFetch(t, h.URL, "/gitlab/Group/Repo.git/git-upload-pack", body, testAuthorization, nil)
	require.EqualValues(t, "BYPASS", response.Header.Get("X-GitCDN-Cache-Status"), "a passthrough lost on its connection was not sent again")
	require.EqualValues(t, 1, bytes.Count(responseBody(t, response), []byte("packfile\n")), "the request was answered twice")
	require.True(t, dropped.Load(), "the origin never saw the passthrough")
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A request goes again for a lost connection alone, only when its body can
// be replayed, and not once its caller is gone.
func TestOnlyALostConnectionSendsTheRequestAgain(t *testing.T) {
	answer := &http.Response{StatusCode: 200, Body: http.NoBody, Header: http.Header{}}
	for _, tc := range []struct {
		name     string
		failure  error
		replay   bool
		canceled bool
		times    int
	}{
		{name: "closed before the answer", failure: io.EOF, replay: true, times: 2},
		{name: "reset before the answer", failure: fmt.Errorf("net/http: HTTP/1.x transport connection broken: %w", syscall.ECONNRESET), replay: true, times: 2},
		{name: "a body the node streams", failure: io.EOF, times: 1},
		{name: "another failure", failure: context.DeadlineExceeded, replay: true, times: 1},
		{name: "the caller is gone", failure: io.EOF, replay: true, canceled: true, times: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "http://origin/git-upload-pack", strings.NewReader("the request"))
			if tc.replay {
				request.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader("the request")), nil }
			}
			ctx, cancel := context.WithCancel(request.Context())
			defer cancel()
			if tc.canceled {
				cancel()
			}
			calls := 0
			transport := resendTransport{base: roundTripFunc(func(sent *http.Request) (*http.Response, error) {
				calls++
				data, err := io.ReadAll(sent.Body)
				require.NoError(t, err)
				// The request arrives whole every time.
				require.Equal(t, "the request", string(data))
				if calls == 1 {
					return nil, tc.failure
				}
				return answer, nil
			}), logger: testlog.New(t)}
			response, err := transport.RoundTrip(request.WithContext(ctx))
			require.Equal(t, tc.times, calls, "times the request reached the origin")
			if tc.times == 2 {
				require.NoError(t, err)
				require.Same(t, answer, response)
			} else {
				require.ErrorIs(t, err, tc.failure)
				require.Nil(t, response)
			}
		})
	}
}

func TestConcurrentMissHasOneHydration(t *testing.T) {
	f := newFixture(t)
	s, h := newCDN(t, f, nil)
	var wg sync.WaitGroup
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := postFetch(t, h.URL, "/gitlab/Group/Repo.git/git-upload-pack", fetchBody(f.tip), testAuthorization, nil)
			responseBody(t, r)
		}()
	}
	wg.Wait()
	require.EqualValues(t, 1, s.hydrated.Load(), "concurrent miss: hydration=%d local=%d", s.hydrated.Load(), s.local.Load())
	require.EqualValues(t, 6, s.local.Load(), "concurrent miss: hydration=%d local=%d", s.hydrated.Load(), s.local.Load())
}

// An origin that answers the probe with 200 but not a Git advertisement
// authorizes nothing: cached objects are not served, and the fetch itself
// passes through to that origin instead of failing with 502 — the same
// client reaches the same origin directly.
func TestInvalidProbeCannotServeCache(t *testing.T) {
	f := newFixture(t)
	s, h := newCDN(t, f, nil)
	responseBody(t, postFetch(t, h.URL, "/gitlab/Group/Repo.git/git-upload-pack", fetchBody(f.tip), testAuthorization, nil))
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		io.WriteString(w, "<html>sign in</html>")
	}))
	defer bad.Close()
	u, _ := url.Parse(bad.URL)
	s.upstreams["gitlab"] = u
	r := postFetch(t, h.URL, "/gitlab/Group/Repo.git/git-upload-pack", fetchBody(f.tip), testAuthorization, nil)
	require.EqualValues(t, 200, r.StatusCode, "HTML 200 answer to the probe did not pass through: %d", r.StatusCode)
	require.EqualValues(t, "BYPASS", r.Header.Get("X-GitCDN-Cache-Status"), "unparseable authorization allowed a cached response")
	require.Equal(t, "<html>sign in</html>", string(responseBody(t, r)))
	require.EqualValues(t, 1, s.local.Load(), "cached data was served without an authorization snapshot")
}

// An advertisement the parser cannot read — here an attribute from a newer
// protocol — and one larger than max_refs_bytes both send the fetch
// upstream instead of answering 502.
func TestUnusableProbeAdvertisementPassesThrough(t *testing.T) {
	injectAttribute := func(f *fixture) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("User-Agent") != "git-cdn/0.1" {
				f.origin.Config.Handler.ServeHTTP(w, r)
				return
			}
			recorded := httptest.NewRecorder()
			f.origin.Config.Handler.ServeHTTP(recorded, r)
			packets, err := protocol.Decode(recorded.Body.Bytes())
			require.NoError(t, err)
			var body []byte
			for _, packet := range packets {
				if packet.Control != -1 {
					body = append(body, []byte(fmt.Sprintf("%04x", packet.Control))...)
					continue
				}
				if strings.Contains(string(packet.Data), " HEAD ") {
					packet.Data = []byte(strings.TrimSuffix(string(packet.Data), "\n") + " future-attribute:1\n")
				}
				body = append(body, protocol.Encode(string(packet.Data))...)
			}
			for name, values := range recorded.Header() {
				w.Header()[name] = values
			}
			w.WriteHeader(recorded.Code)
			w.Write(body)
		}
	}
	for _, test := range []struct {
		name   string
		modify func(*testing.T, *fixture, *config.Config)
	}{
		{"unknown attribute", func(t *testing.T, f *fixture, c *config.Config) {
			wrapped := httptest.NewServer(injectAttribute(f))
			t.Cleanup(wrapped.Close)
			c.Upstreams["gitlab"] = config.Upstream{URL: wrapped.URL + "/root"}
		}},
		{"oversized", func(t *testing.T, f *fixture, c *config.Config) { c.MaxRefsBytes = 48 }},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newFixture(t)
			_, h := newCDN(t, f, func(c *config.Config) { test.modify(t, f, c) })
			r := postFetch(t, h.URL, "/gitlab/Group/Repo.git/git-upload-pack", fetchBody(f.tip), testAuthorization, nil)
			require.EqualValues(t, 200, r.StatusCode, "unusable advertisement did not pass through: %d", r.StatusCode)
			require.EqualValues(t, "BYPASS", r.Header.Get("X-GitCDN-Cache-Status"))
			require.Contains(t, string(responseBody(t, r)), "packfile\n")
		})
	}
}

func TestNoCredentialsInPersistentCache(t *testing.T) {
	f := newFixture(t)
	s, h := newCDN(t, f, nil)
	responseBody(t, postFetch(t, h.URL, "/gitlab/Group/Repo.git/git-upload-pack", fetchBody(f.tip), testAuthorization, nil))
	decoded, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(testAuthorization, "Basic "))
	awaitPublishedPacks(t, s.store.Root)
	err := walkStore(s.store.Root, func(path string, e os.DirEntry) error {
		if e.IsDir() {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if bytes.Contains(b, []byte(testAuthorization)) || bytes.Contains(b, decoded) {
			return fmt.Errorf("credentials persisted in %s", path)
		}
		return nil
	})
	require.NoError(t, err)
}

func TestMissingBlobIsRepairedWhenCommitStillExists(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("hydrate publish renames hit Windows handle sharing quirks; covered on Linux and macOS")
	}
	f := newFixture(t)
	// Runs with the response pack cache off; see TestCorruptCacheRepairsFromOrigin.
	s, h := newCDN(t, f, func(c *config.Config) { c.MaxPackCacheBytes = -1 })
	responseBody(t, postFetch(t, h.URL, "/gitlab/Group/Repo.git/git-upload-pack", fetchBody(f.tip), testAuthorization, nil))
	awaitHydrations(t, s, 1)
	var repo string
	var pack []byte
	err := filepath.WalkDir(filepath.Join(s.store.Root, "repos"), func(path string, e os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if strings.HasSuffix(path, ".pack") {
			repo = filepath.Dir(filepath.Dir(filepath.Dir(path)))
			pack, err = os.ReadFile(path)
			if err != nil {
				return err
			}
			if err = os.Remove(path); err != nil {
				return err
			}
			return os.Remove(strings.TrimSuffix(path, ".pack") + ".idx")
		}
		return nil
	})
	require.NoError(t, err)
	require.NotEqualValues(t, 0, len(pack), "no cached pack")
	cmd := exec.Command("git", "unpack-objects", "-r")
	cmd.Dir = repo
	cmd.Env = nativegit.Environment(nil)
	cmd.Stdin = bytes.NewReader(pack)
	{
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "unpack: %v %s", err, out)
	}
	blob := testGit(t, repo, "rev-parse", f.tip+":file.txt")
	require.NoError(t, os.Remove(filepath.Join(repo, "objects", blob[:2], blob[2:])))
	require.EqualValues(t, "commit", testGit(t, repo, "cat-file", "-t", f.tip), "wanted commit unexpectedly missing")
	r := postFetch(t, h.URL, "/gitlab/Group/Repo.git/git-upload-pack", fetchBody(f.tip), testAuthorization, nil)
	require.EqualValues(t, "MISS", r.Header.Get("X-GitCDN-Cache-Status"), "missing blob was not repaired: %v", r.Header)
	responseBody(t, r)
}

func TestRepositoryIsolationWithIdenticalObjects(t *testing.T) {
	f := newFixture(t)
	other := filepath.Join(filepath.Dir(filepath.Dir(f.repo)), "Other", "Repo.git")
	require.NoError(t, os.MkdirAll(filepath.Dir(other), 0700))
	testGit(t, "", "clone", "--quiet", "--bare", f.repo, other)
	s, h := newCDN(t, f, nil)
	for _, path := range []string{"Group/Repo.git", "Other/Repo.git"} {
		r := postFetch(t, h.URL, "/gitlab/"+path+"/git-upload-pack", fetchBody(f.tip), testAuthorization, nil)
		require.EqualValues(t, "MISS", r.Header.Get("X-GitCDN-Cache-Status"), "different repositories shared cache")
		responseBody(t, r)
	}
	awaitHydrations(t, s, 2)
}

// The origin has fetch_timeout to start answering a relayed first fetch.
// One that does not is let go: the request passes through at once, the
// scope backs off, and the next request does not wait for the origin again.
// The stall is on the node's own request, which a cancellation ends on
// every platform.
func TestHydrationTimeoutFallsBack(t *testing.T) {
	f := newFixture(t)
	var stalled atomic.Int64
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" && r.Header.Get("User-Agent") == userAgent {
			// The node's own POSTs are the refs probe and the relay; the
			// relay is the one asking for a fetch.
			body, err := io.ReadAll(r.Body)
			if err == nil && bytes.HasPrefix(body, protocol.Encode("command=fetch\n")) {
				stalled.Add(1)
				<-r.Context().Done()
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
		}
		f.origin.Config.Handler.ServeHTTP(w, r)
	}))
	defer origin.Close()
	s, h := newCDN(t, f, func(c *config.Config) {
		c.FetchTimeout = "200ms"
		c.Upstreams["gitlab"] = config.Upstream{URL: origin.URL + "/root"}
	})
	started := time.Now()
	r := postFetch(t, h.URL, "/gitlab/Group/Repo.git/git-upload-pack", fetchBody(f.tip), testAuthorization, nil)
	require.EqualValues(t, "BYPASS", r.Header.Get("X-GitCDN-Cache-Status"), "hydration timeout did not promptly fall back")
	require.False(t, time.Since(started) > 3*time.Second, "hydration timeout did not promptly fall back")
	responseBody(t, r)
	entries, err := os.ReadDir(s.store.Tmp)
	require.NoError(t, err, "failed hydration retained staging data: %v %v", entries, err)
	require.Len(t, entries, 0, "failed hydration retained staging data: %v %v", entries, err)
	second := postFetch(t, h.URL, "/gitlab/Group/Repo.git/git-upload-pack", fetchBody(f.tip), testAuthorization, nil)
	require.EqualValues(t, "BYPASS", second.Header.Get("X-GitCDN-Cache-Status"), "the scope did not back off after the timeout")
	responseBody(t, second)
	require.EqualValues(t, 1, stalled.Load(), "the backed-off scope waited for the origin again")
}

func TestMalformedAndOversizedFetchCannotStartGit(t *testing.T) {
	f := newFixture(t)
	s, h := newCDN(t, f, func(c *config.Config) { c.MaxRequestBytes = 128 })
	for _, test := range []struct {
		body   []byte
		status int
	}{{[]byte("ffff"), 400}, {bytes.Repeat([]byte("x"), 129), 413}} {
		r := postFetch(t, h.URL, "/gitlab/Group/Repo.git/git-upload-pack", test.body, testAuthorization, nil)
		io.Copy(io.Discard, r.Body)
		r.Body.Close()
		require.EqualValues(t, test.status, r.StatusCode, "status=%d want=%d", r.StatusCode, test.status)
	}
	require.EqualValues(t, 0, f.probes.Load(), "malformed input started upstream/local Git processing")
	require.EqualValues(t, 0, s.local.Load(), "malformed input started upstream/local Git processing")
}

func TestCacheDirectoryCannotBeSharedByProcesses(t *testing.T) {
	f := newFixture(t)
	s, _ := newCDN(t, f, nil)
	_, err := New(s.config, nil)
	require.Error(t, err, "second server acquired an active cache directory")
}

func TestRepositoryLRUEvictsAndRefetches(t *testing.T) {
	f := newFixture(t)
	for _, name := range []string{"Other", "Third"} {
		path := filepath.Join(filepath.Dir(filepath.Dir(f.repo)), name, "Repo.git")
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
		testGit(t, "", "clone", "--quiet", "--bare", f.repo, path)
	}
	s, h := newCDN(t, f, nil)
	request := func(group, expected string) {
		t.Helper()
		r := postFetch(t, h.URL, "/gitlab/"+group+"/Repo.git/git-upload-pack", fetchBody(f.tip), testAuthorization, nil)
		require.EqualValues(t, expected, r.Header.Get("X-GitCDN-Cache-Status"), "%s expected %s: %v", group, expected, r.Header)
		responseBody(t, r)
	}
	request("Group", "MISS")
	awaitHydrations(t, s, 1)
	firstSize := s.store.Stats().Bytes
	// Measure the fixture first, then use a separate store that fits two
	// scopes and no third.
	s, h = newCDN(t, f, func(c *config.Config) { c.MaxCacheBytes = firstSize*2 + firstSize/2 })
	request("Group", "MISS")
	awaitHydrations(t, s, 1)
	request("Other", "MISS")
	awaitHydrations(t, s, 2)
	request("Group", "HIT")
	request("Third", "MISS")
	awaitHydrations(t, s, 3)
	stats := s.store.Stats()
	require.EqualValues(t, 1, stats.Evictions, "LRU did not stay within limit: %+v", stats)
	require.False(t, stats.Bytes > stats.MaxBytes, "LRU did not stay within limit: %+v", stats)
	request("Other", "MISS")
	awaitHydrations(t, s, 4)
	request("Other", "HIT")
	require.EqualValues(t, 2, s.store.Stats().Evictions, "evicted repository was not fetched again")
}

func TestOversizedRepositoryFallsBackWithoutPublishing(t *testing.T) {
	f := newFixture(t)
	s, h := newCDN(t, f, func(c *config.Config) { c.MaxCacheBytes = 1 })
	// The first fetch is relayed whatever the cache can hold. The cache
	// that cannot take the repository publishes nothing and backs off, and
	// the next request falls through to the origin.
	first := postFetch(t, h.URL, "/gitlab/Group/Repo.git/git-upload-pack", fetchBody(f.tip), testAuthorization, nil)
	require.EqualValues(t, "MISS", first.Header.Get("X-GitCDN-Cache-Status"))
	require.True(t, bytes.Contains(responseBody(t, first), []byte("packfile\n")), "the relay did not return a valid pack")
	r := postFetch(t, h.URL, "/gitlab/Group/Repo.git/git-upload-pack", fetchBody(f.tip), testAuthorization, nil)
	require.EqualValues(t, "BYPASS", r.Header.Get("X-GitCDN-Cache-Status"), "oversized repository did not fall back")
	require.True(t, bytes.Contains(responseBody(t, r), []byte("packfile\n")), "fallback did not return a valid pack")
	require.EqualValues(t, 0, s.store.Stats().Bytes, "oversized repository entered persistent cache")
	require.EqualValues(t, 0, s.store.Stats().ReservedBytes, "oversized repository entered persistent cache")
}
