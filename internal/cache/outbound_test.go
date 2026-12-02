package cache

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gitlab.com/banyan-vcs/git-cdn/internal/nativegit"
)

// Hydration follows the outbound configuration the service applies to its
// own origin connections: the proxy, with the loopback exception, and the
// private CA that replaces the system roots.

// forwardProxy is an HTTP proxy for plaintext origins. It counts the
// requests it is asked for and, once broken is set, refuses them.
type forwardProxy struct {
	*httptest.Server
	requests atomic.Int64
	broken   atomic.Bool
}

func newForwardProxy(t *testing.T) *forwardProxy {
	t.Helper()
	p := &forwardProxy{}
	transport := &http.Transport{DisableCompression: true}
	t.Cleanup(transport.CloseIdleConnections)
	forward := &httputil.ReverseProxy{
		Transport: transport,
		// The request line of a proxied request carries the absolute
		// URL, so the outbound request only needs its proxy headers dropped.
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.Header.Del("Proxy-Connection")
		},
	}
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.requests.Add(1)
		if p.broken.Load() {
			http.Error(w, "proxy refuses", http.StatusBadGateway)
			return
		}
		forward.ServeHTTP(w, r)
	}))
	t.Cleanup(p.Close)
	return p
}

// outboundFixture is a store in front of a repository served over smart
// HTTP on the given address.
type outboundFixture struct {
	store  *Store
	origin string
	tip    string
}

func newOutboundFixture(t *testing.T, address string, serverTLS *tls.Config) *outboundFixture {
	t.Helper()
	root := t.TempDir()
	g, err := nativegit.New("git", 4)
	require.NoError(t, err)
	s, err := Open(filepath.Join(root, "cache"), g, 64<<20, RepackOptions{PackThreshold: 32, Timeout: 30 * time.Second})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	work, bare := filepath.Join(root, "work"), filepath.Join(root, "repo.git")
	maintenanceGit(t, g, "", "init", "-q", "--object-format=sha1", "--initial-branch=main", work)
	maintenanceGit(t, g, work, "commit", "-q", "--allow-empty", "-m", "first")
	maintenanceGit(t, g, "", "clone", "-q", "--bare", "--no-local", work, bare)
	tip := maintenanceGit(t, g, bare, "rev-parse", "HEAD")
	gitPath, err := exec.LookPath("git")
	require.NoError(t, err)
	listener, err := net.Listen("tcp", net.JoinHostPort(address, "0"))
	require.NoError(t, err)
	origin := httptest.NewUnstartedServer(&cgi.Handler{Path: gitPath, Args: []string{"http-backend"}, Dir: filepath.Dir(bare),
		Env: []string{"GIT_PROJECT_ROOT=" + filepath.Dir(bare), "GIT_HTTP_EXPORT_ALL=1"}})
	origin.Listener = listener
	if serverTLS != nil {
		origin.TLS = serverTLS
		origin.StartTLS()
	} else {
		origin.Start()
	}
	t.Cleanup(origin.Close)
	return &outboundFixture{store: s, origin: origin.URL + "/repo.git", tip: tip}
}

// hydrate runs a first hydration of the repository at origin under a
// fresh scope and reports its result.
func (f *outboundFixture) hydrate(t *testing.T, name, origin string) error {
	t.Helper()
	ctx := context.Background()
	l, err := f.store.Acquire(ctx, f.store.Key(name))
	require.NoError(t, err)
	defer l.Release()
	_, err = l.Ensure(ctx, origin, nil, []string{f.tip})
	return err
}

// externalAddress returns an address of this host that is not loopback.
// The proxy exception covers loopback origins only, so proving that a
// proxy is used needs an origin that is not one.
func externalAddress(t *testing.T) string {
	t.Helper()
	interfaces, err := net.Interfaces()
	require.NoError(t, err)
	for _, iface := range interfaces {
		addresses, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, address := range addresses {
			network, ok := address.(*net.IPNet)
			if !ok || network.IP.To4() == nil || network.IP.IsLoopback() || network.IP.IsLinkLocalUnicast() {
				continue
			}
			probe, err := net.Listen("tcp", net.JoinHostPort(network.IP.String(), "0"))
			if err != nil {
				continue
			}
			probe.Close()
			return network.IP.String()
		}
	}
	t.Skip("no address outside loopback to serve the origin on")
	return ""
}

// privateAuthority is a certificate authority for a test origin: the
// bundle a deployment names in upstream_ca_file, and a server certificate
// for 127.0.0.1 that only this authority signs. The keys are ECDSA: Git's
// TLS backends agree on it, where some reject Ed25519 certificates.
func privateAuthority(t *testing.T) (bundle string, server tls.Certificate) {
	t.Helper()
	rootKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	now := time.Now()
	root := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Origin CA"}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	rootDER, err := x509.CreateCertificate(rand.Reader, root, root, rootKey.Public(), rootKey)
	require.NoError(t, err)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	leaf := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "origin"}, IPAddresses: []net.IP{{127, 0, 0, 1}}, DNSNames: []string{"localhost"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	leafDER, err := x509.CreateCertificate(rand.Reader, leaf, root, key.Public(), rootKey)
	require.NoError(t, err)
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	server, err = tls.X509KeyPair(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}))
	require.NoError(t, err)
	bundle = filepath.Join(t.TempDir(), "origin-ca.pem")
	require.NoError(t, os.WriteFile(bundle, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: rootDER}), 0600))
	return bundle, server
}

func TestHydrationFollowsOutboundProxy(t *testing.T) {
	f := newOutboundFixture(t, externalAddress(t), nil)
	proxy := newForwardProxy(t)
	f.store.SetOutbound(Outbound{Proxy: proxy.URL})

	require.NoError(t, f.hydrate(t, "proxied", f.origin))
	require.GreaterOrEqual(t, proxy.requests.Load(), int64(2), "the fetch did not go through the proxy")

	// With the proxy refusing, a scope that still needs objects cannot
	// hydrate: the proxy is the only way to the origin.
	proxy.broken.Store(true)
	require.Error(t, f.hydrate(t, "proxied-broken", f.origin))
}

func TestHydrationKeepsLoopbackOriginOffTheProxy(t *testing.T) {
	f := newOutboundFixture(t, "127.0.0.1", nil)
	proxy := newForwardProxy(t)
	// A proxy that refuses everything: an origin sent through it fails.
	proxy.broken.Store(true)
	f.store.SetOutbound(Outbound{Proxy: proxy.URL})

	require.NoError(t, f.hydrate(t, "loopback-ip", f.origin))
	parsed, err := url.Parse(f.origin)
	require.NoError(t, err)
	require.NoError(t, f.hydrate(t, "loopback-name", "http://localhost:"+parsed.Port()+parsed.Path))
	require.Zero(t, proxy.requests.Load(), "a loopback origin was sent through the proxy")
}

func TestHydrationTrustsTheConfiguredCA(t *testing.T) {
	bundle, server := privateAuthority(t)
	f := newOutboundFixture(t, "127.0.0.1", &tls.Config{Certificates: []tls.Certificate{server}})

	// The system roots do not know the origin's certificate.
	require.Error(t, f.hydrate(t, "system-roots", f.origin))

	f.store.SetOutbound(Outbound{CAFile: bundle})
	require.NoError(t, f.hydrate(t, "private-ca", f.origin))
}
