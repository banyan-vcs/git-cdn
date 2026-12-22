package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"gitlab.com/banyan-vcs/git-cdn/internal/buildinfo"
	"gitlab.com/banyan-vcs/git-cdn/internal/config"
	"gitlab.com/banyan-vcs/git-cdn/internal/testlog"
)

func adminJSON(t *testing.T, method, url string) (int, map[string]any) {
	t.Helper()
	r, err := http.NewRequest(method, url, nil)
	require.NoError(t, err)
	if method != http.MethodGet && method != http.MethodHead {
		r.Header.Set(AdminHeader, "1")
	}
	response, err := http.DefaultClient.Do(r)
	require.NoError(t, err)
	t.Cleanup(func() { response.Body.Close() })
	var body map[string]any
	require.NoError(t, json.NewDecoder(response.Body).Decode(&body))
	return response.StatusCode, body
}

func changeFields(list any) []string {
	entries, _ := list.([]any)
	fields := make([]string, 0, len(entries))
	for _, entry := range entries {
		if change, ok := entry.(map[string]any); ok {
			fields = append(fields, change["field"].(string))
		}
	}
	return fields
}

// fields names the settings in a change list returned by ApplyConfig.
func fields(changes []ConfigChange) []string {
	names := make([]string, 0, len(changes))
	for _, change := range changes {
		names = append(names, change.Field)
	}
	return names
}

func TestAdminStatusAndScopesReportLiveState(t *testing.T) {
	f := newFixture(t)
	s, h := newCDN(t, f, nil)
	admin := httptest.NewServer(s.AdminHandler())
	t.Cleanup(admin.Close)

	// One local fetch seeds a scope so the reported numbers are not all zero.
	// The first fetch of a repository is relayed, and the cache fills behind it.
	r := postFetch(t, h.URL, "/gitlab/Group/Repo.git/git-upload-pack", fetchBody(f.tip), testAuthorization, nil)
	require.EqualValues(t, "MISS", r.Header.Get("X-GitCDN-Cache-Status"))
	responseBody(t, r)
	require.Eventually(t, func() bool { return s.hydrated.Load() == 1 }, 10*time.Second, 10*time.Millisecond)

	status, body := adminJSON(t, http.MethodGet, admin.URL+"/status")
	require.EqualValues(t, http.StatusOK, status)
	require.Equal(t, "ok", body["status"])
	require.Equal(t, buildinfo.Version, body["version"])
	require.Equal(t, "multi", body["mode"])
	require.EqualValues(t, 0, body["active_ssh_sessions"])
	cache, ok := body["cache"].(map[string]any)
	require.True(t, ok, "cache section missing: %v", body)
	require.EqualValues(t, 1, cache["entries"])
	require.Positive(t, cache["bytes"])
	require.Positive(t, cache["max_bytes"])
	require.NotNil(t, body["disk_free_bytes"])
	require.EqualValues(t, 0, body["min_free_disk_bytes"], "the status leaves out the disk floor")
	totals, ok := body["totals"].(map[string]any)
	require.True(t, ok, "totals section missing: %v", body)
	require.EqualValues(t, 1, totals["local_requests"])
	// Without configured groups the Git processes are not confined, and
	// the status says so rather than leaving the section out.
	cgroups, ok := body["cgroup"].(map[string]any)
	require.True(t, ok, "cgroup section missing: %v", body)
	require.Equal(t, false, cgroups["enabled"])
	require.EqualValues(t, 0, cgroups["memory_kills"])

	// Scopes list the cached repository under its site, keyed by the
	// directory hash and never by a repository name.
	_, body = adminJSON(t, http.MethodGet, admin.URL+"/scopes")
	scopes, ok := body["scopes"].([]any)
	require.True(t, ok, "scopes list missing: %v", body)
	require.Len(t, scopes, 1)
	one, ok := scopes[0].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "gitlab", one["site"])
	require.Regexp(t, "^[0-9a-f]{64}$", one["scope"])
	require.Positive(t, one["bytes"])
	require.NotEmpty(t, one["last_access"])
}

