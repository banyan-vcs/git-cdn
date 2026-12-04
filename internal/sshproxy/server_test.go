package sshproxy

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gitlab.com/banyan-vcs/git-cdn/internal/config"
	"gitlab.com/banyan-vcs/git-cdn/internal/nativegit"
	"gitlab.com/banyan-vcs/git-cdn/internal/server"
	"gitlab.com/banyan-vcs/git-cdn/internal/testlog"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

func hostKey(t *testing.T, dir, name string) (ssh.Signer, string) {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer, err := ssh.NewSignerFromKey(key)
	require.NoError(t, err)
	block, err := ssh.MarshalPrivateKey(key, "test")
	require.NoError(t, err)
	path := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(path, pem.EncodeToMemory(block), 0600))
	return signer, path
}

func gitFixture(t *testing.T, dir string, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = nativegit.Environment(map[string]string{"GIT_AUTHOR_NAME": "SSH Test", "GIT_AUTHOR_EMAIL": "test@example.invalid", "GIT_COMMITTER_NAME": "SSH Test", "GIT_COMMITTER_EMAIL": "test@example.invalid"})
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v: %s", args, out)
	return strings.TrimSpace(string(out))
}

type sshFixture struct {
	work, repo, base, known, askpass string
	server                           *Server
	denied                           atomic.Bool
	connections                      atomic.Int64
	passwordAttempts                 atomic.Int64
	// delay is the nanoseconds each origin connection waits before its
	// handshake; see the accept loop.
	delay atomic.Int64
	lfs   func(ssh.Channel, gitCommand) uint32
}

// stats reports the sessions served locally, forwarded to the origin and
// hydrated since the server started.
func (s *Server) stats() (local, forwarded, hydrations uint64) {
	return s.local.Load(), s.forwarded.Load(), s.hydrations.Load()
}

func newSSHFixture(t *testing.T, configure ...func(*config.Config)) *sshFixture {
	return newSSHFixtureWithLFS(t, nil, configure...)
}

func newSSHFixtureWithLFS(t *testing.T, lfs func(ssh.Channel, gitCommand) uint32, configure ...func(*config.Config)) *sshFixture {
	return newSSHFixtureOptions(t, lfs, nil, configure...)
}

