package main

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"gitlab.com/banyan-vcs/git-cdn/internal/config"
)

// A stop is exercised through run with the context the signal handler
// cancels, so these tests also run on Windows, where a child cannot be
// sent SIGTERM. Both frontends sit in front of an origin that holds every
// response open after its first bytes, until the test lets it finish.

const packHead = "first part of the pack\n"

var packTail = strings.Repeat("pack data\n", 8<<10)

type logEntry struct {
	level   slog.Level
	message string
	attrs   map[string]string
}

// logCapture keeps every record of the service log so a test can read a
// listening address and what a stop reported.
type logCapture struct {
	mu      sync.Mutex
	entries []logEntry
	updates chan struct{}
}

func newLogCapture() *logCapture {
	return &logCapture{updates: make(chan struct{}, 64)}
}

func (c *logCapture) Enabled(context.Context, slog.Level) bool { return true }

func (c *logCapture) Handle(_ context.Context, record slog.Record) error {
	entry := logEntry{level: record.Level, message: record.Message, attrs: map[string]string{}}
	record.Attrs(func(attr slog.Attr) bool {
		entry.attrs[attr.Key] = attr.Value.String()
		return true
	})
	c.mu.Lock()
	c.entries = append(c.entries, entry)
	c.mu.Unlock()
	select {
	case c.updates <- struct{}{}:
	default:
	}
	return nil
}

// Bound attributes are dropped: the records a test reads are logged by
// the daemon itself, unbound.
func (c *logCapture) WithAttrs([]slog.Attr) slog.Handler { return c }
func (c *logCapture) WithGroup(string) slog.Handler      { return c }

func (c *logCapture) atLevel(level slog.Level) []logEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	var found []logEntry
	for _, entry := range c.entries {
		if entry.level >= level {
			found = append(found, entry)
		}
	}
	return found
}

// matching returns the records whose message begins with prefix.
func (c *logCapture) matching(prefix string) []logEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	var found []logEntry
	for _, entry := range c.entries {
		if strings.HasPrefix(entry.message, prefix) {
			found = append(found, entry)
		}
	}
	return found
}

// daemon is the serve command on ephemeral ports, with the addresses it
// reports in its log.
type daemon struct {
	logs    *logCapture
	http    string // host:port of the git frontend
	ssh     string // host:port of the SSH frontend, empty when disabled
	stop    context.CancelFunc
	stopped chan struct{}
	err     error
}

type daemonOptions struct {
	origin  string
	release func() // unblocks an origin response before the cleanup stops the daemon
	ssh     *config.SSH
	tls     bool // the git frontend listens with TLS
}

func startDaemon(t *testing.T, options daemonOptions) *daemon {
	t.Helper()
	// The admin listener takes an explicit port, unlike the frontends.
	admin := freePort(t)
	c := config.Config{Mode: config.ModeSingle, Listen: "127.0.0.1:0", CacheDir: filepath.Join(t.TempDir(), "cache"), AdminListen: &admin,
		Upstream: &config.Upstream{URL: options.origin}, SSH: options.ssh}
	if options.tls {
		c.TLSCert, c.TLSKey = newTLSCertificate(t)
	}
	path := filepath.Join(t.TempDir(), "config.yaml")
	data, err := yaml.Marshal(c)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0600))
	d := &daemon{logs: newLogCapture(), stopped: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	d.stop = cancel
	go func() {
		d.err = run(ctx, cancel, slog.New(d.logs), path)
		close(d.stopped)
	}()
	t.Cleanup(func() {
		cancel()
		if options.release != nil {
			options.release()
		}
		select {
		case <-d.stopped:
		case <-time.After(shutdownGrace + 30*time.Second):
			t.Error("the daemon did not stop")
		}
	})
	d.http = d.await(t, "git CDN listening").attrs["address"]
	if options.ssh != nil {
		d.ssh = d.await(t, "git CDN SSH listening").attrs["address"]
	}
	return d
}

// await returns the record with the message. A daemon that exits first
// fails the test with its error instead of a timeout.
func (d *daemon) await(t *testing.T, message string) logEntry {
	t.Helper()
	for {
		d.logs.mu.Lock()
		for _, entry := range d.logs.entries {
			if entry.message == message {
				d.logs.mu.Unlock()
				return entry
			}
		}
		d.logs.mu.Unlock()
		select {
		case <-d.logs.updates:
		case <-d.stopped:
			t.Fatalf("the daemon stopped before logging %q: %v", message, d.err)
		case <-time.After(15 * time.Second):
			t.Fatalf("the daemon never logged %q", message)
		}
	}
}

