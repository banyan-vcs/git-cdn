package sshproxy

import (
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	"gitlab.com/banyan-vcs/git-cdn/internal/config"
)

// entries returns the captured records with the message.
func (h *summaryHandler) entriesWith(message string) []map[string]any {
	h.mu.Lock()
	defer h.mu.Unlock()
	var found []map[string]any
	for _, entry := range h.entries {
		if entry["msg"] == message {
			found = append(found, entry)
		}
	}
	return found
}

func dialIdle(t *testing.T, address string) *ssh.Client {
	t.Helper()
	client, err := ssh.Dial("tcp", address, &ssh.ClientConfig{
		User:            "git",
		Auth:            []ssh.AuthMethod{ssh.Password("secret")},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         2 * time.Second,
	})
	require.NoError(t, err)
	t.Cleanup(func() { client.Close() })
	return client
}

func TestPreExecGraceClosesIdlePostHandshakeConnection(t *testing.T) {
	previous := preExecGrace.Swap(int64(150 * time.Millisecond))
	t.Cleanup(func() { preExecGrace.Store(previous) })

	f := newSSHFixture(t)
	u, err := url.Parse(f.base)
	require.NoError(t, err)
	client := dialIdle(t, u.Host)

	// Stay connected without sending exec (even sending keepalives); the
	// pre-exec grace must close the connection and free its slot.
	done := make(chan error, 1)
	go func() { done <- client.Wait() }()
	_, _, _ = client.SendRequest("keepalive@openssh.com", true, nil)

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("idle post-handshake connection outlived preExecGrace")
	}
}

// The close is explained in the log, with the source address to follow up
// on.
func TestPreExecGraceCloseIsLogged(t *testing.T) {
	previous := preExecGrace.Swap(int64(150 * time.Millisecond))
	t.Cleanup(func() { preExecGrace.Store(previous) })

	capture := &summaryHandler{}
	f := newSSHFixtureOptions(t, nil, []Option{WithLogger(slog.New(capture))})
	u, err := url.Parse(f.base)
	require.NoError(t, err)
	client := dialIdle(t, u.Host)
	done := make(chan error, 1)
	go func() { done <- client.Wait() }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("idle post-handshake connection outlived preExecGrace")
	}

	// handle logs after its sessions are joined, which trails the close.
	require.Eventually(t, func() bool {
		closed := capture.entriesWith("SSH connection closed without an exec")
		return len(closed) == 1 && closed[0]["reason"] == "pre_exec_grace" && closed[0]["remote_ip"] == "127.0.0.1"
	}, 5*time.Second, 10*time.Millisecond, "the pre-exec close was not explained: %v", capture.entriesWith("SSH connection closed without an exec"))
}

// A connection past the limit is closed at once. Every refusal is counted
// in the backend's metric; the log keeps one line per window with the
// number folded since, instead of a line per attempt.
func TestConnectionLimitRefusalsAreCountedAndFolded(t *testing.T) {
	capture := &summaryHandler{}
	f := newSSHFixtureOptions(t, nil, []Option{WithLogger(slog.New(capture))}, func(c *config.Config) { c.SSH.MaxConnections = 1 })
	u, err := url.Parse(f.base)
	require.NoError(t, err)

	// A connection that never completes its handshake holds the only slot.
	holder, err := net.Dial("tcp", u.Host)
	require.NoError(t, err)
	t.Cleanup(func() { holder.Close() })
	require.Eventually(t, func() bool { return f.server.SessionCount() == 1 }, 5*time.Second, 10*time.Millisecond)

	for range 4 {
		conn, err := ssh.Dial("tcp", u.Host, &ssh.ClientConfig{
			User:            "git",
			Auth:            []ssh.AuthMethod{ssh.Password("secret")},
			HostKeyCallback: ssh.InsecureIgnoreHostKey(),
			Timeout:         2 * time.Second,
		})
		if err == nil {
			conn.Close()
		}
		require.Error(t, err, "a connection past the limit was admitted")
	}
	refused := capture.entriesWith("SSH connection refused: connection limit reached")
	require.Len(t, refused, 1, "each refused connection was logged on its own")
	require.NotContains(t, refused[0], "suppressed", "the first line of a window carried a folded count")
	require.EqualValues(t, 1, refused[0]["max_connections"])
	require.Equal(t, "127.0.0.1", refused[0]["remote_ip"])

	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	request.RemoteAddr = "127.0.0.1:40000"
	f.server.backend.ServeHTTP(recorder, request)
	require.Contains(t, recorder.Body.String(), "gitcdn_ssh_refused_connections_total 4\n")
}

func TestLogWindowFoldsRepeats(t *testing.T) {
	var w logWindow
	w.window = time.Minute
	start := time.Unix(1_700_000_000, 0)
	folded, ok := w.allow("limit", start)
	require.True(t, ok)
	require.Zero(t, folded)
	for range 5 {
		folded, ok = w.allow("limit", start.Add(time.Second))
		require.False(t, ok)
		require.Zero(t, folded)
	}
	// Another reason keeps its own window.
	_, ok = w.allow("throttle", start.Add(time.Second))
	require.True(t, ok)
	// The window over, the next pass reports what it folded.
	folded, ok = w.allow("limit", start.Add(time.Minute))
	require.True(t, ok)
	require.EqualValues(t, 5, folded)
	folded, ok = w.allow("limit", start.Add(2*time.Minute))
	require.True(t, ok)
	require.Zero(t, folded, "the folded count was not reset")
}

func TestOriginHandshakeFailureIsNotAuthFailure(t *testing.T) {
	require.True(t, isSSHAuthFailure(errors.New("ssh: handshake failed: ssh: unable to authenticate, attempted methods [none password], no supported methods remain")))
	require.False(t, isSSHAuthFailure(io.EOF))
	require.False(t, isSSHAuthFailure(errors.New("ssh: handshake failed: read tcp 127.0.0.1:1: connection reset by peer")))
	require.False(t, isSSHAuthFailure(&net.OpError{Op: "read", Err: errors.New("i/o timeout")}))
}