func newSSHFixtureOptions(t *testing.T, lfs func(ssh.Channel, gitCommand) uint32, options []Option, configure ...func(*config.Config)) *sshFixture {
	t.Helper()
	root := t.TempDir()
	f := &sshFixture{work: filepath.Join(root, "work"), repo: filepath.Join(root, "origin.git"), lfs: lfs}
	gitFixture(t, "", "init", "-q", "--initial-branch=main", f.work)
	require.NoError(t, os.WriteFile(filepath.Join(f.work, "file"), []byte("initial\n"), 0600))
	gitFixture(t, f.work, "add", "file")
	gitFixture(t, f.work, "commit", "-q", "-m", "initial")
	gitFixture(t, "", "clone", "-q", "--bare", f.work, f.repo)
	gitFixture(t, f.repo, "config", "uploadpack.allowFilter", "true")
	gitFixture(t, f.repo, "config", "uploadpack.allowAnySHA1InWant", "true")
	signer, _ := hostKey(t, root, "origin-key")
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	var workers sync.WaitGroup
	var mu sync.Mutex
	connections := map[net.Conn]bool{}
	g, err := nativegit.New("git", 4)
	require.NoError(t, err)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			connections[conn] = true
			workers.Add(1)
			mu.Unlock()
			go func() {
				defer workers.Done()
				defer conn.Close()
				defer func() { mu.Lock(); delete(connections, conn); mu.Unlock() }()
				// delay holds each origin connection before its handshake,
				// widening the window in which concurrent lookups overlap.
				if d := f.delay.Load(); d > 0 {
					time.Sleep(time.Duration(d))
				}
				cfg := &ssh.ServerConfig{PasswordCallback: func(meta ssh.ConnMetadata, password []byte) (*ssh.Permissions, error) {
					f.passwordAttempts.Add(1)
					if f.denied.Load() || string(password) != "fixture-token" {
						return nil, fmt.Errorf("denied")
					}
					return &ssh.Permissions{}, nil
				}}
				cfg.AddHostKey(signer)
				client, channels, requests, err := ssh.NewServerConn(conn, cfg)
				if err != nil {
					return
				}
				defer client.Close()
				go ssh.DiscardRequests(requests)
				f.connections.Add(1)
				for newChannel := range channels {
					ch, requests, err := newChannel.Accept()
					if err != nil {
						continue
					}
					version := ""
					for request := range requests {
						if request.Type == "env" {
							var env struct{ Name, Value string }
							ssh.Unmarshal(request.Payload, &env)
							if env.Name == "GIT_PROTOCOL" {
								version = env.Value
							}
							request.Reply(true, nil)
							continue
						}
						if request.Type != "exec" {
							request.Reply(false, nil)
							continue
						}
						var message struct{ Command string }
						ssh.Unmarshal(request.Payload, &message)
						command, err := parseCommand(message.Command)
						isLFS := command.name == "git-lfs-authenticate" || command.name == "git-lfs-transfer"
						if err != nil || (isLFS && f.lfs == nil) || (!isLFS && command.repo != "Group/Repo.git") {
							request.Reply(false, nil)
							ch.Close()
							break
						}
						request.Reply(true, nil)
						go ssh.DiscardRequests(requests)
						status := uint32(0)
						if isLFS {
							status = f.lfs(ch, command)
						} else {
							err = g.Run(ctx, "", ch, ch, map[string]string{"GIT_PROTOCOL": version}, strings.TrimPrefix(command.name, "git-"), f.repo)
							if err != nil {
								status = 1
							}
						}
						ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{status}))
						ch.Close()
						break
					}
				}
			}()
		}
	}()
	originKnown := filepath.Join(root, "origin-known")
	require.NoError(t, os.WriteFile(originKnown, []byte(knownhosts.Line([]string{knownhosts.Normalize(listener.Addr().String())}, signer.PublicKey())+"\n"), 0600))
	cdnSigner, key := hostKey(t, root, "cdn-key")
	c := config.Config{CacheDir: filepath.Join(root, "cache"), Upstream: &config.Upstream{URL: "https://git.example.com"}, SSH: &config.SSH{HostKey: key, Upstream: &config.SSHUpstream{Address: listener.Addr().String(), KnownHosts: originKnown}}}
	for _, change := range configure {
		change(&c)
	}
	require.NoError(t, c.Validate())
	backend, err := server.New(c, testlog.New(t))
	require.NoError(t, err)
	f.server, err = New(c, backend, options...)
	require.NoError(t, err)
	cdn, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go f.server.Serve(cdn)
	_, port, _ := net.SplitHostPort(cdn.Addr().String())
	f.base = "ssh://git@127.0.0.1:" + port + "/Group/Repo"
	f.known = filepath.Join(root, "client-known")
	require.NoError(t, os.WriteFile(f.known, []byte(knownhosts.Line([]string{knownhosts.Normalize(cdn.Addr().String())}, cdnSigner.PublicKey())+"\n"), 0600))
	f.askpass = filepath.Join(root, "askpass")
	require.NoError(t, os.WriteFile(f.askpass, []byte("#!/bin/sh\nprintf '%s' fixture-token\n"), 0700))
	t.Cleanup(func() {
		cdn.Close()
		f.server.Close()
		backend.Close()
		listener.Close()
		cancel()
		mu.Lock()
		for conn := range connections {
			conn.Close()
		}
		mu.Unlock()
		workers.Wait()
	})
	return f
}

