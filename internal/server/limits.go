package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// Admission queues a request briefly instead of rejecting it. Git does not
// retry a 503, so a burst over the limits would otherwise fail clones and
// CI jobs. The waiting room holds admissionBursts bursts of the rate, and
// admissionWait covers their drain with a second to spare: the last of a
// full room is admitted. A request beyond the room is rejected at once
// instead of piling up connections.
const (
	admissionWait   = 5 * time.Second
	admissionBursts = 4
	// admissionSlack lands a token-bound waiter's wake just after the
	// token has accrued, so it does not wake a second time for it.
	admissionSlack = 5 * time.Millisecond
)

type requestLimiter struct {
	slots chan struct{}
	// queue is the waiting room. entered and left count the requests
	// that have joined it and left it, which tells a waiter its place.
	queue         chan struct{}
	mu            sync.Mutex
	tokens        float64
	rate          int
	updated       time.Time
	entered, left int
	// changed is closed and recreated on every release, waking waiters
	// that queue for a slot.
	changed chan struct{}
	wait    time.Duration
}

func newRequestLimiter(concurrency, rate int) *requestLimiter {
	return &requestLimiter{slots: make(chan struct{}, concurrency), queue: make(chan struct{}, rate*admissionBursts), tokens: float64(rate), rate: rate, updated: time.Now(), changed: make(chan struct{}), wait: admissionWait}
}

// takeAcquire admits a request at once when both a token and a slot are free.
func (l *requestLimiter) tryAcquire(now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.refillLocked(now)
	if l.tokens < 1 {
		return false
	}
	select {
	case l.slots <- struct{}{}:
		l.tokens--
		return true
	default:
		return false
	}
}

func (l *requestLimiter) refillLocked(now time.Time) {
	if now.After(l.updated) {
		l.tokens = min(float64(l.rate), l.tokens+now.Sub(l.updated).Seconds()*float64(l.rate))
		l.updated = now
	}
}

// acquire admits a request, waiting up to the admission wait for capacity.
// A ctx that ends while waiting — the client disconnected — gives up.
func (l *requestLimiter) acquire(ctx context.Context) bool {
	now := time.Now()
	if l.tryAcquire(now) {
		return true
	}
	l.mu.Lock()
	l.entered++
	joined := false
	select {
	case l.queue <- struct{}{}:
		joined = true
	default:
		l.left++
	}
	l.mu.Unlock()
	if !joined {
		return false
	}
	defer func() {
		<-l.queue
		l.mu.Lock()
		l.left++
		l.mu.Unlock()
	}()
	deadline := now.Add(l.wait)
	for {
		now = time.Now()
		if l.tryAcquire(now) {
			return true
		}
		if !now.Before(deadline) {
			return false
		}
		l.mu.Lock()
		var changed <-chan struct{}
		var wake <-chan time.Time
		if l.tokens < 1 {
			// Token-bound: wake when a token is this request's turn,
			// after the requests ahead of it have taken theirs. A slot
			// changing hands would not admit it, and waking every
			// waiter for every token would cost more than serving them.
			owed := max(0, float64(l.entered-l.left)-l.tokens)
			timer := time.NewTimer(min(time.Duration(owed/float64(l.rate)*float64(time.Second))+admissionSlack, time.Until(deadline)))
			wake = timer.C
			defer timer.Stop()
		} else {
			// Slot-bound: only a release changes anything, and the wait
			// ends at its deadline like one for a token does.
			changed = l.changed
			timer := time.NewTimer(time.Until(deadline))
			wake = timer.C
			defer timer.Stop()
		}
		l.mu.Unlock()
		select {
		case <-ctx.Done():
			return false
		case <-changed:
		case <-wake:
		}
	}
}

func (l *requestLimiter) release() {
	<-l.slots
	l.mu.Lock()
	close(l.changed)
	l.changed = make(chan struct{})
	l.mu.Unlock()
}
func (l *requestLimiter) active() int { return len(l.slots) }

// settings reports the admission shape for reload comparisons.
func (l *requestLimiter) settings() (concurrency, rate int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return cap(l.slots), l.rate
}

type responseBudget struct {
	mu          sync.Mutex
	used, limit int64
}

func (b *responseBudget) reserve(n int64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if n > b.limit-b.used {
		return false
	}
	b.used += n
	return true
}

func (b *responseBudget) release(n int64) {
	b.mu.Lock()
	b.used -= n
	b.mu.Unlock()
}