func (d *daemon) wait(t *testing.T) error {
	t.Helper()
	select {
	case <-d.stopped:
		return d.err
	case <-time.After(30 * time.Second):
		t.Fatal("the daemon did not stop")
		return nil
	}
}

// freePort reserves a loopback port and releases it for the daemon.
func freePort(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := listener.Addr().String()
	require.NoError(t, listener.Close())
	return address
}

// awaitClosed waits until address stops accepting connections: the
// listeners are the first thing a stop closes.
func awaitClosed(t *testing.T, address string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		conn, err := net.DialTimeout("tcp", address, 2*time.Second)
		if err != nil {
			return
		}
		conn.Close()
		if time.Now().After(deadline) {
			t.Fatalf("%s still accepts connections after the stop", address)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// holdOnce returns a channel the origin waits on and a release that may
// be called more than once.
func holdOnce() (<-chan struct{}, func()) {
	hold := make(chan struct{})
	var once sync.Once
	return hold, func() { once.Do(func() { close(hold) }) }
}

// slowHTTPOrigin answers each upload-pack with the head of a pack and
// then holds the response. started receives once per response held.
func slowHTTPOrigin(t *testing.T) (url string, release func(), started <-chan struct{}) {
	t.Helper()
	hold, release := holdOnce()
	held := make(chan struct{}, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
		io.WriteString(w, packHead)
		w.(http.Flusher).Flush()
		held <- struct{}{}
		<-hold
		io.WriteString(w, packTail)
	}))
	t.Cleanup(server.Close)
	t.Cleanup(release)
	return server.URL, release, held
}

func newHostKey(t *testing.T, dir string) (ssh.Signer, string) {
	t.Helper()
	_, private, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer, err := ssh.NewSignerFromKey(private)
	require.NoError(t, err)
	block, err := ssh.MarshalPrivateKey(private, "test")
	require.NoError(t, err)
	path := filepath.Join(dir, "host-key")
	require.NoError(t, os.WriteFile(path, pem.EncodeToMemory(block), 0600))
	return signer, path
}

// newTLSCertificate writes a self-signed certificate for the loopback
// address and its key, and returns their paths.
func newTLSCertificate(t *testing.T) (cert, key string) {
	t.Helper()
	_, private, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	template := x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "localhost"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}}
	der, err := x509.CreateCertificate(rand.Reader, &template, &template, private.Public(), private)
	require.NoError(t, err)
	block, err := x509.MarshalPKCS8PrivateKey(private)
	require.NoError(t, err)
	dir := t.TempDir()
	cert, key = filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	require.NoError(t, os.WriteFile(cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0600))
	require.NoError(t, os.WriteFile(key, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: block}), 0600))
	return cert, key
}

// slowSSHOrigin is an upload-pack origin that answers each session with
// the head of a pack and then holds the stream.
func slowSSHOrigin(t *testing.T) (settings *config.SSHUpstream, release func(), started <-chan struct{}) {
	t.Helper()
	signer, _ := newHostKey(t, t.TempDir())
	hold, release := holdOnce()
	held := make(chan struct{}, 8)
	serverConfig := &ssh.ServerConfig{PasswordCallback: func(_ ssh.ConnMetadata, password []byte) (*ssh.Permissions, error) {
		if string(password) != "token" {
			return nil, errors.New("denied")
		}
		return &ssh.Permissions{}, nil
	}}
	serverConfig.AddHostKey(signer)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				server, channels, requests, err := ssh.NewServerConn(conn, serverConfig)
				if err != nil {
					return
				}
				defer server.Close()
				go ssh.DiscardRequests(requests)
				for incoming := range channels {
					channel, requests, err := incoming.Accept()
					if err != nil {
						continue
					}
					go func() {
						defer channel.Close()
						for request := range requests {
							if request.Type != "exec" {
								request.Reply(false, nil)
								continue
							}
							request.Reply(true, nil)
							go ssh.DiscardRequests(requests)
							io.WriteString(channel, packHead)
							held <- struct{}{}
							<-hold
							io.WriteString(channel, packTail)
							channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
							return
						}
					}()
				}
			}()
		}
	}()
	t.Cleanup(func() { listener.Close() })
	t.Cleanup(release)
	dir := t.TempDir()
	known := filepath.Join(dir, "known-hosts")
	line := knownhosts.Line([]string{knownhosts.Normalize(listener.Addr().String())}, signer.PublicKey())
	require.NoError(t, os.WriteFile(known, []byte(line+"\n"), 0600))
	return &config.SSHUpstream{Address: listener.Addr().String(), User: "git", KnownHosts: known}, release, held
}

