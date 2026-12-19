package server

import (
	"math"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/banyan-vcs/git-cdn/internal/config"
)

// Below the floor the node grows nothing: a fetch passes through upstream
// and nothing is hydrated. The floor moves at reload without a restart, and
// the next fetch is local again.
func TestFetchesPassThroughBelowTheDiskFloor(t *testing.T) {
	f := newFixture(t)
	s, h := newCDN(t, f, func(c *config.Config) { c.MinFreeDiskBytes = math.MaxInt64 })
	admin := httptest.NewServer(s.AdminHandler())
	t.Cleanup(admin.Close)
	body := fetchBody(f.tip)
	for range 2 {
		r := postFetch(t, h.URL, "/gitlab/Group/Repo.git/git-upload-pack", body, testAuthorization, nil)
		responseBody(t, r)
		require.EqualValues(t, "BYPASS", r.Header.Get("X-GitCDN-Cache-Status"))
	}
	require.EqualValues(t, 2, f.fetches.Load(), "a fetch was served locally below the disk floor")
	require.Zero(t, s.hydrated.Load())
	require.Zero(t, s.store.Stats().Bytes, "the cache grew below the disk floor")
	status, reported := adminJSON(t, http.MethodGet, admin.URL+"/status")
	require.EqualValues(t, http.StatusOK, status)
	require.EqualValues(t, float64(math.MaxInt64), reported["min_free_disk_bytes"])

	next := s.config
	next.MinFreeDiskBytes = 0
	applied, restart, err := s.ApplyConfig(next)
	require.NoError(t, err)
	require.Len(t, applied, 1)
	require.Equal(t, "min_free_disk_bytes", applied[0].Field)
	require.Empty(t, restart)
	r := postFetch(t, h.URL, "/gitlab/Group/Repo.git/git-upload-pack", body, testAuthorization, nil)
	responseBody(t, r)
	require.EqualValues(t, "MISS", r.Header.Get("X-GitCDN-Cache-Status"))
	require.EqualValues(t, 1, s.hydrated.Load(), "the fetch after the floor was lifted did not hydrate")
}