func (f *sshFixture) git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "protocol.version=2"}, args...)...)
	cmd.WaitDelay = 2 * time.Second
	cmd.Dir = dir
	// Git runs GIT_SSH_COMMAND through a shell, where a backslash is an
	// escape: the path must use forward slashes on every platform.
	cmd.Env = nativegit.Environment(map[string]string{"GIT_SSH_COMMAND": "ssh -F /dev/null -o StrictHostKeyChecking=yes -o UserKnownHostsFile=" + filepath.ToSlash(f.known) + " -o PubkeyAuthentication=no -o PreferredAuthentications=password", "SSH_ASKPASS": filepath.ToSlash(f.askpass), "SSH_ASKPASS_REQUIRE": "force", "DISPLAY": "git-cdn-test"})
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v: %s", args, out)
	return strings.TrimSpace(string(out))
}

func TestSSHCloneWarmReuseAndLazyUpdate(t *testing.T) {
	f := newSSHFixture(t)
	first, second := filepath.Join(t.TempDir(), "first"), filepath.Join(t.TempDir(), "second")
	f.git(t, "", "clone", "--quiet", f.base, first)
	local, _, hydrations := f.server.stats()
	require.EqualValues(t, 1, local)
	require.EqualValues(t, 1, hydrations)
	f.git(t, "", "clone", "--quiet", f.base+".git", second)
	local, _, hydrations = f.server.stats()
	require.EqualValues(t, 2, local)
	require.EqualValues(t, 1, hydrations)
	require.NoError(t, os.WriteFile(filepath.Join(f.work, "file"), []byte("updated\n"), 0600))
	gitFixture(t, f.work, "add", "file")
	gitFixture(t, f.work, "commit", "-q", "-m", "update")
	gitFixture(t, f.work, "push", "-q", f.repo, "main")
	f.git(t, first, "fetch", "--quiet", "origin")
	require.Equal(t, gitFixture(t, f.work, "rev-parse", "HEAD"), gitFixture(t, first, "rev-parse", "origin/main"))
	_, _, hydrations = f.server.stats()
	require.EqualValues(t, 1, hydrations) // multi-round negotiation is transparently forwarded
	third := filepath.Join(t.TempDir(), "third")
	f.git(t, "", "clone", "--quiet", f.base, third)
	_, _, hydrations = f.server.stats()
	require.EqualValues(t, 2, hydrations)
}

// A ref advertisement past max_refs_bytes does not fail the session: the
// client gets it whole and talks to the origin from there, as over HTTP.
func TestSSHClonePassesOnWhenRefsExceedTheLimit(t *testing.T) {
	// The capability advertisement stays under the limit; the ls-refs
	// answer for a hundred tags does not.
	f := newSSHFixture(t, func(c *config.Config) { c.MaxRefsBytes = 4096 })
	for i := range 100 {
		gitFixture(t, f.work, "tag", fmt.Sprintf("v%03d", i))
	}
	gitFixture(t, f.work, "push", "-q", f.repo, "--tags")

	first := filepath.Join(t.TempDir(), "first")
	f.git(t, "", "clone", "--quiet", f.base, first)
	require.Equal(t, gitFixture(t, f.work, "rev-parse", "HEAD"), gitFixture(t, first, "rev-parse", "origin/main"))
	local, forwarded, _ := f.server.stats()
	require.Zero(t, local, "a session passed on was counted as served locally")
	require.Positive(t, forwarded)
}

// pktLine frames one protocol v2 line.
func pktLine(line string) string {
	return fmt.Sprintf("%04x%s", len(line)+4, line)
}

// readToFlush reads pkt-lines from r up to and including a flush packet.
func readToFlush(t *testing.T, r io.Reader) {
	t.Helper()
	for {
		header := make([]byte, 4)
		_, err := io.ReadFull(r, header)
		require.NoError(t, err)
		n, err := strconv.ParseUint(string(header), 16, 16)
		require.NoError(t, err)
		if n == 0 {
			return
		}
		_, err = io.CopyN(io.Discard, r, int64(n-4))
		require.NoError(t, err)
	}
}

