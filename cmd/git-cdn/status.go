package main

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

type statusPayload struct {
	Status            string  `json:"status"`
	Version           string  `json:"version"`
	Mode              string  `json:"mode"`
	Listen            string  `json:"listen"`
	UptimeSeconds     float64 `json:"uptime_seconds"`
	ActiveRequests    int     `json:"active_requests"`
	ActiveSSHSessions int     `json:"active_ssh_sessions"`
	Cache             struct {
		Entries       int   `json:"entries"`
		Bytes         int64 `json:"bytes"`
		MaxBytes      int64 `json:"max_bytes"`
		ReservedBytes int64 `json:"reserved_bytes"`
	} `json:"cache"`
	Cgroup           isolationPayload `json:"cgroup"`
	DiskFreeBytes    *int64           `json:"disk_free_bytes"`
	MinFreeDiskBytes int64            `json:"min_free_disk_bytes"`
	Totals           struct {
		LocalRequests        uint64 `json:"local_requests"`
		PassthroughRequests  uint64 `json:"passthrough_requests"`
		HydratedRepositories uint64 `json:"hydrated_repositories"`
		RejectedRequests     uint64 `json:"rejected_requests"`
		PackCacheHits        uint64 `json:"pack_cache_hits"`
	} `json:"totals"`
}

type isolationPayload struct {
	Enabled     bool   `json:"enabled"`
	Parent      string `json:"parent"`
	Buckets     int    `json:"buckets"`
	Placement   string `json:"placement"`
	MemoryBytes int64  `json:"memory_bytes"`
	CPUQuotaUS  int64  `json:"cpu_quota_us"`
	MemoryKills uint64 `json:"memory_kills"`
}

// isolationLine describes the control groups of the Git processes: where
// they are, what bounds each repository and how processes reach theirs.
func isolationLine(c isolationPayload) string {
	if !c.Enabled {
		return "git       not confined to control groups"
	}
	line := fmt.Sprintf("git       %d groups under %s, placed by %s", c.Buckets, c.Parent, c.Placement)
	var bounds []string
	if c.MemoryBytes > 0 {
		bounds = append(bounds, formatBytes(c.MemoryBytes))
	}
	if c.CPUQuotaUS > 0 {
		bounds = append(bounds, strconv.FormatFloat(float64(c.CPUQuotaUS)/100000, 'g', -1, 64)+" CPU cores")
	}
	switch {
	case len(bounds) > 0:
		line += ", " + strings.Join(bounds, " and ") + " per group"
	default:
		line += ", no limits"
	}
	if c.MemoryKills > 0 {
		line += fmt.Sprintf(", %d memory kills", c.MemoryKills)
	}
	return line
}

func newStatusCommand() *cobra.Command {
	var (
		addr    string
		timeout time.Duration
		asJSON  bool
	)
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show node health, cache and traffic summary",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			client := newAdminClient(cmd.Context(), addr, timeout)
			var payload statusPayload
			if printed, err := client.fetch(cmd, asJSON, "GET", "/status", &payload); err != nil || printed {
				return err
			}
			out := cmd.OutOrStdout()
			disk := "unknown"
			if payload.DiskFreeBytes != nil {
				disk = formatBytes(*payload.DiskFreeBytes) + " free"
			}
			if payload.MinFreeDiskBytes > 0 {
				disk += ", floor " + formatBytes(payload.MinFreeDiskBytes)
			}
			share := 0.0
			if payload.Cache.MaxBytes > 0 {
				share = float64(payload.Cache.Bytes) / float64(payload.Cache.MaxBytes) * 100
			}
			for _, line := range []string{
				fmt.Sprintf("status    %s (version %s, uptime %s)", payload.Status, payload.Version, formatUptime(payload.UptimeSeconds)),
				fmt.Sprintf("mode      %s, listening on %s", payload.Mode, payload.Listen),
				fmt.Sprintf("cache     %d repositories, %s of %s (%.1f%%)", payload.Cache.Entries, formatBytes(payload.Cache.Bytes), formatBytes(payload.Cache.MaxBytes), share),
				fmt.Sprintf("disk      %s", disk),
				fmt.Sprintf("active    %d requests, %d ssh sessions", payload.ActiveRequests, payload.ActiveSSHSessions),
				isolationLine(payload.Cgroup),
				fmt.Sprintf("traffic   %d local, %d passthrough, %d hydrations, %d pack hits, %d rejected",
					payload.Totals.LocalRequests, payload.Totals.PassthroughRequests, payload.Totals.HydratedRepositories, payload.Totals.PackCacheHits, payload.Totals.RejectedRequests),
			} {
				fmt.Fprintln(out, line)
			}
			return nil
		},
	}
	addAdminFlags(cmd, &addr, &timeout, &asJSON)
	return cmd
}