func TestDrainStopsAdmissionOnBothEndsOfHealthz(t *testing.T) {
	f := newFixture(t)
	s, h := newCDN(t, f, nil)
	require.False(t, s.Draining())
	admin := httptest.NewServer(s.AdminHandler())
	t.Cleanup(admin.Close)

	status, body := adminJSON(t, http.MethodPost, admin.URL+"/drain")
	require.EqualValues(t, http.StatusOK, status)
	require.Equal(t, "draining", body["status"])
	require.True(t, s.Draining())

	// The health probe reports the drain so load balancers stop routing
	// here, and new git work is refused before admission.
	health, err := http.Get(h.URL + "/healthz")
	require.NoError(t, err)
	health.Body.Close()
	require.EqualValues(t, http.StatusServiceUnavailable, health.StatusCode)

	git, err := http.Get(h.URL + "/gitlab/Group/Repo.git/info/refs?service=git-upload-pack")
	require.NoError(t, err)
	git.Body.Close()
	require.EqualValues(t, http.StatusServiceUnavailable, git.StatusCode)

	// Metrics keep answering through a drain; operators watch them while
	// the node empties.
	metrics, err := http.Get(h.URL + "/metrics")
	require.NoError(t, err)
	metrics.Body.Close()
	require.EqualValues(t, http.StatusOK, metrics.StatusCode)

	status, body = adminJSON(t, http.MethodPost, admin.URL+"/undrain")
	require.EqualValues(t, http.StatusOK, status)
	require.Equal(t, "ok", body["status"])
	require.False(t, s.Draining())
	health, err = http.Get(h.URL + "/healthz")
	require.NoError(t, err)
	health.Body.Close()
	require.EqualValues(t, http.StatusOK, health.StatusCode)
}