func (b *responseBudget) bytes() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.used
}

func (b *responseBudget) currentLimit() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.limit
}

// setLimit changes the ceiling for future reservations. Shrinking below
// what is already reserved rejects new responses until usage falls under
// the ceiling again; in-flight transfers are not cut.
func (b *responseBudget) setLimit(limit int64) {
	b.mu.Lock()
	b.limit = limit
	b.mu.Unlock()
}

type responseFile struct {
	file   *os.File
	stream *fanoutSub // optional: broadcast subscription instead of a private file
	// direct is set on a complete stored file the client's connection can
	// send itself; see send.
	direct  bool
	size    int64 // entry size when stream is set
	budget  *responseBudget
	limit   int64
	bytes   int64
	persist bool   // cached packs are shared entries, not spool files
	unpin   func() // optional: releases the scope pin when streaming ends
	once    sync.Once
	err     error
}

func (f *responseFile) Name() string {
	if f.stream != nil {
		return f.stream.f.path
	}
	return f.file.Name()
}
func (f *responseFile) Read(p []byte) (int, error) {
	if f.stream != nil {
		return f.stream.Read(p)
	}
	return f.file.Read(p)
}
func (f *responseFile) Seek(offset int64, whence int) (int64, error) {
	if f.stream != nil {
		// Broadcast subscriptions have no file descriptor to reposition.
		return 0, errors.New("broadcast stream is not seekable")
	}
	return f.file.Seek(offset, whence)
}
func (f *responseFile) Stat() (os.FileInfo, error) {
	if f.stream != nil {
		return staticFileInfo{name: f.Name(), size: f.size}, nil
	}
	return f.file.Stat()
}

func (f *responseFile) Write(p []byte) (int, error) {
	if int64(len(p)) > f.limit-f.bytes {
		return 0, responseLimitError{reason: "response_size_limit"}
	}
	if !f.budget.reserve(int64(len(p))) {
		return 0, responseLimitError{reason: "temporary_response_capacity"}
	}
	n, err := f.file.Write(p)
	f.bytes += int64(n)
	f.budget.release(int64(len(p) - n))
	return n, err
}

type responseLimitError struct{ reason string }

func (e responseLimitError) Error() string {
	if e.reason == "response_size_limit" {
		return "local response exceeds size limit"
	}
	return "temporary response budget exhausted"
}

func (e responseLimitError) LogKind() string { return e.reason }

// Close holds the budget until the response file has been removed. Files
// served from the response pack cache are shared and stay on disk; their
// scope pin is released once the transfer has finished reading the file.
// Broadcast subscriptions close their subscription instead of the pump's
// shared file descriptor.
func (f *responseFile) Close() error {
	f.once.Do(func() {
		if f.stream != nil {
			f.err = f.stream.Close()
		} else {
			f.err = f.file.Close()
		}
		if f.unpin != nil {
			f.unpin()
		}
		if f.persist {
			return
		}
		if err := os.Remove(f.Name()); err != nil && !os.IsNotExist(err) {
			f.err = errors.Join(f.err, err)
			return
		}
		f.budget.release(f.bytes)
	})
	return f.err
}

// idleResponseWriter bounds a stalled write while allowing long, progressing transfers.
type idleResponseWriter struct {
	http.ResponseWriter
	controller *http.ResponseController
	timeout    time.Duration
	ctx        context.Context
	status     atomic.Int32
	bytes      atomic.Int64
	// writeErr is the first failed write to the client; upstreamErr is the
	// first failed read of an upstream body streamed through the passthrough.
	// ReverseProxy aborts on either without reporting which side failed.
	writeErr    error
	upstreamErr func() error
}

func (w *idleResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *idleResponseWriter) refreshWriteDeadline() error {
	if w.ctx != nil && w.ctx.Err() != nil {
		return w.ctx.Err()
	}
	err := w.controller.SetWriteDeadline(time.Now().Add(w.timeout))
	if errors.Is(err, http.ErrNotSupported) {
		return nil
	}
	return err
}

// refreshReadDeadline bounds the next read of the request body. The server's
// absolute read timeout is left off — it cut off large pushes that were
// making progress — so a stalled or slow-feeding upload is bounded here by
// the idle timeout instead, one deadline per read.
func (w *idleResponseWriter) refreshReadDeadline() {
	_ = w.controller.SetReadDeadline(time.Now().Add(w.timeout))
}

