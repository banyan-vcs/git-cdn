package server

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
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

const testAuthorization = "Basic dGVzdDp0b2tlbg=="

func testGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	return testGitEnv(t, dir, nil, args...)
}

// testGitEnv is testGit with extra environment, for what no command line
// sets: the dates of a commit, which Git's negotiation orders by.
func testGitEnv(t *testing.T, dir string, extra map[string]string, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	setting := map[string]string{
		"GIT_AUTHOR_NAME": "CDN Test", "GIT_AUTHOR_EMAIL": "test@example.invalid",
		"GIT_COMMITTER_NAME": "CDN Test", "GIT_COMMITTER_EMAIL": "test@example.invalid",
		"GIT_CONFIG_COUNT": "2", "GIT_CONFIG_KEY_0": "http.extraHeader", "GIT_CONFIG_VALUE_0": "Authorization: " + testAuthorization,
		"GIT_CONFIG_KEY_1": "protocol.version", "GIT_CONFIG_VALUE_1": "2",
	}
	for key, value := range extra {
		setting[key] = value
	}
	env := nativegit.Environment(setting)
	// This helper emulates clients and origin tooling, not the service: lazy
	// fetching stays enabled so partial clones can fetch missing objects.
	filtered := env[:0]
	for _, entry := range env {
		if !strings.HasPrefix(entry, "GIT_NO_LAZY_FETCH=") {
			filtered = append(filtered, entry)
		}
	}
	cmd.Env = filtered
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v: %v\n%s", args, err, out)
	return strings.TrimSpace(string(out))
}

type fixture struct {
	work   string
	repo   string
	tip    string
	origin *httptest.Server
	denied atomic.Bool
	// denyFetches refuses the fetch command alone: the refs probe still
	// answers, as an origin does whose token lost its read permission.
	denyFetches atomic.Bool
	attempts    atomic.Int64
	fetches     atomic.Int64
	probes      atomic.Int64
	// delay holds each authenticated origin request before it is answered,
	// widening the in-flight window that concurrent tests must overlap
	// deterministically on slow runners.
	delay atomic.Int64 // nanoseconds
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{}
	root := t.TempDir()
	f.work, f.repo = filepath.Join(root, "work"), filepath.Join(root, "Group", "Repo.git")
	testGit(t, "", "init", "--quiet", "--initial-branch=main", f.work)
	f.commit(t, "initial")
	testGit(t, f.work, "tag", "-a", "v1", "-m", "first release")
	require.NoError(t, os.MkdirAll(filepath.Dir(f.repo), 0700))
	testGit(t, "", "clone", "--quiet", "--bare", f.work, f.repo)
	testGit(t, f.repo, "config", "uploadpack.allowFilter", "true")
	// GitHub allows fetching unadvertised objects, which partial clones rely
	// on for lazy blob reads routed through the proxy path.
	testGit(t, f.repo, "config", "uploadpack.allowAnySHA1InWant", "true")
	f.origin = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/root/") {
			http.NotFound(w, r)
			return
		}
		f.attempts.Add(1)
		if f.denied.Load() || (r.Header.Get("Authorization") != testAuthorization && r.Header.Get("Authorization") != "Bearer second-user") {
			w.Header().Set("WWW-Authenticate", `Basic realm="Origin"`)
			w.WriteHeader(http.StatusUnauthorized)
			io.WriteString(w, "authentication required")
			return
		}
		if d := f.delay.Load(); d > 0 {
			time.Sleep(time.Duration(d))
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			assert.NoError(t, err)
			http.Error(w, "read error", 500)
			return
		}
		if r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/git-upload-pack") {
			decoded, err := decodeBody(body, r.Header.Get("Content-Encoding"), 8<<20)
			if err != nil {
				assert.NoError(t, err)
				http.Error(w, "encoding error", 400)
				return
			}
			body = decoded
			parsed, err := protocol.ParseFetch(body)
			if err == nil && parsed.Command == "fetch" {
				f.fetches.Add(1)
				if f.denyFetches.Load() {
					w.Header().Set("WWW-Authenticate", `Basic realm="Origin"`)
					w.WriteHeader(http.StatusUnauthorized)
					io.WriteString(w, "fetch refused")
					return
				}
			}
			if err == nil && parsed.Command == "ls-refs" {
				f.probes.Add(1)
			}
		}
		cmd := exec.CommandContext(r.Context(), "git", "http-backend")
		cmd.Env = nativegit.Environment(map[string]string{
			"GIT_PROJECT_ROOT": root, "GIT_HTTP_EXPORT_ALL": "1",
			"PATH_INFO":      strings.TrimPrefix(r.URL.Path, "/root"),
			"REQUEST_METHOD": r.Method, "QUERY_STRING": r.URL.RawQuery,
			"CONTENT_TYPE": r.Header.Get("Content-Type"), "CONTENT_LENGTH": strconv.Itoa(len(body)),
			"SERVER_PROTOCOL": "HTTP/1.1", "REMOTE_USER": "test",
			"HTTP_GIT_PROTOCOL": r.Header.Get("Git-Protocol"),
		})
		cmd.Stdin = bytes.NewReader(body)
		var out, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &stderr
		if err := cmd.Run(); err != nil {
			assert.Fail(t, "test failed", "http-backend: %v: %s", err, stderr.String())
			http.Error(w, "backend failure", 500)
			return
		}
		reader := bufio.NewReader(&out)
		headers, err := textproto.NewReader(reader).ReadMIMEHeader()
		if err != nil {
			assert.NoError(t, err)
			http.Error(w, "bad CGI headers", 500)
			return
		}
		status := 200
		if h := headers.Get("Status"); h != "" {
			status, _ = strconv.Atoi(strings.Fields(h)[0])
			headers.Del("Status")
		}
		for name, values := range headers {
			for _, value := range values {
				w.Header().Add(name, value)
			}
		}
		w.WriteHeader(status)
		io.Copy(w, reader)
	}))
	t.Cleanup(f.origin.Close)
	return f
}

