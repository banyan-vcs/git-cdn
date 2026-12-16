package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// perfHeader labels the HTTP requests of one Git command, so the recording
// proxy can hand its exchanges to that command.
const perfHeader = "X-Gitcdn-Perf-Op"

// maxCapture bounds the upload-pack request kept for the replay clients.
const maxCapture = 8 << 20

// exchange is one HTTP request a Git client made through the recording proxy.
type exchange struct {
	method, target string
	command        string // ls-refs or fetch, read from an upload-pack request
	status         int
	ttfb, total    time.Duration
	requestBytes   int64
	bytes          int64
	cache, pack    string
	body           []byte // the upload-pack request, in a capture
	encoding       string // and its Content-Encoding
	probe          bool   // a flush packet alone, which the origin answers empty
}

// measurement summarizes the HTTP exchanges of one client command. The
// figures for the upload-pack come from its first fetch round: the one the
// command was for. What follows it — a later negotiation round, the lazy
// fetch of blobs a partial clone's checkout needs — is counted as
// follow-ups. Git's own ls-refs — with protocol v2 it asks for refs in a
// POST of its own — is counted apart.
type measurement struct {
	ms           int64 // the command's wall time
	ttfb         int64 // the pack's fetch POST: headers after this long
	discovery    int64 // ref advertisement GETs, total
	lsRefs       int   // the client's own ls-refs POSTs
	posts        int   // fetch POSTs, one per negotiation round
	postMs       int64 // fetch POSTs, total
	probes       int   // flush-only POSTs before a request Git posts in chunks
	followups    int   // fetch POSTs after the first
	followBytes  int64 // their responses, total
	bytes        int64
	requestBytes int64
	status       int    // HTTP status of the last exchange
	cache, pack  string // the node's X-GitCDN-* headers of the pack's response
}

type trace struct {
	mu        sync.Mutex
	exchanges []exchange
	active    int // requests being forwarded
}

func (t *trace) enter() {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.active++
	t.mu.Unlock()
}