func (w *idleResponseWriter) WriteHeader(status int) {
	if status >= 200 || status == http.StatusSwitchingProtocols {
		w.status.CompareAndSwap(0, int32(status))
	}
	_ = w.refreshWriteDeadline()
	w.ResponseWriter.WriteHeader(status)
}

func (w *idleResponseWriter) Write(p []byte) (int, error) {
	if err := w.refreshWriteDeadline(); err != nil {
		return 0, err
	}
	w.status.CompareAndSwap(0, http.StatusOK)
	n, err := w.ResponseWriter.Write(p)
	w.bytes.Add(int64(n))
	if err != nil && w.writeErr == nil {
		w.writeErr = err
	}
	return n, err
}

// writerOnly strips ReadFrom, so that a copy goes through Write and its
// deadline and byte count.
type writerOnly struct {
	io.Writer
}

// sendStream is how much of a stored response goes out per call. The write
// deadline is refreshed before each one, so a call's bytes have to leave
// for the client within the idle timeout: 64 KiB keeps every client faster
// than 2 KiB/s on the default 30 seconds.
const sendStream = 64 << 10

// sliceWriter hands one slice of a stored response to the response writer's
// own ReadFrom, after bounding the wait as Write does. On a plain listener
// the connection takes the slice from the file itself — sendfile, through
// no buffer of this process. A response writer without that path, an
// HTTP/2 stream, gets the slice copied through Write. It is a type of its
// own so that only send reaches it: a passthrough body copied to the
// response writer keeps one deadline per write, as before.
type sliceWriter struct {
	output *idleResponseWriter
}

// Write is what makes sliceWriter an io.Writer for io.Copy; the slices
// reach the client through ReadFrom.
func (s sliceWriter) Write(p []byte) (int, error) { return s.output.Write(p) }

func (s sliceWriter) ReadFrom(src io.Reader) (int64, error) {
	w := s.output
	if err := w.refreshWriteDeadline(); err != nil {
		return 0, err
	}
	w.status.CompareAndSwap(0, http.StatusOK)
	reader, ok := w.ResponseWriter.(io.ReaderFrom)
	if !ok {
		return io.Copy(writerOnly{w}, src)
	}
	n, err := reader.ReadFrom(src)
	w.bytes.Add(n)
	if err != nil && err != io.EOF && w.writeErr == nil {
		w.writeErr = err
	}
	return n, err
}

// send streams the response to the client. A stored file marked direct goes
// out in slices through the connection's own path; everything else — a
// broadcast subscription, a file on a TLS listener — is copied as before.
func (f *responseFile) send(w *idleResponseWriter) (int64, error) {
	if !f.direct || f.file == nil {
		return io.Copy(writerOnly{w}, f)
	}
	var total int64
	for {
		n, err := io.Copy(sliceWriter{w}, io.LimitReader(f.file, sendStream))
		total += n
		if err != nil || n < sendStream {
			return total, err
		}
	}
}

// interrupted reports why a passthrough transfer was aborted after its
// headers were committed: the side that failed — the client stopped
// accepting, the upstream stopped sending — and, when neither reported an
// error, the request deadline.
func (w *idleResponseWriter) interrupted() (string, error) {
	if w.writeErr != nil {
		return "client_write", w.writeErr
	}
	if w.upstreamErr != nil {
		if err := w.upstreamErr(); err != nil {
			return "upstream_read", err
		}
	}
	if w.ctx != nil && w.ctx.Err() != nil {
		return "deadline", w.ctx.Err()
	}
	return "unknown", nil
}

// idleRequestBody refreshes the connection's read deadline before every
// read; see refreshReadDeadline.
type idleRequestBody struct {
	io.ReadCloser
	output *idleResponseWriter
}

func (b *idleRequestBody) Read(p []byte) (int, error) {
	b.output.refreshReadDeadline()
	return b.ReadCloser.Read(p)
}

func (w *idleResponseWriter) FlushError() error {
	if err := w.refreshWriteDeadline(); err != nil {
		return err
	}
	w.status.CompareAndSwap(0, http.StatusOK)
	return w.controller.Flush()
}

func (w *idleResponseWriter) requestDeadline(r *http.Request, timeout time.Duration) (*http.Request, func()) {
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	w.ctx = ctx
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		_ = w.controller.SetReadDeadline(time.Now())
		_ = w.controller.SetWriteDeadline(time.Now())
		close(done)
	})
	return r.WithContext(ctx), func() {
		if !stop() {
			<-done
		}
		cancel()
	}
}