type transfer struct {
	body string
	err  error
}

// uploadPack requests a pack over HTTP without announcing protocol v2,
// which git-cdn streams through to the origin.
func uploadPack(t *testing.T, address string) <-chan transfer {
	t.Helper()
	done := make(chan transfer, 1)
	go func() {
		response, err := http.Post("http://"+address+"/Group/Repo.git/git-upload-pack", "application/x-git-upload-pack-request", strings.NewReader("0000"))
		if err != nil {
			done <- transfer{err: err}
			return
		}
		defer response.Body.Close()
		// The head arrives first and on its own; reading it proves the
		// response is committed and streaming.
		reader := bufio.NewReader(response.Body)
		head := make([]byte, len(packHead))
		if _, err := io.ReadFull(reader, head); err != nil {
			done <- transfer{err: err}
			return
		}
		rest, err := io.ReadAll(reader)
		done <- transfer{body: string(head) + string(rest), err: err}
	}()
	return done
}

// uploadPackOverSSH runs git-upload-pack on the SSH frontend, trusting
// the host key the fixture generated.
func uploadPackOverSSH(t *testing.T, address string, hostKey ssh.Signer) <-chan transfer {
	t.Helper()
	known := filepath.Join(t.TempDir(), "known-hosts")
	line := knownhosts.Line([]string{knownhosts.Normalize(address)}, hostKey.PublicKey())
	require.NoError(t, os.WriteFile(known, []byte(line+"\n"), 0600))
	trust, err := knownhosts.New(known)
	require.NoError(t, err)
	client, err := ssh.Dial("tcp", address, &ssh.ClientConfig{User: "git", Auth: []ssh.AuthMethod{ssh.Password("token")}, HostKeyCallback: trust, Timeout: 5 * time.Second})
	require.NoError(t, err)
	t.Cleanup(func() { client.Close() })
	session, err := client.NewSession()
	require.NoError(t, err)
	stdout, err := session.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, session.Start("git-upload-pack 'Group/Repo.git'"))
	done := make(chan transfer, 1)
	go func() {
		body, readErr := io.ReadAll(stdout)
		err := errors.Join(readErr, session.Wait())
		done <- transfer{body: string(body), err: err}
	}()
	return done
}

// awaitHeld fails unless the origin reports a response in flight.
func awaitHeld(t *testing.T, started <-chan struct{}, done <-chan transfer) {
	t.Helper()
	select {
	case <-started:
	case transfer := <-done:
		t.Fatalf("the transfer ended before the stop: %+v", transfer)
	case <-time.After(15 * time.Second):
		t.Fatal("the origin never answered")
	}
}

func TestStopLetsInFlightResponseFinish(t *testing.T) {
	origin, release, started := slowHTTPOrigin(t)
	d := startDaemon(t, daemonOptions{origin: origin, release: release})
	done := uploadPack(t, d.http)
	awaitHeld(t, started, done)

	// The stop must be under way before the origin resumes.
	d.stop()
	awaitClosed(t, d.http)
	release()

	select {
	case got := <-done:
		require.NoError(t, got.err, "the stop interrupted the response")
		require.Equal(t, packHead+packTail, got.body)
	case <-time.After(15 * time.Second):
		t.Fatal("the response never finished")
	}
	require.NoError(t, d.wait(t))
	require.Empty(t, d.logs.atLevel(slog.LevelWarn), "a stop within the grace logged a warning")
}

func TestStopLetsInFlightSSHSessionFinish(t *testing.T) {
	upstream, release, started := slowSSHOrigin(t)
	hostKey, key := newHostKey(t, t.TempDir())
	d := startDaemon(t, daemonOptions{origin: "http://127.0.0.1:1", release: release,
		ssh: &config.SSH{Listen: "127.0.0.1:0", HostKey: key, Upstream: upstream}})
	done := uploadPackOverSSH(t, d.ssh, hostKey)
	awaitHeld(t, started, done)

	d.stop()
	awaitClosed(t, d.ssh)
	// A daemon that does not wait for its sessions has returned by now,
	// and closing them cut this one.
	time.Sleep(100 * time.Millisecond)
	release()

	select {
	case got := <-done:
		require.NoError(t, got.err, "the stop interrupted the session")
		require.Equal(t, packHead+packTail, got.body)
	case <-time.After(15 * time.Second):
		t.Fatal("the session never finished")
	}
	require.NoError(t, d.wait(t))
	require.Empty(t, d.logs.atLevel(slog.LevelWarn), "a stop within the grace logged a warning")
}

