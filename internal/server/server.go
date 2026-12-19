package server

import (
	"context"
	"crypto/x509"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gitlab.com/banyan-vcs/git-cdn/internal/cache"
	"gitlab.com/banyan-vcs/git-cdn/internal/config"
	"gitlab.com/banyan-vcs/git-cdn/internal/nativegit"
)

type Server struct {
	config config.Config
	git    *nativegit.Runner
	store  *cache.Store
	// pools holds the transports towards the origins. A reload replaces the
	// whole value; requests in flight finish on the pair they started with.
	pools     atomic.Pointer[originPools]
	upstreams map[string]*url.URL
	githubAPI *url.URL
	logger    *slog.Logger
	started   time.Time
	// tune holds the reloadable scalars; a reload swaps the whole snapshot
	// and every reader loads it per request, so no field races a write.
	tune     atomic.Pointer[Tuning]
	requests atomic.Pointer[requestLimiter]
	// inflight counts the requests past the drain check and not yet finished,
	// those waiting for admission included. It is what the status endpoint
	// and the drain wait report: it does not depend on which limiter a
	// request acquired on, so a reload that replaces the limiter loses none.
	inflight  atomic.Int64
	responses *responseBudget
	// reload serializes ApplyConfig: two reloads at once would interleave
	// their writes into the components and diff against a mixed state.
	reload sync.Mutex
	// drain rejects new work on both frontends; in-flight transfers keep
	// their grace. sshSessions counts live SSH connections when the SSH
	// frontend registers its counter.
	drain          atomic.Bool
	sshSessions    func() int
	sshRefusals    atomic.Uint64
	configPath     string
	trustedProxies []*net.IPNet
	proxyAllow     []string
	probes         probeCache
	fanouts        fanoutRegistry
	flights        flightCache
	generations    generationFailures
	rejected       atomic.Uint64
	local          atomic.Uint64
	hydrated       atomic.Uint64
	proxied        atomic.Uint64
	authDenied     atomic.Uint64
	probeHits      atomic.Uint64
	probeMerged    atomic.Uint64
	packHits       atomic.Uint64
	packStores     atomic.Uint64
	fanoutSubs     atomic.Uint64
	fanoutDetached atomic.Uint64
	flightWaits    atomic.Uint64
	// zeroCopy is set for a listener without TLS: a stored response is then
	// a file the connection sends itself, and needs no broadcast. TLS
	// settings only change with a restart, so it is read without locking.
	zeroCopy bool
}

// originPools is the pair of transports towards the origins: one for
// passthrough streams — pushes, v0/v1 fetches — which hold their
// connection for a whole transfer, and one for authorization probes and
// GitHub metadata only, so a burst of streams never queues every probe
// behind it. concurrency and headerTimeout are the settings the pair was
// built with, kept so a reload can tell whether it has to build a new one.
type originPools struct {
	transport, probes *http.Transport
	client            *http.Client
	concurrency       int
	headerTimeout     time.Duration
}

// responseHeaderFloor is the shortest wait for an origin's response
// headers, whatever upstream_timeout says: passthrough streams do not use
// that timeout and must not inherit a shorter one.
const responseHeaderFloor = 30 * time.Second

