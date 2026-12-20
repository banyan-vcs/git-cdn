package config

import (
	"crypto/x509"
	"fmt"
	"net/url"
	"os"
)

// Origin connections leave the node one way, whichever frontend serves
// the request: through upstream_proxy, verified against upstream_ca_file,
// with a loopback origin left off the proxy. The HTTP transport and the
// SSH dialer read the rules from here; the Git children that hydrate
// objects receive them as Git's own proxy settings.

// OutboundProxy parses the upstream_proxy of a validated configuration
// and reports nil without one.
func (c Config) OutboundProxy() (*url.URL, error) {
	if c.UpstreamProxy == "" {
		return nil, nil
	}
	return url.Parse(c.UpstreamProxy)
}

// UpstreamRoots reads upstream_ca_file into the pool that replaces the
// system roots for connections to origins. It reports nil for the system
// roots.
func (c Config) UpstreamRoots() (*x509.CertPool, error) {
	if c.UpstreamCAFile == "" {
		return nil, nil
	}
	pem, err := os.ReadFile(c.UpstreamCAFile)
	if err != nil {
		return nil, fmt.Errorf("upstream_ca_file: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("upstream_ca_file contains no PEM certificates")
	}
	return roots, nil
}