func TestReloadAppliesLimitsAndReportsRestartFields(t *testing.T) {
	f := newFixture(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	write := func(maxCache int64, listen string) {
		body := fmt.Sprintf("mode: multi\nlisten: %s\ncache_dir: %q\nmax_cache_bytes: %d\nupstreams:\n  gitlab:\n    url: %q\n",
			listen, filepath.Join(dir, "caches"), maxCache, f.origin.URL+"/root")
		require.NoError(t, os.WriteFile(path, []byte(body), 0600))
	}
	write(1<<30, "127.0.0.1:0")
	c, err := config.Load(path)
	require.NoError(t, err)
	s, err := New(c, testlog.New(t))
	require.NoError(t, err)
	t.Cleanup(func() { s.Close() })
	s.SetConfigPath(path)
	admin := httptest.NewServer(s.AdminHandler())
	t.Cleanup(admin.Close)

	// One edit that moves a reloadable field and a restart field applies
	// the former and reports the latter by name.
	write(512<<20, "127.0.0.1:18085")
	status, body := adminJSON(t, http.MethodPost, admin.URL+"/reload")
	require.EqualValues(t, http.StatusOK, status)
	require.EqualValues(t, 512<<20, s.store.Stats().MaxBytes)
	require.Contains(t, changeFields(body["applied"]), "max_cache_bytes")
	require.Contains(t, changeFields(body["restart_required"]), "listen")

	// Reloading the same file again observes no new change: applied is
	// empty, and the restart list keeps reporting the pending difference
	// between the running node and the file until a restart.
	status, body = adminJSON(t, http.MethodPost, admin.URL+"/reload")
	require.EqualValues(t, http.StatusOK, status)
	require.Empty(t, changeFields(body["applied"]))
	require.Equal(t, []string{"listen"}, changeFields(body["restart_required"]))

	// A file that no longer validates is refused whole; the running limits
	// are untouched.
	require.NoError(t, os.WriteFile(path, []byte("listen: 127.0.0.1:0\nbogus_field: yes\n"), 0600))
	status, body = adminJSON(t, http.MethodPost, admin.URL+"/reload")
	require.EqualValues(t, http.StatusBadRequest, status)
	require.Contains(t, fmt.Sprint(body["error"]), "bogus_field")
	require.EqualValues(t, 512<<20, s.store.Stats().MaxBytes)
}

func TestAdminRejectsNonLoopbackHostAndCrossOrigin(t *testing.T) {
	f := newFixture(t)
	s, _ := newCDN(t, f, nil)
	admin := httptest.NewServer(s.AdminHandler())
	t.Cleanup(admin.Close)

	req, err := http.NewRequest(http.MethodGet, admin.URL+"/status", nil)
	require.NoError(t, err)
	req.Host = "evil.example:8081"
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	resp.Body.Close()
	require.EqualValues(t, http.StatusForbidden, resp.StatusCode)

	req, err = http.NewRequest(http.MethodPost, admin.URL+"/drain", nil)
	require.NoError(t, err)
	req.Header.Set("Origin", "https://evil.example")
	req.Header.Set(AdminHeader, "1")
	resp, err = http.DefaultClient.Do(req)
	require.NoError(t, err)
	resp.Body.Close()
	require.EqualValues(t, http.StatusForbidden, resp.StatusCode)
	require.False(t, s.Draining())

	req, err = http.NewRequest(http.MethodPost, admin.URL+"/drain", nil)
	require.NoError(t, err)
	resp, err = http.DefaultClient.Do(req)
	require.NoError(t, err)
	resp.Body.Close()
	require.EqualValues(t, http.StatusForbidden, resp.StatusCode)
	require.False(t, s.Draining())
}

func TestReloadReportAndLiveEffects(t *testing.T) {
	f := newFixture(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	write := func(extra string) {
		body := fmt.Sprintf("mode: multi\nlisten: 127.0.0.1:0\ncache_dir: %q\nauth_headers:\n  - x-custom\n  - authorization\n%supstreams:\n  gitlab:\n    url: %q\n",
			filepath.Join(dir, "caches"), extra, f.origin.URL+"/root")
		require.NoError(t, os.WriteFile(path, []byte(body), 0600))
	}
	write("")
	c, err := config.Load(path)
	require.NoError(t, err)
	s, err := New(c, testlog.New(t))
	require.NoError(t, err)
	t.Cleanup(func() { s.Close() })
	s.SetConfigPath(path)
	admin := httptest.NewServer(s.AdminHandler())
	t.Cleanup(admin.Close)

	// Changing only the rate does not emit a ghost max_concurrent_requests
	// entry, and unsorted/lowercase auth_headers does not trigger a false
	// restart_required entry.
	write("max_requests_per_second: 12\nmax_temp_response_bytes: 33554432\nauth_probe_cache_ttl: 2s\n")
	status, body := adminJSON(t, http.MethodPost, admin.URL+"/reload")
	require.EqualValues(t, http.StatusOK, status)
	applied := changeFields(body["applied"])
	require.Contains(t, applied, "max_requests_per_second")
	require.NotContains(t, applied, "max_concurrent_requests")
	require.Empty(t, changeFields(body["restart_required"]))

	// Reloading auth_probe_cache_ttl from 0 to positive starts the janitor.
	s.probes.mu.Lock()
	janitorRunning := s.probes.stop != nil
	s.probes.mu.Unlock()
	require.True(t, janitorRunning)

	// Metrics reflect the reloaded temp response ceiling.
	rec := httptest.NewRecorder()
	s.writeMetrics(rec)
	require.Contains(t, rec.Body.String(), "gitcdn_temp_response_max_bytes 33554432\n")
}

// newReloadableCDN starts a node from a YAML file on disk and returns the
// node, its admin endpoint and the writer that edits the file.
func newReloadableCDN(t *testing.T, f *fixture, extra string) (*Server, string, func(string)) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	write := func(extra string) {
		body := fmt.Sprintf("mode: multi\nlisten: 127.0.0.1:0\ncache_dir: %q\n%supstreams:\n  gitlab:\n    url: %q\n",
			filepath.Join(dir, "caches"), extra, f.origin.URL+"/root")
		require.NoError(t, os.WriteFile(path, []byte(body), 0600))
	}
	write(extra)
	c, err := config.Load(path)
	require.NoError(t, err)
	s, err := New(c, testlog.New(t))
	require.NoError(t, err)
	t.Cleanup(func() { s.Close() })
	s.SetConfigPath(path)
	admin := httptest.NewServer(s.AdminHandler())
	t.Cleanup(admin.Close)
	return s, admin.URL + "/reload", write
}

// reloadNode reloads the node and returns the applied and restart-required
// field names, with the note on the first restart-required entry.
func reloadNode(t *testing.T, url string) (applied, restart []string, note string) {
	t.Helper()
	status, body := adminJSON(t, http.MethodPost, url)
	require.EqualValues(t, http.StatusOK, status, "%v", body)
	entries, _ := body["restart_required"].([]any)
	for _, entry := range entries {
		if change, ok := entry.(map[string]any); ok {
			note, _ = change["note"].(string)
		}
	}
	return changeFields(body["applied"]), changeFields(body["restart_required"]), note
}

// The origin pools follow the reload: the response-header wait that
// upstream_timeout sets and the per-host connection cap that
// max_concurrent_requests sets reach the origin connections, not only the
// request contexts. What the restart still has to complete is named.
func TestReloadRebuildsTheOriginPools(t *testing.T) {
	f := newFixture(t)
	s, reload, write := newReloadableCDN(t, f, "upstream_timeout: 10s\nmax_concurrent_requests: 8\n")

	// Below the floor, upstream_timeout does not shorten the wait for a
	// passthrough stream's response headers.
	before := s.pools.Load()
	require.Equal(t, responseHeaderFloor, before.headerTimeout)
	require.Equal(t, 8, before.transport.MaxConnsPerHost)

	write("upstream_timeout: 50s\nmax_concurrent_requests: 16\n")
	applied, restart, note := reloadNode(t, reload)
	require.Subset(t, applied, []string{"upstream_timeout", "max_concurrent_requests"})
	after := s.pools.Load()
	require.NotSame(t, before, after, "the origin pools were not replaced")
	for _, transport := range []*http.Transport{after.transport, after.probes} {
		require.Equal(t, 50*time.Second, transport.ResponseHeaderTimeout)
		require.Equal(t, 16, transport.MaxConnsPerHost)
	}
	require.Same(t, after.probes, after.client.Transport, "the probe client is not on the probe pool")
	// upstream_timeout is now whole; the fan-out block pool is not.
	require.Equal(t, []string{"max_concurrent_requests"}, restart)
	require.NotEmpty(t, note)

	// Nothing moved: the pools stay.
	_, _, _ = reloadNode(t, reload)
	require.Same(t, after, s.pools.Load())
}

// A reload applies whole or not at all. The byte ceiling is the one
// setting whose setter refuses, when scopes in use already exceed the new
// value: a file that lowers it below what is in use and also raises the
// admission concurrency leaves the origin pools as they were.
func TestReloadRefusedByCapacityChangesNothing(t *testing.T) {
	f := newFixture(t)
	s, reload, write := newReloadableCDN(t, f, "max_concurrent_requests: 8\n")
	h := httptest.NewServer(s)
	t.Cleanup(h.Close)
	// One fetch caches the repository; a lease keeps its scope in use.
	responseBody(t, postFetch(t, h.URL, "/gitlab/Group/Repo.git/git-upload-pack", fetchBody(f.tip), testAuthorization, nil))
	require.Eventually(t, func() bool { return s.hydrated.Load() == 1 }, 10*time.Second, 10*time.Millisecond)
	scopes := s.store.Scopes()
	require.Len(t, scopes, 1)
	busy, err := s.store.Acquire(context.Background(), scopes[0].Scope)
	require.NoError(t, err)
	t.Cleanup(busy.Release)
	before, limit := s.pools.Load(), s.store.Stats().MaxBytes

	write("max_concurrent_requests: 16\nmax_cache_bytes: 1\n")
	status, body := adminJSON(t, http.MethodPost, reload)
	require.EqualValues(t, http.StatusInternalServerError, status)
	require.Contains(t, fmt.Sprint(body["error"]), "capacity")
	require.Same(t, before, s.pools.Load(), "a refused reload replaced the origin pools")
	require.Equal(t, 8, s.pools.Load().transport.MaxConnsPerHost)
	require.Equal(t, limit, s.store.Stats().MaxBytes)
}

// Two reloads at once are serialized. Unserialized, each would diff against
// a state the other is halfway through writing: both reports would name
// the same original value for a field instead of chaining, the second
// starting where the first ended.
func TestConcurrentReloadsChainTheirReports(t *testing.T) {
	f := newFixture(t)
	s, _, _ := newReloadableCDN(t, f, "")
	variant := func(n int64) config.Config {
		c := s.config
		c.MaxCacheBytes, c.MaxPackCacheBytes, c.MaxTempResponseBytes = n<<20, n<<21, n<<22
		c.MaxRequestBytes, c.MaxRefsBytes = n<<20, n<<20
		c.MaxRequestsPerSecond = int(n) * 10
		c.GitTimeout, c.FetchTimeout = fmt.Sprintf("%dm", n), fmt.Sprintf("%dm", n+1)
		c.WriteIdleTimeout, c.RequestTimeout, c.AuthProbeCacheTTL = fmt.Sprintf("%ds", 3*n), fmt.Sprintf("%dm", n+10), fmt.Sprintf("%dm", n)
		return c
	}
	for round := int64(2); round < 60; round++ {
		configs := []config.Config{variant(round), variant(round + 100)}
		start := make(chan struct{})
		reports := make([]map[string]ConfigChange, len(configs))
		failures := make([]error, len(configs))
		var wg sync.WaitGroup
		for i, next := range configs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				applied, _, err := s.ApplyConfig(next)
				failures[i] = err
				indexed := make(map[string]ConfigChange, len(applied))
				for _, change := range applied {
					indexed[change.Field] = change
				}
				reports[i] = indexed
			}()
		}
		close(start)
		wg.Wait()

		left, right := reports[0], reports[1]
		for _, err := range failures {
			require.NoError(t, err)
		}
		require.Len(t, left, 11, "round %d: a reload left fields out of its report", round)
		require.Len(t, right, 11, "round %d: a reload left fields out of its report", round)
		for field, a := range left {
			b := right[field]
			require.True(t, a.New == b.Old || b.New == a.Old, "round %d: %s reported %s -> %s and %s -> %s", round, field, a.Old, a.New, b.Old, b.New)
		}
	}
}

