package config

import (
	"github.com/stretchr/testify/require"
	"testing"
)

func TestSSHConfigurationDefaultsAndValidation(t *testing.T) {
	body := "mode: single\nupstream:\n  url: https://git.example.com\nssh:\n  host_key: ~/ssh-key\n  upstream:\n    address: git.example.com:22\n    known_hosts: ~/known_hosts\n"
	c, err := loadYAML(t, body)
	require.NoError(t, err)
	require.Equal(t, "127.0.0.1:2222", c.SSH.Listen)
	require.Equal(t, []string{"git"}, c.SSH.AllowedUsers)
	require.Equal(t, SSHHostKeyStrict, c.SSH.Upstream.HostKeyPolicy)
	for _, suffix := range []string{"\n  max_connections: -1\n", "\n  allowed_users: ['user with spaces']\n", "\n  upstreams: {}\n", "\n  mode: unknown\n"} {
		_, err := loadYAML(t, body+suffix)
		require.Error(t, err)
	}
	for _, target := range []SSHUpstream{{Address: "host:22"}, {Address: "host:0", KnownHosts: "known"}, {Address: "host:22", KnownHosts: "known", PathPrefix: "../repo"}, {Address: "host:22", KnownHosts: "known", User: "-option"}, {Address: "host:22", KnownHosts: "known", HostKeyPolicy: "insecure"}} {
		s := SSH{HostKey: "key", Upstream: &target}
		require.Error(t, s.Validate())
	}
}

func TestSSHHostKeyPolicyForMultipleOrigins(t *testing.T) {
	s := SSH{HostKey: "key", Mode: ModeMulti, Upstreams: map[string]SSHUpstream{
		"pinned": {Address: "one.example:22", KnownHosts: "known"},
		"first":  {Address: "two.example:2222", KnownHosts: "known", HostKeyPolicy: SSHHostKeyAcceptNew},
	}}
	require.NoError(t, s.Validate())
	require.Equal(t, SSHHostKeyStrict, s.Upstreams["pinned"].HostKeyPolicy)
	require.Equal(t, SSHHostKeyAcceptNew, s.Upstreams["first"].HostKeyPolicy)
}

// With several upstreams configured, the file alone does not say which
// entry failed: each message names the upstream and the value at fault.
func TestSSHValidationErrorsNameTheUpstreamAndValue(t *testing.T) {
	good := SSHUpstream{Address: "git.example.com:22", KnownHosts: "known"}
	for _, test := range []struct {
		name     string
		upstream SSHUpstream
		message  string
	}{
		{"address without a port", SSHUpstream{Address: "git.example.com", KnownHosts: "known"}, `address must be host:port with a port from 1 to 65535, got "git.example.com"`},
		{"port out of range", SSHUpstream{Address: "git.example.com:70000", KnownHosts: "known"}, `got "git.example.com:70000"`},
		{"host with a space", SSHUpstream{Address: "git example.com:22", KnownHosts: "known"}, `invalid host "git example.com:22"`},
		{"user", SSHUpstream{Address: "git.example.com:22", KnownHosts: "known", User: "-option"}, `invalid user "-option"`},
		{"known_hosts", SSHUpstream{Address: "git.example.com:22"}, `known_hosts is required`},
		{"host key policy", SSHUpstream{Address: "git.example.com:22", KnownHosts: "known", HostKeyPolicy: "insecure"}, `host_key_policy must be strict or accept-new, got "insecure"`},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := SSH{HostKey: "key", Mode: ModeMulti, Upstreams: map[string]SSHUpstream{"good": good, "broken": test.upstream}}
			err := s.Validate()
			require.ErrorContains(t, err, `ssh upstream "broken": `)
			require.ErrorContains(t, err, test.message)
		})
	}
	s := SSH{HostKey: "key", Mode: ModeMulti, Upstreams: map[string]SSHUpstream{"bad id!": good}}
	require.EqualError(t, s.Validate(), `invalid ssh upstream id "bad id!"`)

	// A single upstream is the default one.
	s = SSH{HostKey: "key", Upstream: &SSHUpstream{Address: "git.example.com", KnownHosts: "known"}}
	require.ErrorContains(t, s.Validate(), `ssh upstream "default": address must be host:port`)
	// A URL that failed validation is not repeated: it may carry credentials.
	s = SSH{HostKey: "key", Upstream: &SSHUpstream{Address: "git.example.com:22", KnownHosts: "known", CacheIdentityURL: "https://user:secret@git.example.com"}}
	require.EqualError(t, s.Validate(), `ssh upstream "default": invalid cache_identity_url`)
}
