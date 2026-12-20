package server

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"reflect"
	"sort"
	"time"

	"gitlab.com/banyan-vcs/git-cdn/internal/buildinfo"
	"gitlab.com/banyan-vcs/git-cdn/internal/cache"
	"gitlab.com/banyan-vcs/git-cdn/internal/cgroup"
	"gitlab.com/banyan-vcs/git-cdn/internal/config"
)

// AdminHeader is required on mutating admin requests so a browser cannot
// trigger drain, undrain or reload with a cross-site simple POST.
const AdminHeader = "X-GitCDN-Admin"

// Draining reports whether the node rejects new work. In-flight transfers
// keep running; both frontends consult this before admitting a request.
func (s *Server) Draining() bool { return s.drain.Load() }

// SetDraining switches the node's admission. Load balancers probing
// /healthz stop routing to a draining node on their own.
func (s *Server) SetDraining(draining bool) { s.drain.Store(draining) }

// SetConfigPath records where the running configuration came from, so the
// reload endpoint reads the same file again.
func (s *Server) SetConfigPath(path string) { s.configPath = path }

// SetSSHSessionCounter registers the SSH frontend's live-connection count
// for the status endpoint. Without an SSH frontend the count stays zero.
func (s *Server) SetSSHSessionCounter(count func() int) { s.sshSessions = count }

func (s *Server) sshSessionCount() int {
	if s.sshSessions == nil {
		return 0
	}
	return s.sshSessions()
}

// ConfigChange names one setting a reload observed, with its values
// before and after. Note marks a restart-required setting that is already
// live in part and says what the restart still completes.
type ConfigChange struct {
	Field string `json:"field"`
	Old   string `json:"old"`
	New   string `json:"new"`
	Note  string `json:"note,omitempty"`
}

// ApplyConfig moves the reloadable subset of next onto the running node
// and reports what changed plus what still needs a restart. next must
// already be validated. Comparisons run against the live components, not
// the startup file, so repeated reloads diff correctly. Reloads are
// serialized: two at once would interleave their writes into the
// components and diff against a mixed state. A reload that cannot be
// applied whole changes nothing.
func (s *Server) ApplyConfig(next config.Config) (applied, restart []ConfigChange, err error) {
	s.reload.Lock()
	defer s.reload.Unlock()
	change := func(field string, old, new any) ConfigChange {
		return ConfigChange{Field: field, Old: formatValue(old), New: formatValue(new)}
	}
	// The steps run in the order they can fail, so a refused reload leaves
	// nothing half-applied. The origin pools are built first: building a
	// pair touches nothing. The byte ceiling follows, the one setter that
	// refuses, when scopes in use already exceed it. Then the pools go in,
	// and the setters after them cannot fail.
	tune := newTuning(next)
	headerTimeout := max(responseHeaderFloor, tune.AuthTimeout)
	var pools *originPools
	if pool := s.pools.Load(); pool.concurrency != next.MaxConcurrentRequests || pool.headerTimeout != headerTimeout {
		// The pool follows the admission concurrency and the response-header
		// timeout, so both of those reach the origin connections, not only
		// the request contexts.
		transport, err := outboundTransport(s.config, next.MaxConcurrentRequests, headerTimeout)
		if err != nil {
			return nil, nil, err
		}
		pools = newOriginPools(transport, next.MaxConcurrentRequests, headerTimeout)
	}
	if stats := s.store.Stats(); next.MaxCacheBytes != stats.MaxBytes {
		if err := s.store.SetMaxBytes(next.MaxCacheBytes); err != nil {
			return nil, nil, err
		}
		applied = append(applied, change("max_cache_bytes", stats.MaxBytes, next.MaxCacheBytes))
	}
	if pools != nil {
		s.swapPools(pools)
	}
	if current := s.store.PackCacheBytes(); next.MaxPackCacheBytes != current {
		s.store.SetPackCacheBytes(next.MaxPackCacheBytes)
		applied = append(applied, change("max_pack_cache_bytes", current, next.MaxPackCacheBytes))
	}
	if current := s.store.MinFreeDiskBytes(); next.MinFreeDiskBytes != current {
		s.store.SetMinFreeDiskBytes(next.MinFreeDiskBytes)
		applied = append(applied, change("min_free_disk_bytes", current, next.MinFreeDiskBytes))
	}
	if current := s.responses.currentLimit(); next.MaxTempResponseBytes != current {
		s.responses.setLimit(next.MaxTempResponseBytes)
		applied = append(applied, change("max_temp_response_bytes", current, next.MaxTempResponseBytes))
	}
	if concurrency, rate := s.requests.Load().settings(); next.MaxConcurrentRequests != concurrency || next.MaxRequestsPerSecond != rate {
		// A whole fresh limiter: the token bucket restarts full and in-flight
		// requests finish on the one they acquired, counted as in flight
		// until they do.
		s.requests.Swap(newRequestLimiter(next.MaxConcurrentRequests, next.MaxRequestsPerSecond))
		if next.MaxConcurrentRequests != concurrency {
			applied = append(applied, change("max_concurrent_requests", concurrency, next.MaxConcurrentRequests))
		}
		if next.MaxRequestsPerSecond != rate {
			applied = append(applied, change("max_requests_per_second", rate, next.MaxRequestsPerSecond))
		}
	}
	if current := s.tune.Load(); *current != *tune {
		if tune.MaxRequestBytes != current.MaxRequestBytes {
			applied = append(applied, change("max_request_bytes", current.MaxRequestBytes, tune.MaxRequestBytes))
		}
		if tune.MaxRefsBytes != current.MaxRefsBytes {
			applied = append(applied, change("max_refs_bytes", current.MaxRefsBytes, tune.MaxRefsBytes))
		}
		if tune.GitTimeout != current.GitTimeout {
			applied = append(applied, change("git_timeout", current.GitTimeout, tune.GitTimeout))
		}
		if tune.FetchTimeout != current.FetchTimeout {
			applied = append(applied, change("fetch_timeout", current.FetchTimeout, tune.FetchTimeout))
		}
		if tune.AuthTimeout != current.AuthTimeout {
			applied = append(applied, change("upstream_timeout", current.AuthTimeout, tune.AuthTimeout))
		}
		if tune.WriteIdleTimeout != current.WriteIdleTimeout {
			applied = append(applied, change("write_idle_timeout", current.WriteIdleTimeout, tune.WriteIdleTimeout))
		}
		if tune.RequestTimeout != current.RequestTimeout {
			applied = append(applied, change("request_timeout", current.RequestTimeout, tune.RequestTimeout))
		}
		s.tune.Store(tune)
	}
	if current, parsed := s.probes.TTL(), parseProbeTTL(next.AuthProbeCacheTTL); parsed != current {
		s.probes.setTTL(parsed)
		applied = append(applied, change("auth_probe_cache_ttl", current, parsed))
	}
	return applied, s.restartChanges(next), nil
}