// A request that acquired its slot on the limiter a reload replaced is
// still in flight. The count a drain waits on includes it until it ends.
func TestActiveRequestsIncludeTheRetiredLimiter(t *testing.T) {
	f := newFixture(t)
	s, h := newCDN(t, f, nil)
	admin := httptest.NewServer(s.AdminHandler())
	t.Cleanup(admin.Close)

	// The origin holds the probe, and with it the slot, for a while.
	f.delay.Store(int64(2 * time.Second))
	done := make(chan error, 1)
	go func() {
		r, err := http.NewRequest(http.MethodPost, h.URL+"/gitlab/Group/Repo.git/git-upload-pack", bytes.NewReader(fetchBody(f.tip)))
		if err != nil {
			done <- err
			return
		}
		r.Header.Set("Authorization", testAuthorization)
		r.Header.Set("Git-Protocol", "version=2")
		r.Header.Set("Content-Type", "application/x-git-upload-pack-request")
		response, err := http.DefaultClient.Do(r)
		if err != nil {
			done <- err
			return
		}
		_, err = io.Copy(io.Discard, response.Body)
		response.Body.Close()
		done <- err
	}()
	require.Eventually(t, func() bool { return s.ActiveRequests() == 1 }, 5*time.Second, 10*time.Millisecond, "the request did not take a slot")

	next := s.config
	next.MaxConcurrentRequests++
	_, restart, err := s.ApplyConfig(next)
	require.NoError(t, err)
	require.Equal(t, []string{"max_concurrent_requests"}, fields(restart))
	require.Equal(t, 1, s.ActiveRequests(), "the request on the retired limiter left the count")
	_, body := adminJSON(t, http.MethodGet, admin.URL+"/status")
	require.EqualValues(t, 1, body["active_requests"], "status did not count the request on the retired limiter")

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("the request never finished")
	}
	require.Eventually(t, func() bool { return s.ActiveRequests() == 0 }, 5*time.Second, 10*time.Millisecond, "a finished request stayed counted")
}

