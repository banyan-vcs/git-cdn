package main

import (
	"bytes"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// The wan profile's numbers mean something only if the shim limits what it
// says: a body longer than the burst takes its bytes over the rate.
func TestPacedBodyFlowsAtTheRate(t *testing.T) {
	const rate = 8 << 20
	payload := bytes.Repeat([]byte("x"), 4<<20)
	body := &pacedBody{body: io.NopCloser(bytes.NewReader(payload)), rate: rate, burst: 256 << 10,
		remaining: int64(len(payload)), tokens: 256 << 10, last: time.Now()}
	began := time.Now()
	read, err := io.ReadAll(body)
	took := time.Since(began)
	require.NoError(t, err)
	require.Len(t, read, len(payload))
	require.True(t, bytes.Equal(payload, read), "the body arrived changed")
	minimum := time.Duration(float64(len(payload)-256<<10) / float64(rate) * float64(time.Second))
	require.GreaterOrEqual(t, took, minimum, "the body flowed faster than the rate")
	require.Less(t, took, 4*minimum, "the body flowed far slower than the rate")
}

// A body within the burst and one of unknown length both arrive whole.
func TestPacedBodyReadsShortAndUnknownBodies(t *testing.T) {
	const rate = 1 << 20
	payload := bytes.Repeat([]byte("y"), 200<<10)
	for _, remaining := range []int64{int64(len(payload)), -1} {
		body := &pacedBody{body: io.NopCloser(bytes.NewReader(payload)), rate: rate, burst: 256 << 10,
			remaining: remaining, tokens: 256 << 10, last: time.Now()}
		began := time.Now()
		read, err := io.ReadAll(body)
		require.NoError(t, err)
		require.True(t, bytes.Equal(payload, read), "a body of remaining %d arrived changed", remaining)
		require.Less(t, time.Since(began), 250*time.Millisecond, "a body within the burst was paced")
	}
}