func (f *fixture) commit(t *testing.T, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(f.work, "file.txt"), []byte(content+"\n"), 0600))
	testGit(t, f.work, "add", "file.txt")
	testGit(t, f.work, "commit", "--quiet", "-m", content)
	f.tip = testGit(t, f.work, "rev-parse", "HEAD")
}

// awaitHydrations waits for the streams that answered the first fetches of
// the repositories to have published their packs: the first fetch of a
// repository is relayed, and the cache fills behind the response.
func awaitHydrations(t *testing.T, s *Server, count uint64) {
	t.Helper()
	require.Eventually(t, func() bool { return s.hydrated.Load() == count }, 15*time.Second, 10*time.Millisecond,
		"hydrations: %d, wanted %d", s.hydrated.Load(), count)
}

// awaitPackStores waits for the responses kept for reuse to reach count:
// one relayed is kept by the worker behind the response.
func awaitPackStores(t *testing.T, s *Server, count uint64) {
	t.Helper()
	require.Eventually(t, func() bool { return s.packStores.Load() == count }, 15*time.Second, 10*time.Millisecond,
		"responses kept: %d, wanted %d", s.packStores.Load(), count)
}

func newCDN(t *testing.T, f *fixture, modify func(*config.Config)) (*Server, *httptest.Server) {
	return newCDNWithLogger(t, f, modify, testlog.New(t))
}

func newCDNWithLogger(t *testing.T, f *fixture, modify func(*config.Config), logger *slog.Logger) (*Server, *httptest.Server) {
	t.Helper()
	c := config.Config{CacheDir: t.TempDir(), AllowSharedCredentialHost: true, Upstreams: map[string]config.Upstream{"gitlab": {URL: f.origin.URL + "/root"}}}
	if modify != nil {
		modify(&c)
	}
	s, err := New(c, logger)
	require.NoError(t, err)
	h := httptest.NewServer(s)
	t.Cleanup(func() { h.Close(); s.Close() })
	return s, h
}

