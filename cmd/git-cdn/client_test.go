package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"gitlab.com/banyan-vcs/git-cdn/internal/cgroup"
)

// fakeAdmin implements just enough of the operations endpoint to exercise
// the commands: a status document, the scope list, drain state, and a
// reload report. busy counts down with each status read, which drives the
// --wait polling.
func fakeAdmin(t *testing.T) *httptest.Server {
	t.Helper()
	var draining atomic.Bool
	var busy atomic.Int32
	busy.Store(1)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		active := 0
		if current := busy.Load(); current > 0 {
			active = int(current)
			busy.Add(-1)
		}
		status := "ok"
		if draining.Load() {
			status = "draining"
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"status":"` + status + `","version":"test","mode":"single","listen":"127.0.0.1:8080",` +
			`"uptime_seconds":3660,"active_requests":` + itoa(active) + `,"active_ssh_sessions":0,` +
			`"cache":{"entries":2,"bytes":1048576,"max_bytes":21474836480,"reserved_bytes":0},` +
			`"disk_free_bytes":1099511627776,"min_free_disk_bytes":1073741824,` +
			`"totals":{"local_requests":5,"passthrough_requests":2,"hydrated_repositories":1,"rejected_requests":0,"pack_cache_hits":3}}`))
	})
	mux.HandleFunc("GET /scopes", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"scopes":[{"scope":"5f3aa19b21c0ffe5a4b8c1d0e2f3a4b5c6d7e8f9a0b1c2d3e4f5a6b7c8d9e0f1a2b3",` +
			`"site":"gitlab","bytes":5242880,"pack_bytes":1048576,"packs":2,"requests":7,` +
			`"last_access":"2026-11-28T05:00:00Z"}]}`))
	})
	mux.HandleFunc("POST /drain", func(w http.ResponseWriter, r *http.Request) {
		draining.Store(true)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"status":"draining","active_requests":1,"active_ssh_sessions":0}`))
	})
	mux.HandleFunc("POST /undrain", func(w http.ResponseWriter, r *http.Request) {
		draining.Store(false)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"status":"ok","active_requests":0,"active_ssh_sessions":0}`))
	})
	mux.HandleFunc("POST /reload", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"applied":[{"field":"max_concurrent_requests","old":"64","new":"128"}],` +
			`"restart_required":[{"field":"max_concurrent_requests","old":"64","new":"128",` +
			`"note":"admission is live; the response fan-out pool follows the restart"}]}`))
	})
	// The real endpoint refuses a mutating request without the admin
	// header; the fake keeps the commands to the same contract.
	guarded := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Header.Get("X-GitCDN-Admin") == "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte(`{"error":"missing X-GitCDN-Admin header"}`))
			return
		}
		mux.ServeHTTP(w, r)
	})
	server := httptest.NewServer(guarded)
	t.Cleanup(server.Close)
	return server
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	digits := []byte{}
	for n > 0 {
		digits = append([]byte{byte('0' + n%10)}, digits...)
		n /= 10
	}
	return string(digits)
}

func runCommand(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out strings.Builder
	root := newRootCommand()
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs(args)
	err := root.Execute()
	return out.String(), err
}

func TestStatusCommandPrintsSummary(t *testing.T) {
	server := fakeAdmin(t)
	out, err := runCommand(t, "status", "--addr", server.URL)
	require.NoError(t, err)
	require.Contains(t, out, "status    ok (version test, uptime 61m)")
	require.Contains(t, out, "cache     2 repositories, 1.0 MiB of 20.0 GiB (0.0%)")
	require.Contains(t, out, "disk      1.0 TiB free, floor 1.0 GiB")
	require.Contains(t, out, "active    1 requests, 0 ssh sessions")
	require.Contains(t, out, "git       not confined to control groups")
	require.Contains(t, out, "traffic   5 local, 2 passthrough, 1 hydrations, 3 pack hits, 0 rejected")
}

func TestIsolationLineDescribesTheControlGroups(t *testing.T) {
	require.Equal(t, "git       not confined to control groups", isolationLine(cgroup.Status{}))
	require.Equal(t, "git       32 groups under /sys/fs/cgroup/git-cdn, placed by fork, 2.0 GiB and 2 CPU cores per group, 3 memory kills",
		isolationLine(cgroup.Status{Enabled: true, Parent: "/sys/fs/cgroup/git-cdn", Buckets: 32, Placement: "fork", MemoryBytes: 2 << 30, CPUQuotaUS: 200000, MemoryKills: 3}))
	require.Equal(t, "git       4 groups under /service, placed by write, no limits", isolationLine(cgroup.Status{Enabled: true, Parent: "/service", Buckets: 4, Placement: "write"}))
	require.Equal(t, "git       8 groups under /service, placed by write, 0.5 CPU cores per group",
		isolationLine(cgroup.Status{Enabled: true, Parent: "/service", Buckets: 8, Placement: "write", CPUQuotaUS: 50000}))
}

func TestScopesCommandShowsHashNotName(t *testing.T) {
	server := fakeAdmin(t)
	out, err := runCommand(t, "scopes", "--addr", server.URL)
	require.NoError(t, err)
	require.Contains(t, out, "5f3aa19b21c0…")
	require.Contains(t, out, "gitlab")
	require.Contains(t, out, "5.0 MiB")
	require.NotContains(t, out, "repo", "a repository name leaked into the scope view")
}

// An order --sort does not have is refused at the flag. One that fell
// through left the default order, which looked like the one asked for.
func TestScopesCommandRefusesAnUnknownSort(t *testing.T) {
	_, err := runCommand(t, "scopes", "--sort", "names")
	require.ErrorContains(t, err, `invalid argument "names" for "--sort" flag: must be bytes or access`)
	server := fakeAdmin(t)
	for _, order := range []string{"bytes", "access"} {
		_, err := runCommand(t, "scopes", "--addr", server.URL, "--sort", order)
		require.NoError(t, err, "order %s was refused", order)
	}
}

func TestDrainWaitPollsUntilQuiet(t *testing.T) {
	server := fakeAdmin(t)
	// The fake's status reports one active request on the first read and
	// zero afterwards, so --wait must poll instead of returning at once.
	out, err := runCommand(t, "drain", "--addr", server.URL, "--wait", "--wait-timeout", "5s")
	require.NoError(t, err)
	require.Contains(t, out, "draining: 1 requests, 0 ssh sessions in flight")
	require.Contains(t, out, "node is quiet")
}

func TestDrainWaitReportsWhatRemains(t *testing.T) {
	// A node whose work never ends: status always reports one request.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/drain" {
			w.Write([]byte(`{"status":"draining","active_requests":1,"active_ssh_sessions":0}`))
			return
		}
		w.Write([]byte(`{"status":"draining","active_requests":1,"active_ssh_sessions":0,"cache":{},"totals":{}}`))
	}))
	t.Cleanup(server.Close)
	_, err := runCommand(t, "drain", "--addr", server.URL, "--wait", "--wait-timeout", "10ms")
	require.ErrorContains(t, err, "still draining")
}

func TestUndrainCommand(t *testing.T) {
	server := fakeAdmin(t)
	out, err := runCommand(t, "undrain", "--addr", server.URL)
	require.NoError(t, err)
	require.Contains(t, out, "ok: 0 requests, 0 ssh sessions in flight")
}

func TestReloadCommandPrintsAppliedAndRestart(t *testing.T) {
	server := fakeAdmin(t)
	out, err := runCommand(t, "reload", "--addr", server.URL)
	require.NoError(t, err)
	// A setting that is partly live names what still waits for the restart.
	require.Contains(t, out, "applied   max_concurrent_requests: 64 -> 128")
	require.Contains(t, out, "restart   max_concurrent_requests: 64 -> 128 (admission is live; the response fan-out pool follows the restart)")
}

// A script that asks for --wait together with --json must not see the
// command return while the node still runs transfers.
func TestDrainWaitJSONWaitsForQuiet(t *testing.T) {
	quiet := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/drain" {
			w.Write([]byte(`{"status":"draining","active_requests":1,"active_ssh_sessions":0}`))
			return
		}
		active := 1
		select {
		case <-quiet:
			active = 0
		default:
		}
		fmt.Fprintf(w, `{"status":"draining","active_requests":%d,"active_ssh_sessions":0}`, active)
	}))
	t.Cleanup(server.Close)
	// The node goes quiet once, whenever the test gets there.
	var once sync.Once
	release := func() { once.Do(func() { close(quiet) }) }
	t.Cleanup(release)

	done := make(chan struct {
		out string
		err error
	}, 1)
	go func() {
		out, err := runCommand(t, "drain", "--addr", server.URL+"/", "--json", "--wait", "--wait-timeout", "10s")
		done <- struct {
			out string
			err error
		}{out, err}
	}()
	select {
	case got := <-done:
		t.Fatalf("the command returned while a transfer was in flight: %q %v", got.out, got.err)
	case <-time.After(300 * time.Millisecond):
	}
	release()
	select {
	case got := <-done:
		require.NoError(t, got.err)
		// The trailing slash of --addr is dropped; the only output is the
		// endpoint's document.
		require.JSONEq(t, `{"status":"draining","active_requests":1,"active_ssh_sessions":0}`, got.out)
	case <-time.After(10 * time.Second):
		t.Fatal("the command did not return once the node was quiet")
	}
}

// A refused request shows the endpoint's own reason: its JSON error, or
// the plain text of a route the mux rejects. The drain and reload tests
// above run against a fake that refuses a POST without the admin header,
// which is what holds the commands to sending it.
func TestRefusedRequestShowsTheEndpointReason(t *testing.T) {
	bare := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/status" {
			http.Error(w, "route not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		w.Write([]byte(`{"error":"admin host must be loopback"}`))
	}))
	t.Cleanup(bare.Close)
	_, err := runCommand(t, "drain", "--addr", bare.URL)
	require.ErrorContains(t, err, "403 Forbidden: admin host must be loopback")
	_, err = runCommand(t, "status", "--addr", bare.URL)
	require.ErrorContains(t, err, "405 Method Not Allowed: route not allowed")
}

func TestJSONFlagReturnsRawDocuments(t *testing.T) {
	server := fakeAdmin(t)
	out, err := runCommand(t, "status", "--addr", server.URL, "--json")
	require.NoError(t, err)
	require.Contains(t, out, `"version":"test"`)
	require.Contains(t, out, `"disk_free_bytes":1099511627776`)
}

func TestUnreachableEndpointIsAPlainError(t *testing.T) {
	// Port 1 on loopback refuses connections without a listener.
	_, err := runCommand(t, "status", "--addr", "http://127.0.0.1:1", "--timeout", "500ms")
	require.Error(t, err)
}

// The wait loop must respect cancellation, not just its deadline.
func TestFormatHelpers(t *testing.T) {
	require.Equal(t, "512.0 MiB", formatBytes(512<<20))
	require.Equal(t, "1.5 GiB", formatBytes(3<<30/2))
	require.Equal(t, "45s", formatUptime(45))
	require.Equal(t, "72m", formatUptime(4320))
	require.Equal(t, "2.0h", formatUptime(7200))
	require.Equal(t, "now", formatAge(-time.Second))
	require.Equal(t, "3m ago", formatAge(3*time.Minute))
	require.Equal(t, "2.0d ago", formatAge(48*time.Hour))
}