// What outlives the grace is cut, and the daemon still leaves.
func TestStopCutsWhatOutlivesTheGrace(t *testing.T) {
	shutdownGrace = 300 * time.Millisecond
	t.Cleanup(func() { shutdownGrace = 15 * time.Second })

	origin, release, started := slowHTTPOrigin(t)
	d := startDaemon(t, daemonOptions{origin: origin, release: release})
	httpDone := uploadPack(t, d.http)
	awaitHeld(t, started, httpDone)

	stoppedAt := time.Now()
	d.stop()
	require.NoError(t, d.wait(t))
	require.Less(t, time.Since(stoppedAt), 10*time.Second, "a response outliving the grace kept the daemon up")
	select {
	case got := <-httpDone:
		require.Error(t, got.err, "the response outlived the grace and was not cut")
		require.Equal(t, packHead, got.body)
	case <-time.After(15 * time.Second):
		t.Fatal("the cut response never returned")
	}
	expired := d.await(t, "shutdown grace expired; closing remaining connections")
	require.Equal(t, "1", expired.attrs["active_requests"], "the expired grace did not report the request it cut")
}

func TestStopCutsSSHSessionsThatOutliveTheGrace(t *testing.T) {
	shutdownGrace = 300 * time.Millisecond
	t.Cleanup(func() { shutdownGrace = 15 * time.Second })

	upstream, release, started := slowSSHOrigin(t)
	hostKey, key := newHostKey(t, t.TempDir())
	d := startDaemon(t, daemonOptions{origin: "http://127.0.0.1:1", release: release,
		ssh: &config.SSH{Listen: "127.0.0.1:0", HostKey: key, Upstream: upstream}})
	done := uploadPackOverSSH(t, d.ssh, hostKey)
	awaitHeld(t, started, done)

	stoppedAt := time.Now()
	d.stop()
	require.NoError(t, d.wait(t))
	require.Less(t, time.Since(stoppedAt), 10*time.Second, "a session outliving the grace kept the daemon up")
	select {
	case got := <-done:
		require.Error(t, got.err, "the session outlived the grace and was not cut")
	case <-time.After(15 * time.Second):
		t.Fatal("the cut session never returned")
	}
	expired := d.await(t, "shutdown grace expired; closing SSH sessions")
	require.Equal(t, "1", expired.attrs["sessions"], "the expired grace did not report the session it cut")
}

// When a frontend fails to bind, run closes the listeners it already
// opened on the way out. That close is not a second failure: the binding
// error is the one thing to report.
func TestStartupFailureReportsOnlyTheCause(t *testing.T) {
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { occupied.Close() })
	admin := freePort(t)
	c := config.Config{Mode: config.ModeSingle, Listen: occupied.Addr().String(), CacheDir: filepath.Join(t.TempDir(), "cache"), AdminListen: &admin,
		Upstream: &config.Upstream{URL: "http://127.0.0.1:1"}}
	path := filepath.Join(t.TempDir(), "config.yaml")
	data, err := yaml.Marshal(c)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0600))
	logs := newLogCapture()

	err = run(context.Background(), func() {}, slog.New(logs), path)
	require.Error(t, err)
	require.ErrorContains(t, err, "bind")
	awaitClosed(t, admin)
	// The Serve goroutine notices the closed listener after run returned.
	time.Sleep(200 * time.Millisecond)
	require.Empty(t, logs.atLevel(slog.LevelError), "the cleanup of a listener was reported as its own failure")
}