func fetchBody(oid string, args ...string) []byte {
	var b bytes.Buffer
	b.Write(protocol.Encode("command=fetch\n"))
	b.WriteString("0001")
	b.Write(protocol.Encode("want " + oid + "\n"))
	for _, arg := range args {
		b.Write(protocol.Encode(arg + "\n"))
	}
	b.Write(protocol.Encode("done\n"))
	b.WriteString("0000")
	return b.Bytes()
}

func postFetch(t *testing.T, base, path string, body []byte, authorization string, extras http.Header) *http.Response {
	t.Helper()
	r, err := http.NewRequest("POST", base+path, bytes.NewReader(body))
	require.NoError(t, err)
	r.Header.Set("Authorization", authorization)
	r.Header.Set("Git-Protocol", "version=2")
	r.Header.Set("Content-Type", "application/x-git-upload-pack-request")
	for name, values := range extras {
		r.Header[name] = values
	}
	response, err := http.DefaultClient.Do(r)
	require.NoError(t, err)
	t.Cleanup(func() { response.Body.Close() })
	return response
}

func responseBody(t *testing.T, r *http.Response) []byte {
	t.Helper()
	body, err := io.ReadAll(r.Body)
	require.NoError(t, err)
	r.Body.Close()
	require.EqualValues(t, 200, r.StatusCode, "status %d: %s", r.StatusCode, body)
	return body
}

// walkStore walks the store of a running node for a test's inspection. The
// node moves its own files, so one listed a moment ago can be gone by the
// time the walk opens it; that one is skipped. On Windows a file being
// renamed refuses concurrent opens for an instant, and the open is repeated
// then. The refusal is error 32, which the syscall package names on Windows
// only.
func walkStore(root string, visit func(path string, entry os.DirEntry) error) error {
	return filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err == nil {
			err = retryWhileRenamed(func() error { return visit(path, entry) })
		}
		if os.IsNotExist(err) {
			return nil
		}
		return err
	})
}

func retryWhileRenamed(what func() error) error {
	for attempt := 0; ; attempt++ {
		err := what()
		if err == nil || attempt == 20 || !(runtime.GOOS == "windows" && errors.Is(err, syscall.Errno(32))) {
			return err
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// awaitPublishedPacks waits for the flush that publishes the response packs
// stored so far. Until it ran an entry lives under the staging suffix, and
// a walk begun right after a request meets its rename.
func awaitPublishedPacks(t *testing.T, root string) {
	t.Helper()
	require.Eventually(t, func() bool {
		pending := false
		_ = walkStore(root, func(_ string, entry os.DirEntry) error {
			pending = pending || strings.HasSuffix(entry.Name(), ".staging")
			return nil
		})
		return !pending
	}, 10*time.Second, 5*time.Millisecond)
}

func TestRetryWhileRenamed(t *testing.T) {
	calls := 0
	require.NoError(t, retryWhileRenamed(func() error { calls++; return nil }))
	require.Equal(t, 1, calls)
	calls = 0
	unrelated := errors.New("disk on fire")
	require.ErrorIs(t, retryWhileRenamed(func() error { calls++; return unrelated }), unrelated)
	require.Equal(t, 1, calls, "an unrelated error was retried")
	// Elsewhere 32 is another errno and is not retried either.
	want := 1
	if runtime.GOOS == "windows" {
		want = 21
	}
	calls = 0
	refused := fmt.Errorf("open pack: %w", syscall.Errno(32))
	require.ErrorIs(t, retryWhileRenamed(func() error { calls++; return refused }), refused)
	require.Equal(t, want, calls)
}

func newYAMLCDN(t *testing.T, body string) (*Server, *httptest.Server) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	body += fmt.Sprintf("\nallow_shared_credential_host: true\ncache_dir: %q\n", t.TempDir())
	require.NoError(t, os.WriteFile(path, []byte(body), 0600))
	c, err := config.Load(path)
	require.NoError(t, err)
	s, err := New(c, testlog.New(t))
	require.NoError(t, err)
	h := httptest.NewServer(s)
	t.Cleanup(func() { h.Close(); s.Close() })
	return s, h
}