// restartChanges reports settings fixed at construction that differ from
// the file. The list is a pending-restart indicator: it keeps reporting a
// difference until the node restarts into it, because the listener
// wiring, upstream routing, SSH frontend and maintenance tuning all carry
// state a live swap would corrupt. A setting that is live in part carries
// a note saying what the restart completes.
func (s *Server) restartChanges(next config.Config) []ConfigChange {
	old := s.config
	var changes []ConfigChange
	changed := func(field string, a, b any) {
		if !reflect.DeepEqual(a, b) {
			changes = append(changes, ConfigChange{Field: field, Old: formatValue(a), New: formatValue(b)})
		}
	}
	changed("mode", old.Mode, next.Mode)
	changed("listen", old.Listen, next.Listen)
	changed("cache_dir", old.CacheDir, next.CacheDir)
	changed("git_binary", old.GitBinary, next.GitBinary)
	changed("upstream", old.Upstream, next.Upstream)
	changed("upstreams", old.Upstreams, next.Upstreams)
	// Both sides normalized: an empty list loads as an empty slice, which
	// never compared equal to the nil normalizeHeaders makes of it.
	changed("auth_headers", normalizeHeaders(old.AuthHeaders), normalizeHeaders(next.AuthHeaders))
	if old.MaxConcurrentRequests != next.MaxConcurrentRequests {
		changes = append(changes, ConfigChange{Field: "max_concurrent_requests", Old: formatValue(old.MaxConcurrentRequests), New: formatValue(next.MaxConcurrentRequests),
			Note: "admission and the origin connection pool are live; the response fan-out block pool is sized for the startup limit"})
	}
	changed("max_response_bytes", old.MaxResponseBytes, next.MaxResponseBytes)
	changed("repack_pack_threshold", old.RepackPackThreshold, next.RepackPackThreshold)
	changed("repack_timeout", old.RepackTimeout, next.RepackTimeout)
	changed("gc_interval", old.GCInterval, next.GCInterval)
	changed("gc_retention", old.GCRetention, next.GCRetention)
	changed("gc_timeout", old.GCTimeout, next.GCTimeout)
	changed("max_concurrent_git", old.MaxConcurrentGit, next.MaxConcurrentGit)
	changed("memory_limit_bytes", old.MemoryLimitBytes, next.MemoryLimitBytes)
	changed("git_cgroup_count", old.GitCgroupCount, next.GitCgroupCount)
	changed("git_cgroup_parent", old.GitCgroupParent, next.GitCgroupParent)
	changed("git_cgroup_memory_bytes", old.GitCgroupMemoryBytes, next.GitCgroupMemoryBytes)
	changed("git_cgroup_cpu_quota_us", old.GitCgroupCPUQuotaUS, next.GitCgroupCPUQuotaUS)
	changed("git_cgroup_total_memory_bytes", old.GitCgroupTotalMemoryBytes, next.GitCgroupTotalMemoryBytes)
	changed("git_cgroup_total_cpu_quota_us", old.GitCgroupTotalCPUQuotaUS, next.GitCgroupTotalCPUQuotaUS)
	changed("allow_insecure_http", old.AllowInsecureHTTP, next.AllowInsecureHTTP)
	changed("trusted_proxy_cidrs", old.TrustedProxyCIDRs, next.TrustedProxyCIDRs)
	changed("allow_shared_credential_host", old.AllowSharedCredentialHost, next.AllowSharedCredentialHost)
	changed("upstream_proxy", old.UpstreamProxy, next.UpstreamProxy)
	changed("upstream_ca_file", old.UpstreamCAFile, next.UpstreamCAFile)
	changed("tls_cert", old.TLSCert, next.TLSCert)
	changed("tls_key", old.TLSKey, next.TLSKey)
	changed("admin_listen", old.AdminListen, next.AdminListen)
	changed("ssh", old.SSH, next.SSH)
	return changes
}

