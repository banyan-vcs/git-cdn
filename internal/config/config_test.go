package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestUnsafeUpstreamsAndAuthHeadersAreRejected(t *testing.T) {
	for _, u := range []string{"file:///tmp/repo", "https://user:secret@example.com", "https://example.com?token=secret", "https://example.com#fragment", "example.com"} {
		c := Config{Upstreams: map[string]Upstream{"origin": {URL: u}}}
		require.Error(t, c.Validate(), "invalid origin accepted: %s", u)
	}
	for _, headers := range [][]string{{"Host"}, {"Git-Protocol"}, {"Authorization", "authorization"}, {"X-Auth\r\nHeader"}, {"Proxy-Authorization"}} {
		c := Config{Upstreams: map[string]Upstream{"origin": {URL: "https://example.com"}}, AuthHeaders: headers}
		require.Error(t, c.Validate(), "invalid auth headers accepted: %v", headers)
	}
}

func loadYAML(t *testing.T, body string) (Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(body), 0600))
	return Load(path)
}

// The free-space floor is off unless it is configured, and a negative one
// is a configuration error rather than a silent clamp.
func TestMinFreeDiskBytesIsOffUnlessConfigured(t *testing.T) {
	const valid = "upstream:\n  url: https://gitlab.com\n"
	c, err := loadYAML(t, valid)
	require.NoError(t, err)
	require.Zero(t, c.MinFreeDiskBytes)
	c, err = loadYAML(t, valid+"min_free_disk_bytes: 1073741824\n")
	require.NoError(t, err)
	require.EqualValues(t, 1<<30, c.MinFreeDiskBytes)
	_, err = loadYAML(t, valid+"min_free_disk_bytes: -1\n")
	require.ErrorContains(t, err, "min_free_disk_bytes must not be negative")
}

func TestYAMLModeLoadingAndDefaults(t *testing.T) {
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	for _, test := range []struct {
		name string
		body string
		mode Mode
	}{
		{"single", "mode: single\nupstream:\n  url: https://gitlab.com\n", ModeSingle},
		{"multi", "mode: multi\nupstreams:\n  gitlab:\n    url: https://gitlab.com\n    credential_host: gitlab.cdn.example\n  github:\n    url: https://github.com\n    credential_host: github.cdn.example\n", ModeMulti},
		{"inferred single", "upstream:\n  url: https://gitlab.com\n", ModeSingle},
		{"inferred multi with one site", "upstreams:\n  gitlab:\n    url: https://gitlab.com\n", ModeMulti},
	} {
		t.Run(test.name, func(t *testing.T) {
			c, err := loadYAML(t, "# Configuration supports comments\n"+test.body)
			require.NoError(t, err)
			require.EqualValues(t, test.mode, c.Mode, "unexpected mode or defaults: %+v", c)
			require.EqualValues(t, DefaultMaxCacheBytes, c.MaxCacheBytes, "unexpected mode or defaults: %+v", c)
			require.EqualValues(t, filepath.Join(home, ".git-cdn", "caches"), c.CacheDir, "unexpected mode or defaults: %+v", c)
			require.EqualValues(t, "127.0.0.1:8080", c.Listen, "unexpected mode or defaults: %+v", c)
			require.EqualValues(t, "2m", c.FetchTimeout, "unexpected mode or defaults: %+v", c)
			require.EqualValues(t, 8<<20, c.MaxRequestBytes, "unexpected mode or defaults: %+v", c)
			require.Len(t, c.AuthHeaders, 1, "unexpected mode or defaults: %+v", c)
			require.EqualValues(t, "Authorization", c.AuthHeaders[0], "unexpected mode or defaults: %+v", c)
			require.EqualValues(t, 64, c.MaxConcurrentRequests, "unsafe resource defaults: %+v", c)
			require.EqualValues(t, 256, c.MaxRequestsPerSecond, "unsafe resource defaults: %+v", c)
			require.EqualValues(t, 4<<30, c.MaxTempResponseBytes, "unsafe resource defaults: %+v", c)
			require.EqualValues(t, "30s", c.WriteIdleTimeout, "unsafe resource defaults: %+v", c)
			require.EqualValues(t, "10m", c.RequestTimeout, "unsafe resource defaults: %+v", c)
			require.Equal(t, 32, c.RepackPackThreshold)
			require.Equal(t, "2m", c.RepackTimeout)
			require.Equal(t, "24h", c.GCInterval)
			require.Equal(t, "30m", c.GCTimeout, "collection must not share the geometric repack deadline")
			require.Equal(t, "336h", c.GCRetention)
			require.Equal(t, "5m", c.GitTimeout, "the local deadline must leave room for packing after a fetch_timeout hydration")
		})
	}
}