// net/http reports a TLS handshake that never started through the server's
// ErrorLog. Left to its default, the line went to stderr in plain text
// beside the structured log, and a probe in plain HTTP, or a port scan,
// broke the stream with every connection. It is a debug record now.
func TestTLSHandshakeFailureGoesToTheStructuredLog(t *testing.T) {
	origin := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(origin.Close)
	d := startDaemon(t, daemonOptions{origin: origin.URL, tls: true})

	conn, err := net.Dial("tcp", d.http)
	require.NoError(t, err)
	defer conn.Close()
	_, err = conn.Write([]byte("GET /healthz HTTP/1.1\r\nHost: localhost\r\n\r\n"))
	require.NoError(t, err)
	// The server answers 400 and closes the connection.
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, _ = io.Copy(io.Discard, conn)

	require.Eventually(t, func() bool {
		return len(d.logs.matching("http: TLS handshake error from")) == 1
	}, 5*time.Second, 20*time.Millisecond, "the handshake error did not reach the structured log")
	entry := d.logs.matching("http: TLS handshake error from")[0]
	require.Equal(t, slog.LevelDebug, entry.level)
	require.Contains(t, entry.message, "client sent an HTTP request to an HTTPS server")
}

// A panic the server catches in a handler is a defect of this process: it
// stays visible at the default level, where the handshake errors do not.
func TestHTTPServerKeepsHandlerPanicsVisible(t *testing.T) {
	logs := newLogCapture()
	errorLog := newHTTPServer(slog.New(logs)).ErrorLog
	require.NotNil(t, errorLog)
	errorLog.Print("http: Accept error: too many open files; retrying in 5ms")
	errorLog.Printf("http: panic serving 127.0.0.1:1: runtime error\n%s", "stack")
	// HTTP/2, which a Git client speaks to the TLS listener, has its own prefix.
	errorLog.Printf("http2: panic serving 127.0.0.1:1: runtime error\n%s", "stack")

	errors := logs.atLevel(slog.LevelError)
	require.Len(t, errors, 2)
	for _, entry := range errors {
		require.Contains(t, entry.message, "panic serving", "%q", entry.message)
	}
	// The accept error is the other record, and below the default level.
	require.Len(t, logs.atLevel(slog.LevelDebug), 3)
	require.Len(t, logs.atLevel(slog.LevelInfo), 2)
}

// queuedPair is a connected pair with bytes waiting at the server: the
// client's receive window is window bytes, far less than what the server
// wrote, so the rest stays in its send queue until the client reads.
func queuedPair(t *testing.T, bytes, window int) (server *drainConn, client *net.TCPConn) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	dialed, err := net.Dial("tcp", listener.Addr().String())
	require.NoError(t, err)
	client = dialed.(*net.TCPConn)
	t.Cleanup(func() { client.Close() })
	require.NoError(t, client.SetReadBuffer(window))
	accepted, err := listener.Accept()
	require.NoError(t, err)
	tcp := accepted.(*net.TCPConn)
	require.NoError(t, tcp.SetWriteBuffer(1<<20))
	server = &drainConn{Conn: tcp, listener: &drainListener{}}
	_, err = server.Write(make([]byte, bytes))
	require.NoError(t, err)
	// Let the kernel send what the window takes before the close.
	time.Sleep(50 * time.Millisecond)
	return server, client
}

// skipUnlessTheCloseWaits skips a test that asserts a close blocks until
// the kernel has delivered: the lingering close is set on Linux only.
func skipUnlessTheCloseWaits(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("the lingering close is set on Linux only")
	}
}