func formatValue(v any) string {
	if v == nil {
		return "unset"
	}
	value := reflect.ValueOf(v)
	if value.Kind() == reflect.Pointer {
		if value.IsNil() {
			return "unset"
		}
		value = value.Elem()
	}
	if value.Kind() == reflect.String && value.String() == "" {
		return "unset"
	}
	return fmt.Sprintf("%v", value.Interface())
}

func normalizeHeaders(headers []string) []string {
	if len(headers) == 0 {
		return nil
	}
	out := make([]string, len(headers))
	for i, h := range headers {
		out[i] = http.CanonicalHeaderKey(h)
	}
	sort.Strings(out)
	return out
}

// AdminHandler serves the node operations API: live status, the cache
// scopes, drain control and configuration reload. It belongs on the
// loopback-only admin listener and carries no authentication — the
// configuration rejects a non-loopback admin_listen for exactly that
// reason. Requests must still carry a loopback Host, no Origin header, and
// X-GitCDN-Admin on mutating methods so a browser cannot reach it via DNS
// rebinding or a cross-site simple POST.
func (s *Server) AdminHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", s.adminStatus)
	mux.HandleFunc("GET /scopes", s.adminScopes)
	mux.HandleFunc("POST /drain", s.adminDrain)
	mux.HandleFunc("POST /undrain", s.adminUndrain)
	mux.HandleFunc("POST /reload", s.adminReload)
	return adminGuard(mux)
}

func adminGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isLoopbackHost(r.Host) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "admin host must be loopback"})
			return
		}
		if r.Header.Get("Origin") != "" {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "cross-origin admin request refused"})
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Header.Get(AdminHeader) == "" {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "missing " + AdminHeader + " header"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

func isLoopbackHost(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	// A bracketed literal without a port, as in Host: [::1].
	if len(host) > 2 && host[0] == '[' && host[len(host)-1] == ']' {
		host = host[1 : len(host)-1]
	}
	return config.IsLoopbackHost(host)
}

type adminCache struct {
	Entries       int   `json:"entries"`
	Bytes         int64 `json:"bytes"`
	MaxBytes      int64 `json:"max_bytes"`
	ReservedBytes int64 `json:"reserved_bytes"`
}

type adminTotals struct {
	LocalRequests        uint64 `json:"local_requests"`
	PassthroughRequests  uint64 `json:"passthrough_requests"`
	HydratedRepositories uint64 `json:"hydrated_repositories"`
	RejectedRequests     uint64 `json:"rejected_requests"`
	PackCacheHits        uint64 `json:"pack_cache_hits"`
}

type adminStatus struct {
	Status            string        `json:"status"`
	Version           string        `json:"version"`
	Mode              string        `json:"mode"`
	Listen            string        `json:"listen"`
	UptimeSeconds     float64       `json:"uptime_seconds"`
	ActiveRequests    int           `json:"active_requests"`
	ActiveSSHSessions int           `json:"active_ssh_sessions"`
	Cache             adminCache    `json:"cache"`
	Cgroup            cgroup.Status `json:"cgroup"`
	DiskFreeBytes     *int64        `json:"disk_free_bytes"`
	// MinFreeDiskBytes is the floor the free bytes are held against; zero
	// means the node does not judge the volume.
	MinFreeDiskBytes int64       `json:"min_free_disk_bytes"`
	Totals           adminTotals `json:"totals"`
}

type adminAck struct {
	Status            string `json:"status"`
	ActiveRequests    int    `json:"active_requests"`
	ActiveSSHSessions int    `json:"active_ssh_sessions"`
}

func (s *Server) adminStatus(w http.ResponseWriter, r *http.Request) {
	stats := s.store.Stats()
	// A stat error is a degraded answer, not a failed one: the disk figure
	// turns null and the rest still reports.
	var diskFree *int64
	if free, err := s.store.DiskFree(); err == nil {
		diskFree = &free
	}
	writeJSON(w, http.StatusOK, adminStatus{
		Status:            s.drainingLabel(),
		Version:           buildinfo.Version,
		Mode:              string(s.config.Mode),
		Listen:            s.config.Listen,
		UptimeSeconds:     time.Since(s.started).Seconds(),
		ActiveRequests:    s.ActiveRequests(),
		ActiveSSHSessions: s.sshSessionCount(),
		Cache:             adminCache{Entries: stats.Entries, Bytes: stats.Bytes, MaxBytes: stats.MaxBytes, ReservedBytes: stats.ReservedBytes},
		Cgroup:            s.git.Cgroups(),
		DiskFreeBytes:     diskFree,
		MinFreeDiskBytes:  s.store.MinFreeDiskBytes(),
		Totals: adminTotals{LocalRequests: s.local.Load(), PassthroughRequests: s.proxied.Load(), HydratedRepositories: s.hydrated.Load(),
			RejectedRequests: s.rejected.Load(), PackCacheHits: s.packHits.Load()},
	})
}

func (s *Server) adminScopes(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, struct {
		Scopes []cache.Scope `json:"scopes"`
	}{Scopes: s.store.Scopes()})
}

func (s *Server) adminDrain(w http.ResponseWriter, r *http.Request) {
	s.SetDraining(true)
	s.logger.Info("node draining", "active_requests", s.ActiveRequests(), "active_ssh_sessions", s.sshSessionCount())
	s.writeAck(w)
}

func (s *Server) adminUndrain(w http.ResponseWriter, r *http.Request) {
	s.SetDraining(false)
	s.logger.Info("node accepting requests")
	s.writeAck(w)
}

func (s *Server) writeAck(w http.ResponseWriter) {
	writeJSON(w, http.StatusOK, adminAck{Status: s.drainingLabel(), ActiveRequests: s.ActiveRequests(), ActiveSSHSessions: s.sshSessionCount()})
}

func (s *Server) drainingLabel() string {
	if s.drain.Load() {
		return "draining"
	}
	return "ok"
}

func (s *Server) adminReload(w http.ResponseWriter, r *http.Request) {
	if s.configPath == "" {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "configuration path unknown: the server did not start from a file"})
		return
	}
	next, err := config.Load(s.configPath)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	applied, restart, err := s.ApplyConfig(next)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if applied == nil {
		applied = []ConfigChange{}
	}
	if restart == nil {
		restart = []ConfigChange{}
	}
	s.logger.Info("configuration reloaded", "applied", len(applied), "restart_required", len(restart))
	writeJSON(w, http.StatusOK, struct {
		Applied         []ConfigChange `json:"applied"`
		RestartRequired []ConfigChange `json:"restart_required"`
	}{applied, restart})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}