// Egress is configured, never inherited: proxy variables from the
// environment are ignored by the service, so the proxy and the private CA
// are validated here and nowhere else.
func TestOutboundProxyAndCAValidation(t *testing.T) {
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	for _, test := range []struct {
		proxy string
		valid bool
	}{
		{"", true},
		{"http://proxy.example:3128", true},
		{"https://proxy.example", true},
		{"socks5://proxy.example:1080", true},
		{"socks5h://proxy.example:1080", true},
		{"socks5://gitcdn:secret@proxy.example:1080", true},
		{"http://proxy.example/", true},
		{"ftp://proxy.example:21", false},
		{"proxy.example:3128", false},
		{"http://", false},
		{"http://proxy.example:3128?x=1", false},
		{"http://proxy.example:3128/path", false},
	} {
		c, err := loadYAML(t, "mode: single\nupstream:\n  url: https://example.com\nupstream_proxy: '"+test.proxy+"'\nupstream_ca_file: ~/certs/origin.pem\n")
		if !test.valid {
			require.Error(t, err, "proxy %q was accepted", test.proxy)
			continue
		}
		require.NoError(t, err, "proxy %q was rejected: %v", test.proxy, err)
		proxy, err := c.OutboundProxy()
		require.NoError(t, err)
		if test.proxy == "" {
			require.Empty(t, c.UpstreamProxy)
			require.Nil(t, proxy)
		} else {
			require.Contains(t, c.UpstreamProxy, "://", "proxy %q lost its scheme", test.proxy)
			require.Equal(t, c.UpstreamProxy, proxy.String(), "proxy %q did not survive parsing", test.proxy)
		}
		require.Equal(t, filepath.Join(home, "certs", "origin.pem"), c.UpstreamCAFile, "the CA path did not expand ~")
	}
}

func TestHomePathsAndCacheOverrides(t *testing.T) {
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	for _, test := range []struct{ input, expected string }{
		{DefaultConfigPath, filepath.Join(home, ".git-cdn", "config.yaml")},
		{DefaultCacheDir, filepath.Join(home, ".git-cdn", "caches")},
		{"~", home},
		{"~/", home},
		{"./config.yaml", "./config.yaml"},
		{"/data/caches", "/data/caches"},
	} {
		actual, err := ExpandHome(test.input)
		require.NoError(t, err, "ExpandHome(%q) = %q, %v", test.input, actual, err)
		require.EqualValues(t, test.expected, actual, "ExpandHome(%q) = %q, %v", test.input, actual, err)
	}
	for _, path := range []string{"~another-user/caches", "~another-user"} {
		{
			_, err := ExpandHome(path)
			require.Error(t, err, "unsupported home prefix accepted: %s", path)
		}
		{
			_, err := Load(path)
			require.Error(t, err, "Load did not expand its input: %v", err)
			require.Contains(t, err.Error(), "unsupported home prefix", "Load did not expand its input: %v", err)
		}
	}
	for _, test := range []struct{ setting, expected string }{
		{"~/custom/git-cdn", filepath.Join(home, "custom", "git-cdn")},
		{"/data/git-cdn/caches", "/data/git-cdn/caches"},
		{"./local-cache", "./local-cache"},
	} {
		c, err := loadYAML(t, "mode: single\nupstream:\n  url: https://example.com\ncache_dir: "+test.setting+"\n")
		require.NoError(t, err, "cache override %q: %q %v", test.setting, c.CacheDir, err)
		require.EqualValues(t, test.expected, c.CacheDir, "cache override %q: %q %v", test.setting, c.CacheDir, err)
	}
}