// A client that stops reading is cut by the write idle timeout, not left
// until the request deadline: once the SSH window is full, a write waits
// inside the library, where the socket's write deadline never fires.
func TestSSHClientThatStopsReadingIsCutByTheWriteIdleTimeout(t *testing.T) {
	f := newSSHFixture(t, func(c *config.Config) { c.WriteIdleTimeout = "300ms" })
	// A response past the client's 2 MiB channel window, of data that does
	// not compress.
	random := make([]byte, 3<<20)
	_, err := rand.Read(random)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(f.work, "big"), random, 0600))
	gitFixture(t, f.work, "add", "big")
	gitFixture(t, f.work, "commit", "-q", "-m", "big")
	gitFixture(t, f.work, "push", "-q", f.repo, "main")

	address, _, _ := strings.Cut(strings.TrimPrefix(f.base, "ssh://git@"), "/")
	callback, err := knownhosts.New(f.known)
	require.NoError(t, err)
	client, err := ssh.Dial("tcp", address, &ssh.ClientConfig{User: "git", Auth: []ssh.AuthMethod{ssh.Password("fixture-token")}, HostKeyCallback: callback, Timeout: 5 * time.Second})
	require.NoError(t, err)
	defer client.Close()
	session, err := client.NewSession()
	require.NoError(t, err)
	defer session.Close()
	require.NoError(t, session.Setenv("GIT_PROTOCOL", "version=2"))
	// The pipes have to be in place before Start, which wires the ones
	// left unset to discarding buffers.
	stdout, err := session.StdoutPipe()
	require.NoError(t, err)
	stdin, err := session.StdinPipe()
	require.NoError(t, err)
	require.NoError(t, session.Start("git-upload-pack 'Group/Repo.git'"))
	// What git does up to the pack: the advertisement, one ls-refs, then a
	// fetch for the tip.
	reader := bufio.NewReader(stdout)
	readToFlush(t, reader)
	fmt.Fprint(stdin, pktLine("command=ls-refs\n")+"0001"+pktLine("symrefs\n")+"0000")
	readToFlush(t, reader)
	fmt.Fprint(stdin, pktLine("command=fetch\n")+"0001"+pktLine("want "+gitFixture(t, f.work, "rev-parse", "HEAD")+"\n")+pktLine("done\n")+"0000")
	require.NoError(t, stdin.Close())

	// Nothing reads the pack from here on.
	started := time.Now()
	done := make(chan error, 1)
	go func() { done <- session.Wait() }()
	select {
	case err := <-done:
		require.Error(t, err, "a client that stopped reading got a clean exit")
	case <-time.After(15 * time.Second):
		t.Fatal("a client that stopped reading kept its session until the request deadline")
	}
	require.Less(t, time.Since(started), 10*time.Second)
}

func TestSSHShallowCloneAndRevocation(t *testing.T) {
	f := newSSHFixture(t)
	shallow := filepath.Join(t.TempDir(), "shallow")
	f.git(t, "", "clone", "--quiet", "--depth", "1", f.base, shallow)
	require.Equal(t, "true", gitFixture(t, shallow, "rev-parse", "--is-shallow-repository"))
	// Shallow fetches serve locally and enter the response pack cache;
	// only a revoked credential must still fail below.
	local, _, _ := f.server.stats()
	require.Greater(t, local, uint64(0), "shallow clone did not serve locally")
	f.denied.Store(true)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	callback, err := knownhosts.New(f.known)
	require.NoError(t, err)
	u := strings.TrimPrefix(f.base, "ssh://git@")
	address, _, _ := strings.Cut(u, "/")
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", address)
	require.NoError(t, err)
	defer conn.Close()
	cc, chans, requests, err := ssh.NewClientConn(conn, address, &ssh.ClientConfig{User: "git", Auth: []ssh.AuthMethod{ssh.Password("fixture-token")}, HostKeyCallback: callback})
	require.NoError(t, err)
	client := ssh.NewClient(cc, chans, requests)
	defer client.Close()
	session, err := client.NewSession()
	require.NoError(t, err)
	defer session.Close()
	_, err = session.CombinedOutput("git-upload-pack 'Group/Repo.git'")
	require.Error(t, err)
}