// The control groups are built when the service starts and cannot be
// rebuilt under running Git processes: a reload reports every one of their
// settings as pending a restart.
func TestCgroupSettingsNeedARestart(t *testing.T) {
	f := newFixture(t)
	s, _ := newCDN(t, f, nil)
	next := s.config
	next.GitCgroupCount = 4
	next.GitCgroupParent = "/sys/fs/cgroup/git-cdn"
	next.GitCgroupMemoryBytes = 1 << 30
	next.GitCgroupCPUQuotaUS = 100000
	next.GitCgroupTotalMemoryBytes = 2 << 30
	next.GitCgroupTotalCPUQuotaUS = 200000
	applied, restart, err := s.ApplyConfig(next)
	require.NoError(t, err)
	require.Empty(t, fields(applied), "a control group setting was applied live")
	require.Equal(t, []string{"git_cgroup_count", "git_cgroup_parent", "git_cgroup_memory_bytes", "git_cgroup_cpu_quota_us",
		"git_cgroup_total_memory_bytes", "git_cgroup_total_cpu_quota_us"}, fields(restart))
}

// Turning the probe lifetime off drops the snapshots it kept: no janitor
// runs to expire them and lookups no longer read them.
func TestProbeLifetimeOffReleasesSnapshots(t *testing.T) {
	f := newFixture(t)
	s, h := newCDN(t, f, func(c *config.Config) { c.AuthProbeCacheTTL = "1h"; c.MaxPackCacheBytes = -1 })
	responseBody(t, postFetch(t, h.URL, "/gitlab/Group/Repo.git/git-upload-pack", fetchBody(f.tip), testAuthorization, nil))
	s.probes.mu.Lock()
	require.Len(t, s.probes.entries, 1, "the successful probe was not remembered")
	s.probes.mu.Unlock()

	next := s.config
	next.AuthProbeCacheTTL = "0s"
	applied, _, err := s.ApplyConfig(next)
	require.NoError(t, err)
	require.Equal(t, []string{"auth_probe_cache_ttl"}, fields(applied))
	s.probes.mu.Lock()
	defer s.probes.mu.Unlock()
	require.Empty(t, s.probes.entries, "snapshots stayed in memory with the lifetime off")
	require.Zero(t, s.probes.refs)
	require.Nil(t, s.probes.stop, "the janitor kept running with the lifetime off")
}