// After the stop signal a connection that closes waits, within the grace
// that is left, for the kernel to hand over what was written. Before the
// signal, and once the grace is over, a close is a plain close. A wait
// that runs out left bytes behind and is counted.
func TestStoppingConnectionsFinishSendingBeforeTheyClose(t *testing.T) {
	t.Run("before the signal", func(t *testing.T) {
		server, _ := queuedPair(t, 256<<10, 4096)
		started := time.Now()
		require.NoError(t, server.Close())
		require.Less(t, time.Since(started), 500*time.Millisecond)
		require.Zero(t, server.listener.undelivered.Load())
	})
	t.Run("delivered within the grace", func(t *testing.T) {
		// A window of a few kilobytes would pace the delivery by delayed
		// window updates; the wider one still leaves most of the bytes queued.
		server, client := queuedPair(t, 256<<10, 64<<10)
		server.listener.stop(6 * time.Second)
		closed := make(chan error, 1)
		go func() { closed <- server.Close() }()
		time.Sleep(300 * time.Millisecond)
		received, err := io.Copy(io.Discard, client)
		require.NoError(t, err)
		require.EqualValues(t, 256<<10, received)
		select {
		case err := <-closed:
			require.NoError(t, err)
		case <-time.After(2 * time.Second):
			t.Fatal("the close outlasted the delivery")
		}
		require.Zero(t, server.listener.undelivered.Load(), "a delivered response was counted as lost")
	})
	t.Run("never delivered", func(t *testing.T) {
		skipUnlessTheCloseWaits(t)
		server, _ := queuedPair(t, 256<<10, 4096)
		server.listener.stop(2 * time.Second)
		started := time.Now()
		_ = server.Close()
		took := time.Since(started)
		require.GreaterOrEqual(t, took, 1500*time.Millisecond, "the close did not wait for the grace")
		require.Less(t, took, 6*time.Second)
		require.EqualValues(t, 1, server.listener.undelivered.Load())
	})
	t.Run("a second close waits for the first", func(t *testing.T) {
		// Shutdown and the connection's own loop both close an idle
		// connection at a stop. The one that arrives second must not report
		// the connection closed while the first still waits on the network.
		skipUnlessTheCloseWaits(t)
		server, _ := queuedPair(t, 256<<10, 4096)
		server.listener.stop(2 * time.Second)
		closed := make(chan error, 2)
		go func() { closed <- server.Close() }()
		time.Sleep(300 * time.Millisecond)
		go func() { closed <- server.Close() }()
		select {
		case <-closed:
			t.Fatal("a second close returned while the first still waited")
		case <-time.After(time.Second):
		}
		<-closed
		<-closed
		require.EqualValues(t, 1, server.listener.undelivered.Load(), "the closed connection was counted twice")
	})
	t.Run("half-close", func(t *testing.T) {
		// The standard server half-closes a connection it answered before
		// the request body was read; the wrapper keeps offering that.
		server, client := queuedPair(t, 256<<10, 64<<10)
		require.NoError(t, server.CloseWrite())
		received, err := io.Copy(io.Discard, client)
		require.NoError(t, err)
		require.EqualValues(t, 256<<10, received)
		require.NoError(t, server.Close())
	})
	t.Run("after the grace", func(t *testing.T) {
		server, _ := queuedPair(t, 256<<10, 4096)
		server.listener.stop(time.Nanosecond)
		time.Sleep(10 * time.Millisecond)
		started := time.Now()
		require.NoError(t, server.Close())
		require.Less(t, time.Since(started), 500*time.Millisecond)
		require.Zero(t, server.listener.undelivered.Load())
	})
}

// A response the daemon has written is not necessarily delivered: on a
// slow link the kernel still holds part of it. A stop must not take those
// bytes away with the process. The client's receive window is smaller than
// the response, so part of it stays queued at the daemon once the handler
// has written it all, and the daemon leaves only after the client has it.
// Both halves of that are Linux: its send buffer takes the whole response
// while the client waits, and its close is the one that waits.
func TestStopLetsAWrittenResponseReachItsClient(t *testing.T) {
	skipUnlessTheCloseWaits(t)
	body := strings.Repeat("pack data\n", 72<<10)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(origin.Close)
	d := startDaemon(t, daemonOptions{origin: origin.URL})

	client, err := net.Dial("tcp", d.http)
	require.NoError(t, err)
	defer client.Close()
	require.NoError(t, client.(*net.TCPConn).SetReadBuffer(64<<10))
	_, err = fmt.Fprintf(client, "POST /Group/Repo.git/git-upload-pack HTTP/1.1\r\nHost: %s\r\nContent-Type: application/x-git-upload-pack-request\r\nContent-Length: 4\r\n\r\n0000", d.http)
	require.NoError(t, err)
	completed := d.await(t, "repository request completed")
	written, err := strconv.ParseInt(completed.attrs["response_bytes"], 10, 64)
	require.NoError(t, err)
	// The summary alone cannot say why a transfer ended early. The
	// passthrough records carry what the origin sent and the side that
	// stopped, and the failures name their phase.
	require.GreaterOrEqual(t, written, int64(len(body)), "the response was not written whole: %v\npassthrough: %v\nwarnings: %v",
		completed.attrs, d.logs.matching("upstream passthrough"), d.logs.atLevel(slog.LevelWarn))

	d.stop()
	select {
	case <-d.stopped:
		t.Fatalf("the daemon left while the response was still queued: %v", d.logs.atLevel(slog.LevelWarn))
	case <-time.After(500 * time.Millisecond):
	}
	response, err := http.ReadResponse(bufio.NewReader(client), nil)
	require.NoError(t, err)
	received, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	require.Equal(t, body, string(received))
	require.NoError(t, d.wait(t))
	warnings := d.logs.atLevel(slog.LevelWarn)
	require.Empty(t, warnings, "%v", warnings)
}