func TestSSHCommandValidation(t *testing.T) {
	for _, command := range []string{"sh", "git-upload-pack '../repo'", "git-upload-pack 'repo; echo unsafe'", "git-upload-pack '/../../absolute'", "git-upload-pack 'Group/Repo' extra"} {
		_, err := parseCommand(command)
		require.Error(t, err, command)
	}
	command, err := parseCommand("git-upload-pack 'Group/Repo'")
	require.NoError(t, err)
	require.Equal(t, "Group/Repo.git", command.repo)
}

func TestSSHRejectsPublicKeyAuthenticationWithExplanation(t *testing.T) {
	f := newSSHFixture(t)
	signer, key := hostKey(t, t.TempDir(), "client-key")
	address, _, _ := strings.Cut(strings.TrimPrefix(f.base, "ssh://git@"), "/")
	callback, err := knownhosts.New(f.known)
	require.NoError(t, err)

	t.Run("Go client", func(t *testing.T) {
		var banners []string
		client, err := ssh.Dial("tcp", address, &ssh.ClientConfig{
			User:            "git",
			Auth:            []ssh.AuthMethod{ssh.PublicKeys(signer)},
			HostKeyCallback: callback,
			Timeout:         5 * time.Second,
			BannerCallback: func(message string) error {
				banners = append(banners, message)
				return nil
			},
		})
		if client != nil {
			client.Close()
		}
		require.Error(t, err)
		require.Equal(t, []string{passwordOnlyBanner}, banners)
	})

	t.Run("OpenSSH client", func(t *testing.T) {
		host, port, err := net.SplitHostPort(address)
		require.NoError(t, err)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "ssh", "-F", os.DevNull,
			"-o", "StrictHostKeyChecking=yes", "-o", "UserKnownHostsFile="+f.known,
			"-o", "BatchMode=yes", "-o", "IdentitiesOnly=yes",
			"-o", "PreferredAuthentications=publickey", "-o", "PasswordAuthentication=no",
			"-o", "KbdInteractiveAuthentication=no", "-o", "ConnectTimeout=5",
			"-i", key, "-p", port, "git@"+host, "git-upload-pack 'Group/Repo.git'")
		cmd.Env = nativegit.Environment(nil)
		output, err := cmd.CombinedOutput()
		require.NoError(t, ctx.Err())
		var exit *exec.ExitError
		require.ErrorAs(t, err, &exit)
		require.Equal(t, 255, exit.ExitCode())
		require.Contains(t, string(output), strings.TrimSpace(passwordOnlyBanner))
		require.Contains(t, string(output), "Permission denied (password)")
	})

	require.Zero(t, f.connections.Load(), "public-key-only clients reached the origin")
	local, forwarded, hydrations := f.server.stats()
	require.Zero(t, local)
	require.Zero(t, forwarded)
	require.Zero(t, hydrations)
}

func TestSSHPasswordFallbackWithPublicKeyConfigured(t *testing.T) {
	f := newSSHFixture(t)
	signer, _ := hostKey(t, t.TempDir(), "client-key")
	address, _, _ := strings.Cut(strings.TrimPrefix(f.base, "ssh://git@"), "/")
	callback, err := knownhosts.New(f.known)
	require.NoError(t, err)
	var banners []string
	client, err := ssh.Dial("tcp", address, &ssh.ClientConfig{
		User:            "git",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(signer), ssh.Password("fixture-token")},
		HostKeyCallback: callback,
		Timeout:         5 * time.Second,
		BannerCallback: func(message string) error {
			banners = append(banners, message)
			return nil
		},
	})
	require.NoError(t, err)
	client.Close()
	require.Equal(t, []string{passwordOnlyBanner}, banners)
	f.git(t, "", "clone", "--quiet", f.base, filepath.Join(t.TempDir(), "clone"))
	local, _, hydrations := f.server.stats()
	require.EqualValues(t, 1, local)
	require.EqualValues(t, 1, hydrations)
}

