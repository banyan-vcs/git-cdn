package main

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/spf13/cobra"
)

// inFlight is the work both frontends still hold: what the drain commands
// report, and what --wait polls until it reaches zero.
type inFlight struct {
	ActiveRequests    int `json:"active_requests"`
	ActiveSSHSessions int `json:"active_ssh_sessions"`
}

type ackPayload struct {
	Status string `json:"status"`
	inFlight
}

func newDrainCommand() *cobra.Command {
	var (
		addr        string
		timeout     time.Duration
		asJSON      bool
		wait        bool
		waitTimeout time.Duration
	)
	cmd := &cobra.Command{
		Use:   "drain",
		Short: "Stop admitting new requests on the node",
		Long: "Mark the node draining: new git requests are refused on both\n" +
			"frontends and /healthz reports the drain, so load balancers stop\n" +
			"routing here while in-flight transfers finish. Long SSH sessions\n" +
			"may outlive --wait-timeout; check status afterwards.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			client := newAdminClient(cmd.Context(), addr, timeout)
			out := cmd.OutOrStdout()
			var ack ackPayload
			printed, err := client.fetch(cmd, asJSON, "POST", "/drain", &ack)
			if err != nil {
				return err
			}
			if !printed {
				fmt.Fprintf(out, "draining: %d requests, %d ssh sessions in flight\n", ack.ActiveRequests, ack.ActiveSSHSessions)
			}
			// The wait is part of the command, not of the output: a script
			// that asked for it must not see the process exit while
			// transfers are still running.
			if !wait {
				return nil
			}
			if err := waitForQuiet(cmd, client, waitTimeout); err != nil {
				return err
			}
			if !asJSON {
				fmt.Fprintln(out, "node is quiet")
			}
			return nil
		},
	}
	addAdminFlags(cmd, &addr, &timeout, &asJSON)
	cmd.Flags().BoolVar(&wait, "wait", false, "Wait until in-flight requests and sessions reach zero")
	cmd.Flags().DurationVar(&waitTimeout, "wait-timeout", time.Minute, "Give up waiting after this long")
	return cmd
}

func newUndrainCommand() *cobra.Command {
	var (
		addr    string
		timeout time.Duration
		asJSON  bool
	)
	cmd := &cobra.Command{
		Use:   "undrain",
		Short: "Resume admitting requests on the node",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			client := newAdminClient(cmd.Context(), addr, timeout)
			var ack ackPayload
			if printed, err := client.fetch(cmd, asJSON, "POST", "/undrain", &ack); err != nil || printed {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "ok: %d requests, %d ssh sessions in flight\n", ack.ActiveRequests, ack.ActiveSSHSessions)
			return nil
		},
	}
	addAdminFlags(cmd, &addr, &timeout, &asJSON)
	return cmd
}

// pollInterval is how often --wait reads the status between checks.
const pollInterval = 500 * time.Millisecond

// waitForQuiet polls status until both frontends hold no in-flight work.
func waitForQuiet(cmd *cobra.Command, client *adminClient, waitTimeout time.Duration) error {
	deadline := time.Now().Add(waitTimeout)
	for {
		raw, err := client.call("GET", "/status")
		if err != nil {
			return err
		}
		var payload inFlight
		if err := json.Unmarshal(raw, &payload); err != nil {
			return err
		}
		if payload.ActiveRequests == 0 && payload.ActiveSSHSessions == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("still draining: %d requests, %d ssh sessions in flight after %s",
				payload.ActiveRequests, payload.ActiveSSHSessions, waitTimeout)
		}
		// The last pause ends on the deadline, not up to an interval past it.
		pause := min(pollInterval, max(time.Until(deadline), 0))
		select {
		case <-time.After(pause):
		case <-cmd.Context().Done():
			return cmd.Context().Err()
		}
	}
}