// settle waits until every request of the operation has been recorded: a
// Git process can exit on the last byte before its proxy exchange is.
func (t *trace) settle() {
	for {
		t.mu.Lock()
		active := t.active
		t.mu.Unlock()
		if active == 0 {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func (t *trace) add(exchange exchange) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.exchanges = append(t.exchanges, exchange)
	t.active--
	t.mu.Unlock()
}

func (t *trace) measure() measurement {
	var m measurement
	if t == nil {
		return m
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	var pack *exchange
	for i := range t.exchanges {
		e := &t.exchanges[i]
		m.bytes += e.bytes
		m.requestBytes += e.requestBytes
		switch {
		case strings.Contains(e.target, "/info/refs"):
			m.discovery += e.total.Milliseconds()
		case e.command == "ls-refs":
			m.lsRefs++
		case e.method == http.MethodPost && e.probe:
			// A request too large to post at once is preceded by a flush
			// packet alone, which the origin answers empty.
			m.probes++
		case e.method == http.MethodPost:
			m.posts++
			m.postMs += e.total.Milliseconds()
			// A lazy fetch can answer with more bytes than the pack the
			// command came for, so the first fetch round names the command.
			if pack == nil {
				pack = e
			} else {
				m.followups++
				m.followBytes += e.bytes
			}
		}
		m.status = e.status
	}
	if pack == nil {
		return m
	}
	m.ttfb = pack.ttfb.Milliseconds()
	m.cache, m.pack = pack.cache, pack.pack
	return m
}

// packetCommand names the command of an upload-pack request's first packet.
func packetCommand(data []byte, encoding string) string {
	if strings.EqualFold(encoding, "gzip") {
		reader, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return ""
		}
		data = data[:0]
		buffer := make([]byte, 128)
		n, _ := io.ReadFull(reader, buffer)
		data = buffer[:n]
	}
	if len(data) < 4 {
		return ""
	}
	size, err := strconv.ParseUint(string(data[:4]), 16, 16)
	if err != nil || size < 4 || int(size) > len(data) {
		return ""
	}
	line, _, _ := strings.Cut(string(data[4:size]), "\n")
	command, ok := strings.CutPrefix(line, "command=")
	if !ok {
		return ""
	}
	return command
}

// request is the upload-pack request a capture took from a real Git client.
type request struct {
	body, encoding string
}

// uploadPack is the fetch request of a capture: the first fetch round.
func (t *trace) uploadPack() *exchange {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for i := range t.exchanges {
		e := &t.exchanges[i]
		if e.body != nil && e.command != "ls-refs" && !e.probe {
			return e
		}
	}
	return nil
}

// recorder is the HTTP proxy every measured Git command goes through,
// whichever end it addresses: the node or the origin directly. It forwards
// unchanged and records each exchange — timing, bytes and the node's
// response headers. A capture operation also keeps its upload-pack request.
type recorder struct {
	transport *http.Transport
	mu        sync.Mutex
	traces    map[string]*trace
	captures  map[string]bool
}

func (r *recorder) begin(id string, capture bool) *trace {
	t := &trace{}
	r.mu.Lock()
	r.traces[id] = t
	if capture {
		r.captures[id] = true
	}
	r.mu.Unlock()
	return t
}

// forget ends an operation: its later requests, if any, are not recorded.
func (r *recorder) forget(id string) {
	r.mu.Lock()
	delete(r.traces, id)
	delete(r.captures, id)
	r.mu.Unlock()
}

func (r *recorder) ServeHTTP(w http.ResponseWriter, httpRequest *http.Request) {
	started := time.Now()
	e := exchange{method: httpRequest.Method, target: httpRequest.URL.Host + httpRequest.URL.RequestURI(), requestBytes: httpRequest.ContentLength, status: http.StatusBadGateway}
	out := httpRequest.Clone(httpRequest.Context())
	out.RequestURI = ""
	out.Header.Del(perfHeader)
	r.mu.Lock()
	id := httpRequest.Header.Get(perfHeader)
	t, capture := r.traces[id], r.captures[id]
	t.enter()
	r.mu.Unlock()
	upload := httpRequest.Method == http.MethodPost && strings.Contains(e.target, "/git-upload-pack")
	if capture && upload {
		if body, err := io.ReadAll(io.LimitReader(httpRequest.Body, maxCapture)); err == nil {
			e.body, e.encoding = body, httpRequest.Header.Get("Content-Encoding")
			e.command = packetCommand(body, e.encoding)
			e.probe = string(body) == "0000"
			out.Body = io.NopCloser(bytes.NewReader(body))
			out.ContentLength = int64(len(body))
		}
	} else if upload {
		// Only the head of the request is held back, to name its command.
		var head [4096]byte
		if n, _ := io.ReadFull(httpRequest.Body, head[:]); n > 0 {
			e.encoding = httpRequest.Header.Get("Content-Encoding")
			e.command = packetCommand(head[:n], e.encoding)
			e.probe = string(head[:n]) == "0000"
			out.Body = io.NopCloser(io.MultiReader(bytes.NewReader(head[:n]), httpRequest.Body))
		}
	}
	response, err := r.transport.RoundTrip(out)
	if err != nil {
		e.total = time.Since(started)
		t.add(e)
		http.Error(w, "perf proxy: cannot reach "+httpRequest.URL.Host, http.StatusBadGateway)
		return
	}
	defer response.Body.Close()
	e.ttfb = time.Since(started)
	e.status = response.StatusCode
	e.cache = response.Header.Get("X-GitCDN-Cache-Status")
	e.pack = response.Header.Get("X-GitCDN-Pack-Cache")
	header := w.Header()
	for name, values := range response.Header {
		switch strings.ToLower(name) {
		case "connection", "keep-alive", "proxy-authenticate", "proxy-connection", "trailer", "transfer-encoding", "upgrade":
			continue
		}
		header[name] = values
	}
	w.WriteHeader(response.StatusCode)
	e.bytes, _ = stream(w, response.Body)
	e.total = time.Since(started)
	t.add(e)
}

// stream copies as the data arrives, so a negotiation round is answered as
// soon as its bytes are in.
func stream(w http.ResponseWriter, body io.Reader) (int64, error) {
	controller := http.NewResponseController(w)
	buffer := make([]byte, 256<<10)
	var total int64
	for {
		n, err := body.Read(buffer)
		if n > 0 {
			written, writeErr := w.Write(buffer[:n])
			total += int64(written)
			controller.Flush()
			if writeErr != nil {
				return total, writeErr
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return total, nil
			}
			return total, err
		}
	}
}

var opCounter atomic.Uint64

// clients runs the measured commands: Git commands through the recording
// proxy, and replays of a recorded upload-pack request.
type clients struct {
	recorder *recorder
	proxy    string
	http     *http.Client
	env      []string
}

func newClients() (*clients, error) {
	r := &recorder{traces: map[string]*trace{}, captures: map[string]bool{}, transport: &http.Transport{
		Proxy:                 nil,
		DialContext:           (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		MaxIdleConns:          256,
		MaxIdleConnsPerHost:   256,
		IdleConnTimeout:       90 * time.Second,
		DisableCompression:    true,
		ExpectContinueTimeout: time.Second,
	}}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	go (&http.Server{Handler: r, ReadHeaderTimeout: time.Minute}).Serve(listener)
	replays := &http.Transport{
		Proxy:               nil,
		DialContext:         (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		MaxIdleConns:        512,
		MaxIdleConnsPerHost: 512,
		IdleConnTimeout:     90 * time.Second,
		DisableCompression:  true,
	}
	return &clients{
		recorder: r,
		proxy:    "http://" + listener.Addr().String(),
		http:     &http.Client{Transport: replays},
		env: []string{
			"PATH=" + os.Getenv("PATH"), "HOME=/root", "LANG=C.UTF-8", "TZ=UTC",
			"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0", "GIT_LFS_SKIP_SMUDGE=1",
		},
	}, nil
}

// run executes a Git command in dir and returns its measurement, the tail
// of its stderr and its exit error. A command that addresses a repository
// over HTTP goes through the recording proxy; a local one is only timed.
func (c *clients) run(dir string, args ...string) (measurement, string, error) {
	m, _, stderr, err := c.runRecorded(dir, fmt.Sprintf("op-%d", opCounter.Add(1)), false, args...)
	return m, stderr, err
}

// runRecorded runs a Git command under an operation ID and returns its
// exchanges with the rest. A capture also keeps the upload-pack request
// the command sends.
func (c *clients) runRecorded(dir, id string, capture bool, args ...string) (measurement, *trace, string, error) {
	trace := c.recorder.begin(id, capture)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	prefix := []string{"-c", "http.proxy=" + c.proxy, "-c", "http.extraHeader=" + perfHeader + ": " + id}
	cmd := exec.CommandContext(ctx, "git", append(prefix, args...)...)
	cmd.Dir = dir
	cmd.Env = c.env
	var problem bytes.Buffer
	cmd.Stderr = &problem
	began := time.Now()
	err := cmd.Run()
	ms := time.Since(began).Milliseconds()
	trace.settle()
	m := trace.measure()
	m.ms = ms
	c.recorder.forget(id)
	text := problem.String()
	if len(text) > 600 {
		text = text[len(text)-600:]
	}
	return m, trace, strings.TrimSpace(text), err
}

// replay sends a recorded fetch to the repository at url: the ref
// discovery, then the upload-pack request a real Git client sent. It reads
// the response and discards it, so a few hundred concurrent replays cost
// the client machine little more than the transfer, where as many Git
// clones would be held up by their own process start and index-pack.
func (c *clients) replay(url string, request *request) (measurement, error) {
	var m measurement
	began := time.Now()
	discovery, _ := http.NewRequest(http.MethodGet, url+"/info/refs?service=git-upload-pack", nil)
	discovery.Header.Set("Git-Protocol", "version=2")
	response, err := c.http.Do(discovery)
	if err != nil {
		return m, err
	}
	io.Copy(io.Discard, response.Body)
	response.Body.Close()
	m.discovery = time.Since(began).Milliseconds()
	m.status = response.StatusCode
	if response.StatusCode != http.StatusOK {
		m.ms = time.Since(began).Milliseconds()
		return m, fmt.Errorf("discovery: HTTP %d", response.StatusCode)
	}
	fetch, _ := http.NewRequest(http.MethodPost, url+"/git-upload-pack", strings.NewReader(request.body))
	fetch.Header.Set("Content-Type", "application/x-git-upload-pack-request")
	fetch.Header.Set("Git-Protocol", "version=2")
	fetch.Header.Set("Accept", "application/x-git-upload-pack-result")
	if request.encoding != "" {
		fetch.Header.Set("Content-Encoding", request.encoding)
	}
	m.requestBytes = int64(len(request.body))
	at := time.Now()
	response, err = c.http.Do(fetch)
	if err != nil {
		m.ms = time.Since(began).Milliseconds()
		return m, err
	}
	m.ttfb = time.Since(at).Milliseconds()
	m.status = response.StatusCode
	m.cache = response.Header.Get("X-GitCDN-Cache-Status")
	m.pack = response.Header.Get("X-GitCDN-Pack-Cache")
	if response.StatusCode != http.StatusOK {
		text, _ := io.ReadAll(io.LimitReader(response.Body, 200))
		response.Body.Close()
		m.ms = time.Since(began).Milliseconds()
		return m, fmt.Errorf("fetch: HTTP %d: %s", response.StatusCode, strings.TrimSpace(string(text)))
	}
	m.bytes, _ = io.Copy(io.Discard, response.Body)
	response.Body.Close()
	m.postMs = time.Since(at).Milliseconds()
	m.ms = time.Since(began).Milliseconds()
	m.posts = 1
	return m, nil
}