func TestSSHAcceptNewCloneAndChangedKeyRejection(t *testing.T) {
	known := filepath.Join(t.TempDir(), "trust", "known_hosts")
	f := newSSHFixture(t, func(c *config.Config) {
		c.SSH.Upstream.KnownHosts = known
		c.SSH.Upstream.HostKeyPolicy = config.SSHHostKeyAcceptNew
	})
	f.git(t, "", "clone", "--quiet", f.base, filepath.Join(t.TempDir(), "cold"))
	data, err := os.ReadFile(known)
	require.NoError(t, err)
	require.Len(t, strings.Split(strings.TrimSpace(string(data)), "\n"), 1)
	f.git(t, "", "clone", "--quiet", f.base, filepath.Join(t.TempDir(), "warm"))
	after, err := os.ReadFile(known)
	require.NoError(t, err)
	require.Equal(t, data, after)
	local, _, hydrations := f.server.stats()
	require.EqualValues(t, 2, local)
	require.EqualValues(t, 1, hydrations)
	other, _ := hostKey(t, t.TempDir(), "other")
	wrong := []byte(knownhosts.Line([]string{knownhosts.Normalize(f.server.cfg.SSH.Upstream.Address)}, other.PublicKey()) + "\n")
	require.NoError(t, os.WriteFile(known, wrong, 0600))
	before := f.passwordAttempts.Load()
	require.Contains(t, rejectedSSHUploadPack(t, f), "origin SSH host key check failed")
	require.Equal(t, before, f.passwordAttempts.Load(), "password was submitted despite a changed host key")
	after, err = os.ReadFile(known)
	require.NoError(t, err)
	require.Equal(t, wrong, after, "the changed host key was silently replaced")
	local, _, hydrations = f.server.stats()
	require.EqualValues(t, 2, local)
	require.EqualValues(t, 1, hydrations)
}

func TestSSHAcceptNewWriteFailureDoesNotSubmitPassword(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses read-only directory permissions")
	}
	dir := t.TempDir()
	known := filepath.Join(dir, "known_hosts")
	require.NoError(t, os.WriteFile(known, nil, 0600))
	require.NoError(t, os.Chmod(dir, 0500))
	defer os.Chmod(dir, 0700)
	f := newSSHFixture(t, func(c *config.Config) {
		c.SSH.Upstream.KnownHosts = known
		c.SSH.Upstream.HostKeyPolicy = config.SSHHostKeyAcceptNew
	})
	require.Contains(t, rejectedSSHUploadPack(t, f), "origin SSH host key check failed")
	require.Zero(t, f.passwordAttempts.Load(), "password was submitted before trust was persisted")
	data, err := os.ReadFile(known)
	require.NoError(t, err)
	require.Empty(t, data)
}

func rejectedSSHUploadPack(t *testing.T, f *sshFixture) string {
	t.Helper()
	address, _, _ := strings.Cut(strings.TrimPrefix(f.base, "ssh://git@"), "/")
	callback, err := knownhosts.New(f.known)
	require.NoError(t, err)
	client, err := ssh.Dial("tcp", address, &ssh.ClientConfig{User: "git", Auth: []ssh.AuthMethod{ssh.Password("fixture-token")}, HostKeyCallback: callback, Timeout: 5 * time.Second})
	require.NoError(t, err)
	defer client.Close()
	session, err := client.NewSession()
	require.NoError(t, err)
	defer session.Close()
	output, err := session.CombinedOutput("git-upload-pack 'Group/Repo.git'")
	require.Error(t, err)
	return string(output)
}
