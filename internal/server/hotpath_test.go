package server

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// drain consumes a response fully and returns its digest, measuring the
// transfer from the caller's perspective.
func drain(t *testing.T, base string, body []byte) (string, time.Duration) {
	t.Helper()
	start := time.Now()
	r := postFetch(t, base, "/gitlab/Group/Repo.git/git-upload-pack", body, testAuthorization, nil)
	hash := sha256.New()
	_, err := io.Copy(hash, r.Body)
	require.NoError(t, err)
	require.EqualValues(t, 200, r.StatusCode)
	return string(hash.Sum(nil)), time.Since(start)
}

// Concurrent warm requests must not serialize behind per-block or
// per-response global work: a healthy run serves every concurrent request
// in the ballpark of a sequential one, while a serialization regression
// stretches each request toward the sum of all of them. The bound is
// deliberately generous so slow CI runners stay inside it.
func TestWarmConcurrentLatencyDoesNotCollapse(t *testing.T) {
	f := bigFixture(t, 1<<20)
	_, h := newCDN(t, f, nil)
	body := fetchBody(f.tip)
	reference, _ := drain(t, h.URL, body)
	require.NotEmpty(t, reference)

	const sequential = 10
	worst := time.Duration(0)
	for range sequential {
		digest, elapsed := drain(t, h.URL, body)
		require.Equal(t, reference, digest)
		if elapsed > worst {
			worst = elapsed
		}
	}

	const concurrent = 12
	elapsed := make([]time.Duration, concurrent)
	var wg sync.WaitGroup
	for i := range concurrent {
		wg.Add(1)
		go func() {
			defer wg.Done()
			digest, took := drain(t, h.URL, body)
			require.Equal(t, reference, digest)
			elapsed[i] = took
		}()
	}
	wg.Wait()
	for i := range concurrent {
		require.Less(t, elapsed[i], 10*worst, "concurrent request %d serialized: %v vs worst sequential %v", i, elapsed[i], worst)
	}
}

// Warm hits send the stored file through the connection instead of copying
// it into the response, so a hit allocates HTTP machinery and little else.
// The budget is generous, but catches per-response buffer regressions.
func TestWarmHitAllocationBudget(t *testing.T) {
	f := bigFixture(t, 512<<10)
	_, h := newCDN(t, f, nil)
	body := fetchBody(f.tip)
	for range 5 { // warm the entry
		digest, _ := drain(t, h.URL, body)
		require.NotEmpty(t, digest)
	}
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)
	const requests = 40
	for range requests {
		digest, _ := drain(t, h.URL, body)
		require.NotEmpty(t, digest)
	}
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	perRequest := (after.TotalAlloc - before.TotalAlloc) / requests
	t.Logf("warm hit allocations: %d bytes per %d-byte response", perRequest, 512<<10)
	require.Less(t, int64(perRequest), int64(512<<10), "warm hits allocate more than the response size per request")
}

// Broadcast block slots return to the semaphore once streams end, so the
// pool's memory stays bounded by live transfers and the next broadcast
// finds capacity. (Buffer reuse itself is covered by the warm-hit
// allocation budget above.)
func TestFanoutSlotsReturnAfterStreams(t *testing.T) {
	f := bigFixture(t, 512<<10)
	s, h := newCDN(t, f, nil)
	s.zeroCopy = false // keep the broadcast, as on a TLS listener
	body := fetchBody(f.tip)
	for range 3 {
		digest, _ := drain(t, h.URL, body)
		require.NotEmpty(t, digest)
	}
	require.GreaterOrEqual(t, metricValue(t, h, "gitcdn_response_fanout_subscribers_total"), 1, "no broadcast was formed")
	require.Eventually(t, func() bool { return len(s.fanouts.slots) == 0 },
		5*time.Second, 10*time.Millisecond, "block slots leaked after broadcasts ended")
}

// sliceRecorder stands in for a response writer whose connection takes each
// slice itself: it counts the slices, keeps their bytes, and notes the
// deadline set before each.
type sliceRecorder struct {
	header    http.Header
	slices    []int
	all       []byte
	deadlines []time.Time
}

func (r *sliceRecorder) Header() http.Header { return r.header }
func (r *sliceRecorder) WriteHeader(int)     {}
func (r *sliceRecorder) Write(p []byte) (int, error) {
	r.all = append(r.all, p...)
	return len(p), nil
}
func (r *sliceRecorder) ReadFrom(src io.Reader) (int64, error) {
	start := len(r.all)
	n, err := io.Copy(writerOnly{r}, src)
	r.slices = append(r.slices, len(r.all)-start)
	return n, err
}
func (r *sliceRecorder) SetWriteDeadline(deadline time.Time) error {
	r.deadlines = append(r.deadlines, deadline)
	return nil
}

// send hands a direct stored file to the connection in slices of
// sendStream, each under a deadline of its own, and stops at the file's end
// whatever its size. A response file that is not direct is copied through
// Write whole, as every response was before.
func TestStoredResponseIsSentInSlices(t *testing.T) {
	content := make([]byte, 3*sendStream+1000)
	_, err := rand.Read(content)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "pack")
	for _, size := range []int{0, 300, sendStream, 2*sendStream + 7, len(content)} {
		require.NoError(t, os.WriteFile(path, content[:size], 0600))
		file, err := os.Open(path)
		require.NoError(t, err)
		t.Cleanup(func() { file.Close() })
		recorder := &sliceRecorder{header: http.Header{}}
		output := &idleResponseWriter{ResponseWriter: recorder, controller: http.NewResponseController(recorder), timeout: time.Minute}
		n, err := (&responseFile{file: file, direct: true}).send(output)
		require.NoError(t, err)
		require.EqualValues(t, size, n)
		require.True(t, bytes.Equal(content[:size], recorder.all), "size %d: the bytes differ", size)
		require.EqualValues(t, size, output.bytes.Load())
		require.EqualValues(t, http.StatusOK, output.status.Load())
		for i := range size / sendStream {
			require.Equal(t, sendStream, recorder.slices[i], "size %d: slice %d is short", size, i)
		}
		if rest := size % sendStream; rest > 0 {
			require.Equal(t, rest, recorder.slices[size/sendStream], "size %d: the last slice differs", size)
		}
		require.Len(t, recorder.deadlines, len(recorder.slices), "size %d: a slice went out without a deadline", size)
		require.NoError(t, file.Close())
	}

	file, err := os.Open(path)
	require.NoError(t, err)
	defer file.Close()
	recorder := &sliceRecorder{header: http.Header{}}
	output := &idleResponseWriter{ResponseWriter: recorder, controller: http.NewResponseController(recorder), timeout: time.Minute}
	_, err = (&responseFile{file: file}).send(output)
	require.NoError(t, err)
	require.Empty(t, recorder.slices, "a file that is not direct was handed to the connection")
	// A passthrough body is copied to the same writer: it keeps one
	// deadline per write only while the writer has no ReadFrom of its own.
	_, exposes := any(output).(io.ReaderFrom)
	require.False(t, exposes, "the response writer hands whole sources to the connection")
}