func TestYAMLRejectsAmbiguousAndMalformedConfiguration(t *testing.T) {
	valid := "upstream:\n  url: https://gitlab.com\n"
	for _, test := range []struct{ name, body string }{
		{"unknown mode", "mode: automatic\n" + valid},
		{"single with upstreams", "mode: single\nupstreams:\n  gitlab:\n    url: https://gitlab.com\n"},
		{"multi with upstream", "mode: multi\n" + valid},
		{"both", valid + "upstreams:\n  gitlab:\n    url: https://gitlab.com\n"},
		{"missing upstream", "mode: single\n"},
		{"empty upstreams", "mode: multi\nupstreams: {}\n"},
		{"unknown field", valid + "git_timout: 3m\n"},
		{"unknown nested field", "upstream:\n  url: https://gitlab.com\n  timeout: 3m\n"},
		{"duplicate field", "mode: single\nmode: multi\n" + valid},
		{"multiple documents", valid + "---\n" + valid},
		{"malformed yaml", "upstream: [\n"},
		{"empty document", "# empty\n"},
		{"invalid timeout", valid + "fetch_timeout: forever\n"},
		{"invalid size", valid + "max_request_bytes: -1\n"},
		{"invalid cache size", valid + "max_cache_bytes: -1\n"},
		{"invalid repack threshold", valid + "repack_pack_threshold: 1\n"},
		{"invalid repack timeout", valid + "repack_timeout: 0s\n"},
		{"unsafe gc retention", valid + "gc_retention: 335h\n"},
		{"invalid gc interval", valid + "gc_interval: 0s\n"},
		{"TLS pair missing", valid + "tls_cert: server.pem\n"},
		{"unsafe single URL", "mode: single\nupstream:\n  url: https://user:secret@example.com\n"},
		{"invalid site ID", "mode: multi\nupstreams:\n  bad/id:\n    url: https://example.com\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			{
				_, err := loadYAML(t, test.body)
				require.Error(t, err, "invalid configuration accepted")
			}
		})
	}
	{
		_, err := loadYAML(t, valid+"#"+strings.Repeat(" ", 1<<20))
		require.Error(t, err, "oversized configuration accepted")
	}
}

func TestGitCgroupSettings(t *testing.T) {
	valid := "upstream:\n  url: https://gitlab.com\n"
	c, err := loadYAML(t, valid+"git_cgroup_count: 32\ngit_cgroup_parent: /sys/fs/cgroup/git-cdn\ngit_cgroup_memory_bytes: 4294967296\n"+
		"git_cgroup_cpu_quota_us: 200000\ngit_cgroup_total_memory_bytes: 34359738368\ngit_cgroup_total_cpu_quota_us: 800000\n")
	require.NoError(t, err)
	require.Equal(t, 32, c.GitCgroupCount)
	require.Equal(t, "/sys/fs/cgroup/git-cdn", c.GitCgroupParent)
	require.EqualValues(t, 4<<30, c.GitCgroupMemoryBytes)
	require.EqualValues(t, 200000, c.GitCgroupCPUQuotaUS)
	require.EqualValues(t, 32<<30, c.GitCgroupTotalMemoryBytes)
	require.EqualValues(t, 800000, c.GitCgroupTotalCPUQuotaUS)
	// Off unless groups are counted.
	c, err = loadYAML(t, valid)
	require.NoError(t, err)
	require.Zero(t, c.GitCgroupCount)
	require.Empty(t, c.GitCgroupParent)
	require.Zero(t, c.GitCgroupMemoryBytes)
	for _, test := range []struct{ name, body, message string }{
		{"negative count", valid + "git_cgroup_count: -1\n", "git_cgroup_count must not be negative"},
		{"negative memory", valid + "git_cgroup_count: 2\ngit_cgroup_memory_bytes: -1\n", "git_cgroup_memory_bytes must not be negative"},
		{"negative total quota", valid + "git_cgroup_count: 2\ngit_cgroup_total_cpu_quota_us: -5\n", "must not be negative"},
		{"limit without groups", valid + "git_cgroup_memory_bytes: 1024\n", "git_cgroup_memory_bytes needs git_cgroup_count"},
		{"total limit without groups", valid + "git_cgroup_total_cpu_quota_us: 1000\n", "git_cgroup_total_cpu_quota_us needs git_cgroup_count"},
		{"quota below the kernel minimum", valid + "git_cgroup_count: 2\ngit_cgroup_cpu_quota_us: 999\n", "git_cgroup_cpu_quota_us must be at least 1000"},
		{"total quota below the kernel minimum", valid + "git_cgroup_count: 2\ngit_cgroup_total_cpu_quota_us: 999\n", "git_cgroup_total_cpu_quota_us must be at least 1000"},
		{"relative parent", valid + "git_cgroup_parent: git-cdn\n", "git_cgroup_parent must be an absolute path"},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := loadYAML(t, test.body)
			require.ErrorContains(t, err, test.message)
		})
	}
}

func TestExampleYAMLConfigurations(t *testing.T) {
	for _, test := range []struct {
		path string
		mode Mode
	}{
		{"../../config.example.yaml", ModeSingle},
		{"../../config.multi.example.yaml", ModeMulti},
		{"../../config.ssh.example.yaml", ModeSingle},
		{"../../docker/config.yaml", ModeMulti},
		{"../../docker/config.ssh.yaml", ModeMulti},
	} {
		c, err := Load(test.path)
		require.NoError(t, err, "example %s: mode=%s error=%v", test.path, c.Mode, err)
		require.EqualValues(t, test.mode, c.Mode, "example %s: mode=%s error=%v", test.path, c.Mode, err)
	}
}
