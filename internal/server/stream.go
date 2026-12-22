package server

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"gitlab.com/banyan-vcs/git-cdn/internal/cache"
	"gitlab.com/banyan-vcs/git-cdn/internal/logging"
	"gitlab.com/banyan-vcs/git-cdn/internal/protocol"
)

// errStoreClosing answers a request that found the store stopping.
var errStoreClosing = errors.New("cache store is closing")

// errStreamAborted comes with a streamed answer that began and broke off:
// the connection is to go with it.
var errStreamAborted = errors.New("streamed answer broke off")

// errOriginSlow ends a relay whose origin has not started to answer within
// fetch_timeout.
var errOriginSlow = errors.New("origin did not start answering within fetch_timeout")

// coldStream answers a full fetch a scope has nothing of with the origin's
// own pack. It reports whether it answered the request, and whether the
// lease is now the worker's — the one indexing the pack for the scope —
// which releases it when it is done.
type coldStream func(ctx context.Context, lease *cache.Lease, scope string, key []byte, failure string, roots []string) (streamed, held bool, err error)

// streamCold answers the first full fetch of a repository with the origin's
// pack and has Git index that same pack for the scope meanwhile, in a worker
// of the store. The client waits for one pack, the origin's, where the
// regular path has it wait for two: the pack hydration fetches and indexes,
// then the one generated from the objects just stored. A scope that holds
// objects already is left to the regular path: its fetch negotiates and
// moves only what is missing, and this one would move all of it again.
//
// Once the first bytes went out, nothing but the client's departure or a
// failure of the origin's stream ends the answer, as with a passthrough.
// Before that moment every doubt hands the request back: an origin that
// refuses is relayed as it answered, and one that answers anything but a
// pack leaves the request to the regular path.
func (s *Server) streamCold(ctx context.Context, output *idleResponseWriter, r *http.Request, rt route, lease *cache.Lease, scope string, key []byte, failure, site, authCacheStatus string, snapshot protocol.Snapshot, data []byte, roots []string) (streamed, held bool, err error) {
	started := time.Now()
	hit, h, err := lease.BeginHydration(ctx, roots)
	if err != nil || hit || !h.Fresh() {
		return false, false, err
	}
	tune := s.tune.Load()
	// The origin has fetch_timeout to start answering. One that has not by
	// then is let go as a hydration that ran out of time — the scope backs
	// off and the request passes through — rather than holding the gate to
	// the request's own deadline. Once the pack started, that deadline is
	// all that bounds the answer, as with a passthrough.
	waiting, stopWaiting := context.WithCancelCause(ctx)
	defer stopWaiting(nil)
	fired := make(chan struct{})
	impatient := time.AfterFunc(tune.FetchTimeout, func() { stopWaiting(errOriginSlow); close(fired) })
	defer impatient.Stop()
	h.Fetching()
	request, err := http.NewRequestWithContext(waiting, http.MethodPost, rt.target(rt.repo+"/git-upload-pack").String(), bytes.NewReader(data))
	if err != nil {
		lease.DropHydration(h)
		return false, false, err
	}
	for _, header := range s.headers(r) {
		request.Header.Add(header[0], header[1])
	}
	request.Header.Set("Git-Protocol", r.Header.Get("Git-Protocol"))
	request.Header.Set("Content-Type", "application/x-git-upload-pack-request")
	request.Header.Set("Accept", "application/x-git-upload-pack-result")
	request.Header.Set("Accept-Encoding", "identity")
	request.Header.Set("User-Agent", userAgent)
	// The node holds the body, so a connection the origin closed before it
	// answered carries the request again.
	request.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(data)), nil }
	response, err := resendTransport{base: s.pools.Load().transport, logger: s.logger}.RoundTrip(request)
	if err != nil {
		return false, false, lease.FailHydration(ctx, h, roots, ranOut(waiting, err))
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		lease.DropHydration(h)
		if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden || response.StatusCode == http.StatusNotFound {
			s.authDenied.Add(1)
		}
		copyHeaders(output.Header(), response.Header)
		if location := rewriteLocation(rt, response); location != "" {
			output.Header().Set("Location", location)
		}
		output.Header().Set("Cache-Control", "no-store")
		output.Header().Set("X-GitCDN-Cache-Status", "BYPASS")
		output.WriteHeader(response.StatusCode)
		io.Copy(output, response.Body)
		return true, false, nil
	}
	if mediaType, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type")); mediaType != "application/x-git-upload-pack-result" {
		lease.DropHydration(h)
		return false, false, nil
	}
	if encoding := strings.ToLower(strings.TrimSpace(response.Header.Get("Content-Encoding"))); encoding != "" && encoding != "identity" {
		lease.DropHydration(h)
		return false, false, nil
	}
	body := bufio.NewReaderSize(response.Body, 64<<10)
	first, err := protocol.PeekPacket(body)
	if err != nil {
		return false, false, lease.FailHydration(ctx, h, roots, ranOut(waiting, err))
	}
	if !impatient.Stop() {
		// The timeout was firing as the answer came: it has ended the relay.
		<-fired
		return false, false, lease.FailHydration(ctx, h, roots, context.Cause(waiting))
	}
	if !bytes.Equal(first, protocol.Encode("packfile\n")) {
		lease.DropHydration(h)
		return false, false, nil
	}
	// The pack reaches index-pack through a pipe the relay fills. Git is
	// started by the worker and reads until the pipe closes; the reader's
	// end is the worker's to close, once Git has exited — closed any
	// sooner, Git would read a cut-off pack where the relay sent a whole one.
	pack, sink := io.Pipe()
	fed := &feed{sink: sink}
	stream := &protocol.PackStream{Sink: sink}
	pumped := make(chan *responseFile, 1)
	var spool *responseFile
	if key != nil && s.store.PackCacheBytes() > 0 {
		if file, err := os.CreateTemp(s.store.Tmp, "response-"); err == nil {
			spool = &responseFile{file: file, budget: s.responses, limit: s.config.MaxResponseBytes}
		}
	}
	// The worker outlives the response, which ends as soon as the origin's
	// last byte left: the client does not wait for the index, the check and
	// the publication that follow.
	if !s.store.Detached(r.Context(), tune.RequestTimeout+tune.FetchTimeout, func(ctx context.Context) {
		defer lease.Release()
		s.cacheStream(ctx, lease, h, roots, failure, scope, site, snapshot, key, pack, fed, pumped, started)
	}) {
		sink.Close()
		pack.Close()
		if spool != nil {
			spool.Close()
		}
		lease.DropHydration(h)
		return false, false, errStoreClosing
	}
	output.Header().Set("Content-Type", "application/x-git-upload-pack-result")
	output.Header().Set("Cache-Control", "no-store")
	output.Header().Set("X-GitCDN-Cache-Status", "MISS")
	if s.probes.TTL() > 0 {
		output.Header().Set("X-GitCDN-Auth-Cache", authCacheStatus)
	}
	if s.store.PackCacheBytes() > 0 {
		output.Header().Set("X-GitCDN-Pack-Cache", "MISS")
	}
	output.WriteHeader(http.StatusOK)
	s.local.Add(1)
	// The request counts for the repository from here; the reconciliation
	// its snapshot arms waits for the published objects, in the worker.
	s.store.Served(scope, site)
	var relayed int64
	var clientErr, originErr, feedErr error
	feeding := true
	relay := func(p []byte) error {
		n, err := output.Write(p)
		relayed += int64(n)
		if err == nil {
			err = output.FlushError()
		}
		return err
	}
	// keep gives one relayed piece to the response-pack cache and to Git.
	// A cache that cannot hold the response is dropped and the answer goes
	// on; a pack Git cannot take is not fed again and the answer goes on
	// too — the client reads the origin's answer as the origin sent it.
	keep := func(p []byte) {
		if spool != nil {
			if _, err := spool.Write(p); err != nil {
				spool.Close()
				spool = nil
			}
		}
		if feeding {
			if err := stream.Feed(p); err != nil {
				feeding, feedErr = false, err
			}
		}
	}
	clientErr = relay(first)
	if clientErr == nil {
		keep(first)
		body.Discard(len(first))
		buf := make([]byte, 64<<10)
		for originErr == nil {
			n, err := body.Read(buf)
			if n > 0 {
				if clientErr = relay(buf[:n]); clientErr != nil {
					break
				}
				keep(buf[:n])
			}
			if err == io.EOF {
				break
			}
			originErr = err
		}
	}
	// A client that left shows as a write that failed or as the request's
	// context gone — the server cancels it once the connection is, and the
	// origin's stream with it. Either way it is the client's departure: it
	// says nothing about the scope and is no failure of the fetch.
	if err := r.Context().Err(); err != nil && clientErr == nil {
		clientErr = err
	}
	cause := feedErr
	if errors.Is(cause, io.ErrClosedPipe) {
		// Git stopped reading first: the worker gave the hydration up and
		// reports it. The answer still reaches the client whole.
		cause = nil
	} else if cause == nil {
		cause = stream.End()
	}
	if clientErr != nil {
		cause = context.Canceled
	} else if originErr != nil {
		cause = originErr
	}
	fed.stop(cause)
	if cause == nil && spool != nil {
		pumped <- spool
	} else {
		if spool != nil {
			spool.Close()
		}
		pumped <- nil
	}
	logging.Logger(r.Context(), s.logger).LogAttrs(r.Context(), slog.LevelInfo, "cold fetch streamed", append([]slog.Attr{slog.String("cache_key", scope),
		slog.Int64("response_bytes", relayed), slog.Int64("duration_ms", time.Since(started).Milliseconds())}, logging.ErrorAttrs(cause)...)...)
	if originErr != nil && clientErr == nil {
		output.upstreamErr = func() error { return originErr }
	}
	if clientErr != nil || originErr != nil {
		// The answer was cut short. The connection goes with it once the
		// request's own bookkeeping is done, as after a passthrough that
		// broke off; the lease is the worker's from here on.
		return true, true, errStreamAborted
	}
	return true, true, nil
}