// auth_headers written as an empty list is an empty list on both sides of
// a reload, not a difference to restart for.
func TestReloadOfAnEmptyAuthHeaderListIsNoChange(t *testing.T) {
	f := newFixture(t)
	s, reload, _ := newReloadableCDN(t, f, "auth_headers: []\n")
	require.Empty(t, s.config.AuthHeaders)
	applied, restart, _ := reloadNode(t, reload)
	require.Empty(t, applied)
	require.Empty(t, restart, "an unchanged empty auth_headers was reported as restart-required")
}

// Every answer of the endpoint is JSON, the errors included, so a client
// has one shape to decode.
func TestReloadWithoutAConfigPathAnswersJSON(t *testing.T) {
	f := newFixture(t)
	s, _ := newCDN(t, f, nil)
	admin := httptest.NewServer(s.AdminHandler())
	t.Cleanup(admin.Close)

	status, body := adminJSON(t, http.MethodPost, admin.URL+"/reload")
	require.EqualValues(t, http.StatusInternalServerError, status)
	require.Contains(t, body["error"], "configuration path unknown")
}

func TestAdminGuardAcceptsEveryLoopbackSpelling(t *testing.T) {
	for host, accepted := range map[string]bool{
		"127.0.0.1:8081": true, "[::1]:8081": true, "localhost:8081": true, "LOCALHOST:8081": true, "[::1]": true, "127.5.4.3:9000": true,
		"example.com:8081": false, "localhost.example.com:8081": false, "192.168.1.2:8081": false, "": false,
	} {
		require.Equal(t, accepted, isLoopbackHost(host), "Host: %q", host)
	}
	f := newFixture(t)
	s, _ := newCDN(t, f, nil)
	admin := httptest.NewServer(s.AdminHandler())
	t.Cleanup(admin.Close)
	req, err := http.NewRequest(http.MethodGet, admin.URL+"/status", nil)
	require.NoError(t, err)
	req.Host = "LOCALHOST:8081"
	response, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	response.Body.Close()
	require.EqualValues(t, http.StatusOK, response.StatusCode)
}