// newOriginPools pairs a passthrough transport with a clone of it that
// serves probes and metadata, and the client that uses the clone.
func newOriginPools(transport *http.Transport, concurrency int, headerTimeout time.Duration) *originPools {
	probes := transport.Clone()
	return &originPools{transport: transport, probes: probes, concurrency: concurrency, headerTimeout: headerTimeout,
		client: &http.Client{Transport: probes, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

// swapPools installs a new pair and releases the idle connections of the
// old one. A request in flight holds its own reference and finishes on it.
func (s *Server) swapPools(next *originPools) {
	if old := s.pools.Swap(next); old != nil {
		old.transport.CloseIdleConnections()
		old.probes.CloseIdleConnections()
	}
}

// Tuning is the scalar set a reload may change on the running node. Both
// frontends read it per request; everything outside it needs a restart.
type Tuning struct {
	MaxRequestBytes  int64
	MaxRefsBytes     int64
	GitTimeout       time.Duration
	FetchTimeout     time.Duration
	AuthTimeout      time.Duration
	WriteIdleTimeout time.Duration
	RequestTimeout   time.Duration
}

func newTuning(c config.Config) *Tuning {
	t := &Tuning{MaxRequestBytes: c.MaxRequestBytes, MaxRefsBytes: c.MaxRefsBytes}
	t.GitTimeout, _ = time.ParseDuration(c.GitTimeout)
	t.FetchTimeout, _ = time.ParseDuration(c.FetchTimeout)
	t.AuthTimeout, _ = time.ParseDuration(c.UpstreamTimeout)
	t.WriteIdleTimeout, _ = time.ParseDuration(c.WriteIdleTimeout)
	t.RequestTimeout, _ = time.ParseDuration(c.RequestTimeout)
	return t
}

// CurrentTuning snapshots the reloadable set for the SSH frontend, which
// shares it with the HTTP side.
func (s *Server) CurrentTuning() Tuning { return *s.tune.Load() }

// ActiveRequests counts the requests in flight: holding an admission slot,
// or waiting for one.
func (s *Server) ActiveRequests() int { return int(s.inflight.Load()) }

// MaxCacheBytes reports the cache ceiling as it runs now. The SSH frontend
// bounds the packs it indexes into the cache by it.
func (s *Server) MaxCacheBytes() int64 { return s.store.Stats().MaxBytes }

func New(c config.Config, logger *slog.Logger) (*Server, error) {
	if logger == nil {
		logger = slog.Default()
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	git, err := nativegit.New(c.GitBinary, c.MaxConcurrentGit, nativegit.WithLogger(logger))
	if err != nil {
		return nil, err
	}
	checkCtx, checkCancel := context.WithTimeout(context.Background(), 5*time.Second)
	err = git.RequireReftable(checkCtx)
	checkCancel()
	if err != nil {
		return nil, err
	}
	repackTimeout, _ := time.ParseDuration(c.RepackTimeout)
	gcTimeout, _ := time.ParseDuration(c.GCTimeout)
	gcInterval, _ := time.ParseDuration(c.GCInterval)
	gcRetention, _ := time.ParseDuration(c.GCRetention)
	store, err := cache.Open(c.CacheDir, git, c.MaxCacheBytes, cache.RepackOptions{PackThreshold: c.RepackPackThreshold, Timeout: repackTimeout, GCTimeout: gcTimeout, GCInterval: gcInterval, GCRetention: gcRetention})
	if err != nil {
		return nil, err
	}
	// The Git children that hydrate objects reach the origin the way the
	// service's own connections do.
	store.SetOutbound(cache.Outbound{Proxy: c.UpstreamProxy, CAFile: c.UpstreamCAFile})
	store.SetPackCacheBytes(c.MaxPackCacheBytes)
	store.SetMinFreeDiskBytes(c.MinFreeDiskBytes)
	tune := newTuning(c)
	headerTimeout := max(responseHeaderFloor, tune.AuthTimeout)
	transport, err := outboundTransport(c, c.MaxConcurrentRequests, headerTimeout)
	if err != nil {
		store.Close()
		return nil, err
	}
	s := &Server{
		config:    c,
		git:       git,
		store:     store,
		logger:    logger,
		started:   time.Now(),
		upstreams: make(map[string]*url.URL),
		responses: &responseBudget{limit: c.MaxTempResponseBytes},
	}
	s.requests.Store(newRequestLimiter(c.MaxConcurrentRequests, c.MaxRequestsPerSecond))
	s.tune.Store(tune)
	s.probes.init(parseProbeTTL(c.AuthProbeCacheTTL))
	// Every concurrent stream may hold one block and queue two more; the
	// pool follows the configured concurrency so raising the limits does
	// not leave a fast broadcast waiting on slow readers' slots.
	streams := c.MaxConcurrentRequests
	if c.SSH != nil {
		streams += c.SSH.MaxConnections * sshSessionsPerConnection
	}
	s.fanouts.init(streams)
	s.zeroCopy = c.TLSCert == ""
	s.generations.init()
	// A soft memory limit makes the collector work harder as the heap
	// approaches it instead of growing into an out-of-memory kill. It
	// bounds this process only; child Git processes have their own limits.
	if c.MemoryLimitBytes > 0 {
		debug.SetMemoryLimit(c.MemoryLimitBytes)
	}
	for _, cidr := range c.TrustedProxyCIDRs {
		_, network, _ := net.ParseCIDR(cidr)
		s.trustedProxies = append(s.trustedProxies, network)
	}
	s.pools.Store(newOriginPools(transport, c.MaxConcurrentRequests, headerTimeout))
	s.githubAPI, _ = url.Parse("https://api.github.com")
	upstreams := c.Upstreams
	if c.Mode == config.ModeSingle {
		upstreams = map[string]config.Upstream{config.SingleUpstreamID: *c.Upstream}
	}
	for id, upstream := range upstreams {
		s.upstreams[id], _ = url.Parse(strings.TrimSuffix(upstream.URL, "/"))
	}
	for i := range s.config.AuthHeaders {
		s.config.AuthHeaders[i] = http.CanonicalHeaderKey(s.config.AuthHeaders[i])
	}
	sort.Strings(s.config.AuthHeaders)
	s.proxyAllow = append(append([]string{}, proxyHeaders...), s.config.AuthHeaders...)
	// Last, so a start that cannot confine Git has built nothing it must
	// take back except the store.
	if c.GitCgroupCount > 0 {
		if err := confineGit(c, s.git, logger); err != nil {
			store.Close()
			return nil, err
		}
	}
	s.probes.startJanitor()
	return s, nil
}

// sshSessionsPerConnection mirrors the SSH frontend's per-connection
// session bound when its configuration is present.
const sshSessionsPerConnection = 4

// outboundTransport builds the origin transport for the given admission
// concurrency and response-header timeout. The proxy and CA come from the
// configuration the node started with: they need a restart to change.
// Environment proxy variables stay ignored: egress follows configuration
// only, so a proxy or a private CA is an explicit deployment decision and
// never a surprise from the service user's shell.
func outboundTransport(c config.Config, concurrency int, headerTimeout time.Duration) (*http.Transport, error) {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil
	t.DisableCompression = true
	t.ResponseHeaderTimeout = headerTimeout
	t.MaxConnsPerHost = concurrency
	if c.UpstreamProxy != "" {
		proxy, err := url.Parse(c.UpstreamProxy)
		if err != nil {
			return nil, fmt.Errorf("upstream_proxy: %w", err)
		}
		// http.ProxyURL would send every request to the proxy. A loopback
		// origin shares the host with this process and is never proxied,
		// as with proxy variables from the environment.
		t.Proxy = func(request *http.Request) (*url.URL, error) {
			if host := request.URL.Hostname(); host == "localhost" || net.ParseIP(host).IsLoopback() {
				return nil, nil
			}
			return proxy, nil
		}
	}
	if c.UpstreamCAFile != "" {
		pem, err := os.ReadFile(c.UpstreamCAFile)
		if err != nil {
			return nil, fmt.Errorf("upstream_ca_file: %w", err)
		}
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("upstream_ca_file contains no PEM certificates")
		}
		// Keep the clone's protocol negotiation; only the roots change.
		t.TLSClientConfig = t.TLSClientConfig.Clone()
		t.TLSClientConfig.RootCAs = roots
	}
	return t, nil
}

// Close must be called after the HTTP server has stopped handling requests.
func (s *Server) Close() error {
	pools := s.pools.Load()
	pools.transport.CloseIdleConnections()
	pools.probes.CloseIdleConnections()
	s.probes.stopJanitor()
	// Pumps stop and detach their subscribers, so in-flight transfers fall
	// back to their own file reads instead of truncating.
	s.fanouts.close()
	if err := s.store.Close(); err != nil {
		return err
	}
	return s.git.Close()
}