// ranOut names the timeout where that is what ended the wait for the origin.
func ranOut(waiting context.Context, err error) error {
	if context.Cause(waiting) == errOriginSlow {
		return errOriginSlow
	}
	return err
}

// feed is the pack on its way to Git, and why its sender stopped: nothing,
// once the whole pack went through.
type feed struct {
	sink  *io.PipeWriter
	mu    sync.Mutex
	cause error
}

func (f *feed) stop(cause error) {
	f.mu.Lock()
	f.cause = cause
	f.mu.Unlock()
	f.sink.CloseWithError(cause)
}

func (f *feed) stopped() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cause
}

// cacheStream indexes the pack of a streamed fetch, publishes it and
// applies the snapshot's refs, on the lease streamCold handed over.
func (s *Server) cacheStream(ctx context.Context, lease *cache.Lease, h *cache.Hydration, roots []string, failure, scope, site string, snapshot protocol.Snapshot, key []byte, pack *io.PipeReader, fed *feed, pumped <-chan *responseFile, started time.Time) {
	err := lease.Ingest(ctx, h, roots, func(ctx context.Context, stage string, _ []string) error {
		// Closed once Git has exited, so a relay still writing is let go.
		defer pack.Close()
		err := s.git.Run(ctx, stage, pack, io.Discard, nil, "index-pack", "--stdin", "--fix-thin", "--strict")
		// Git reports a pack that was cut off; why it was is the sender's to
		// say — unless the sender stopped because Git did.
		if cause := fed.stopped(); cause != nil && !errors.Is(cause, io.ErrClosedPipe) {
			return cause
		}
		return err
	})
	// Git has exited, or never ran: nothing reads the pipe from here, and a
	// relay still writing to it is let go.
	pack.Close()
	spool := <-pumped
	if spool != nil {
		defer spool.Close()
		if err == nil {
			if stored, err := lease.StorePack(key, snapshot, spool.Name()); err != nil {
				logging.Logger(ctx, s.logger).LogAttrs(ctx, slog.LevelDebug, "response pack cache store failed", logging.ErrorAttrs(err)...)
			} else if stored {
				s.packStores.Add(1)
			}
		}
	}
	if err != nil {
		return
	}
	s.generations.done(failure)
	// A snapshot that did not apply here is armed right after: the
	// reconciliation retries it once the scope is idle.
	if err := lease.SyncRefs(ctx, snapshot); err != nil && ctx.Err() == nil {
		logging.Failure(ctx, s.logger, "cache refs reconciliation failed", err, slog.String("cache_key", scope))
	}
	s.store.Reconcile(scope, snapshot)
	s.prepareDuration.Observe(time.Since(started), "hydration")
	logging.Logger(ctx, s.logger).InfoContext(ctx, "cold fetch cached", "cache_key", scope, "duration_ms", time.Since(started).Milliseconds())
	// Last: the count says the scope is as a request after it expects.
	s.hydrated.Add(1)
}
