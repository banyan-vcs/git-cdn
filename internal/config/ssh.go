package config

import (
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
)

const (
	SSHHostKeyStrict    = "strict"
	SSHHostKeyAcceptNew = "accept-new"
)

type SSHUpstream struct {
	Address          string `yaml:"address" json:"address"`
	User             string `yaml:"user,omitempty" json:"user,omitempty"`
	KnownHosts       string `yaml:"known_hosts" json:"known_hosts"`
	HostKeyPolicy    string `yaml:"host_key_policy,omitempty" json:"host_key_policy,omitempty"`
	PathPrefix       string `yaml:"path_prefix,omitempty" json:"path_prefix,omitempty"`
	CacheIdentityURL string `yaml:"cache_identity_url,omitempty" json:"cache_identity_url,omitempty"`
}

type SSH struct {
	Listen         string                 `yaml:"listen" json:"listen"`
	HostKey        string                 `yaml:"host_key" json:"host_key"`
	Mode           Mode                   `yaml:"mode" json:"mode"`
	AllowedUsers   []string               `yaml:"allowed_users" json:"allowed_users"`
	Upstream       *SSHUpstream           `yaml:"upstream,omitempty" json:"upstream,omitempty"`
	Upstreams      map[string]SSHUpstream `yaml:"upstreams,omitempty" json:"upstreams,omitempty"`
	MaxConnections int                    `yaml:"max_connections" json:"max_connections"`
}

func (s *SSH) Validate() error {
	if s.Listen == "" {
		s.Listen = "127.0.0.1:2222"
	}
	if _, _, err := net.SplitHostPort(s.Listen); err != nil {
		return fmt.Errorf("ssh.listen must be host:port")
	}
	if s.HostKey == "" {
		return fmt.Errorf("ssh.host_key is required")
	}
	key, err := ExpandHome(s.HostKey)
	if err != nil {
		return err
	}
	s.HostKey = key
	if s.Mode == "" {
		if s.Upstream != nil {
			s.Mode = ModeSingle
		} else {
			s.Mode = ModeMulti
		}
	}
	if len(s.AllowedUsers) == 0 {
		s.AllowedUsers = []string{"git"}
	}
	for _, name := range s.AllowedUsers {
		if !userName.MatchString(name) {
			return fmt.Errorf("invalid ssh allowed user %q", name)
		}
	}
	if s.MaxConnections == 0 {
		s.MaxConnections = 16
	}
	if s.MaxConnections < 1 {
		return fmt.Errorf("ssh.max_connections must be positive")
	}
	upstreams := s.Upstreams
	switch s.Mode {
	case ModeSingle:
		if s.Upstream == nil || s.Upstreams != nil {
			return fmt.Errorf("ssh single mode requires upstream")
		}
		upstreams = map[string]SSHUpstream{SingleUpstreamID: *s.Upstream}
	case ModeMulti:
		if s.Upstream != nil || len(s.Upstreams) == 0 {
			return fmt.Errorf("ssh multi mode requires upstreams")
		}
	default:
		return fmt.Errorf("invalid ssh mode %q", s.Mode)
	}
	// Each message names its upstream and the value that failed: with
	// several upstreams configured, the file alone does not say which
	// entry is at fault.
	for name, u := range upstreams {
		if !upstreamID.MatchString(name) {
			return fmt.Errorf("invalid ssh upstream id %q", name)
		}
		if err := u.validate(); err != nil {
			return fmt.Errorf("ssh upstream %q: %w", name, err)
		}
		if s.Mode == ModeSingle {
			s.Upstream = &u
		} else {
			s.Upstreams[name] = u
		}
	}
	return nil
}

// validate checks one upstream and expands its known_hosts path.
func (u *SSHUpstream) validate() error {
	host, portText, err := net.SplitHostPort(u.Address)
	port, parseErr := strconv.Atoi(portText)
	if err != nil || parseErr != nil || port < 1 || port > 65535 {
		return fmt.Errorf("address must be host:port with a port from 1 to 65535, got %q", u.Address)
	}
	if host == "" || strings.ContainsAny(host, " /\\\r\n\x00") {
		return fmt.Errorf("invalid host %q", u.Address)
	}
	if u.User != "" && !userName.MatchString(u.User) {
		return fmt.Errorf("invalid user %q", u.User)
	}
	if u.KnownHosts == "" {
		return fmt.Errorf("known_hosts is required")
	}
	known, err := ExpandHome(u.KnownHosts)
	if err != nil {
		return fmt.Errorf("known_hosts: %w", err)
	}
	u.KnownHosts = known
	if u.HostKeyPolicy == "" {
		u.HostKeyPolicy = SSHHostKeyStrict
	}
	if u.HostKeyPolicy != SSHHostKeyStrict && u.HostKeyPolicy != SSHHostKeyAcceptNew {
		return fmt.Errorf("host_key_policy must be strict or accept-new, got %q", u.HostKeyPolicy)
	}
	if u.PathPrefix != "" {
		if err := ValidateRepositoryPath(u.PathPrefix); err != nil {
			return fmt.Errorf("invalid path_prefix: %w", err)
		}
	}
	if u.CacheIdentityURL != "" {
		v, err := url.Parse(u.CacheIdentityURL)
		if err != nil || v.Host == "" || v.User != nil || v.RawQuery != "" || v.Fragment != "" || (v.Scheme != "https" && v.Scheme != "http") {
			// The URL is not repeated: one that failed here may carry
			// credentials.
			return fmt.Errorf("invalid cache_identity_url")
		}
	}
	return nil
}

func ValidateRepositoryPath(path string) error {
	if path == "" || strings.HasPrefix(path, "/") || strings.HasPrefix(path, "-") || strings.ContainsAny(path, "\\\x00\r\n'\"`;$|&<> ") {
		return fmt.Errorf("invalid repository path")
	}
	for _, p := range strings.Split(path, "/") {
		if p == "" || p == "." || p == ".." {
			return fmt.Errorf("invalid repository path component")
		}
	}
	return nil
}
