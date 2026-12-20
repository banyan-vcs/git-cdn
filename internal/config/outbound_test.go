package config

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A loopback host is the machine itself, whatever way its address is
// spelled, and an origin there is never sent through the proxy.
func TestIsLoopbackHost(t *testing.T) {
	for _, host := range []string{"localhost", "LOCALHOST", "127.0.0.1", "127.8.8.8", "::1", "::ffff:127.0.0.1"} {
		require.True(t, IsLoopbackHost(host), "%s is not loopback", host)
	}
	for _, host := range []string{"", "git.example.com", "localhost.example.com", "10.0.0.1", "::", "0.0.0.0"} {
		require.False(t, IsLoopbackHost(host), "%s is loopback", host)
	}
}

// upstream_ca_file replaces the system roots. Without it they stay; a
// file that is missing or holds no certificate is refused by name.
func TestUpstreamRoots(t *testing.T) {
	roots, err := Config{}.UpstreamRoots()
	require.NoError(t, err)
	require.Nil(t, roots)

	_, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	template := x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Origin CA"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, &template, &template, key.Public(), key)
	require.NoError(t, err)
	bundle := filepath.Join(t.TempDir(), "origin-ca.pem")
	require.NoError(t, os.WriteFile(bundle, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0600))
	roots, err = Config{UpstreamCAFile: bundle}.UpstreamRoots()
	require.NoError(t, err)
	require.NotNil(t, roots)

	_, err = Config{UpstreamCAFile: filepath.Join(t.TempDir(), "missing.pem")}.UpstreamRoots()
	require.ErrorContains(t, err, "upstream_ca_file")
	empty := filepath.Join(t.TempDir(), "empty.pem")
	require.NoError(t, os.WriteFile(empty, []byte("not a certificate"), 0600))
	_, err = Config{UpstreamCAFile: empty}.UpstreamRoots()
	require.ErrorContains(t, err, "no PEM certificates")
}
