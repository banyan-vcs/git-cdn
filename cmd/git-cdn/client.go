package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"gitlab.com/banyan-vcs/git-cdn/internal/server"
)

// adminClient talks to a node's loopback operations endpoint. The
// commands are for an operator on the node itself (or behind an SSH
// tunnel); the endpoint carries no authentication by design. Requests
// carry the command's context, so an interrupt ends a call that is
// waiting on the node.
type adminClient struct {
	ctx  context.Context
	addr string
	http *http.Client
}

func newAdminClient(ctx context.Context, addr string, timeout time.Duration) *adminClient {
	// A trailing slash would join into //drain, which the mux answers with
	// a redirect that turns the POST into a GET.
	return &adminClient{ctx: ctx, addr: strings.TrimSuffix(addr, "/"), http: &http.Client{Timeout: timeout}}
}

func addAdminFlags(cmd *cobra.Command, addr *string, timeout *time.Duration, asJSON *bool) {
	cmd.Flags().StringVar(addr, "addr", "http://127.0.0.1:8081", "Admin endpoint of the node")
	cmd.Flags().DurationVar(timeout, "timeout", 10*time.Second, "Request timeout")
	cmd.Flags().BoolVar(asJSON, "json", false, "Print the raw JSON response")
}

// call performs one request and returns the raw document. On a non-200 it
// unwraps the endpoint's own error message, so validation failures read as
// their cause instead of a bare status.
func (c *adminClient) call(method, path string) ([]byte, error) {
	r, err := http.NewRequestWithContext(c.ctx, method, c.addr+path, nil)
	if err != nil {
		return nil, err
	}
	r.Header.Set(server.AdminHeader, "1")
	response, err := c.http.Do(r)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusOK {
		var payload struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(body, &payload) == nil && payload.Error != "" {
			return nil, fmt.Errorf("%s: %s", response.Status, payload.Error)
		}
		// Routes the mux rejects itself answer in plain text.
		if text := strings.TrimSpace(string(body)); text != "" && strings.HasPrefix(response.Header.Get("Content-Type"), "text/plain") {
			return nil, fmt.Errorf("%s: %s", response.Status, text)
		}
		return nil, fmt.Errorf("%s", response.Status)
	}
	return body, nil
}

// fetch calls the endpoint and decodes the document into out. With asJSON
// set it prints the document as it came instead and reports true: the
// command is done then, its rendering is the document itself.
func (c *adminClient) fetch(cmd *cobra.Command, asJSON bool, method, path string, out any) (printed bool, err error) {
	raw, err := c.call(method, path)
	if err != nil {
		return false, err
	}
	if asJSON {
		_, err := cmd.OutOrStdout().Write(raw)
		return true, err
	}
	return false, json.Unmarshal(raw, out)
}

// formatBytes renders sizes in binary units, matching the site's metric
// vocabulary.
func formatBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	value := float64(n)
	units := []string{"KiB", "MiB", "GiB", "TiB"}
	for _, name := range units {
		value /= unit
		if value < unit {
			return fmt.Sprintf("%.1f %s", value, name)
		}
	}
	return fmt.Sprintf("%.1f PiB", value)
}

// formatUptime renders seconds the way operators read them.
func formatUptime(seconds float64) string {
	if seconds < 90 {
		return fmt.Sprintf("%.0fs", seconds)
	}
	minutes := seconds / 60
	if minutes < 90 {
		return fmt.Sprintf("%.0fm", minutes)
	}
	hours := minutes / 60
	if hours < 36 {
		return fmt.Sprintf("%.1fh", hours)
	}
	return fmt.Sprintf("%.1fd", hours/24)
}
