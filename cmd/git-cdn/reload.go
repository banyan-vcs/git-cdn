package main

import (
	"fmt"
	"time"

	"github.com/spf13/cobra"
)

// changePayload is one setting a reload reported.
type changePayload struct {
	Field string `json:"field"`
	Old   string `json:"old"`
	New   string `json:"new"`
	Note  string `json:"note"`
}

func newReloadCommand() *cobra.Command {
	var (
		addr    string
		timeout time.Duration
		asJSON  bool
	)
	cmd := &cobra.Command{
		Use:   "reload",
		Short: "Re-read the node's configuration file",
		Long: "Re-read the YAML the node started from and apply the reloadable\n" +
			"subset live: cache budgets, admission limits, request size caps,\n" +
			"timeouts and the auth probe lifetime. Settings fixed at construction\n" +
			"that differ from the file are reported as restart-required; the\n" +
			"report persists across reloads until the node restarts into them.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			client := newAdminClient(cmd.Context(), addr, timeout)
			var payload struct {
				Applied         []changePayload `json:"applied"`
				RestartRequired []changePayload `json:"restart_required"`
			}
			if printed, err := client.fetch(cmd, asJSON, "POST", "/reload", &payload); err != nil || printed {
				return err
			}
			out := cmd.OutOrStdout()
			if len(payload.Applied) == 0 && len(payload.RestartRequired) == 0 {
				fmt.Fprintln(out, "nothing to do")
				return nil
			}
			for _, change := range payload.Applied {
				fmt.Fprintf(out, "applied   %s: %s -> %s\n", change.Field, change.Old, change.New)
			}
			for _, change := range payload.RestartRequired {
				// A note marks a setting that is already live in part: it
				// says what the restart still has to complete.
				if change.Note != "" {
					fmt.Fprintf(out, "restart   %s: %s -> %s (%s)\n", change.Field, change.Old, change.New, change.Note)
					continue
				}
				fmt.Fprintf(out, "restart   %s: %s -> %s\n", change.Field, change.Old, change.New)
			}
			return nil
		},
	}
	addAdminFlags(cmd, &addr, &timeout, &asJSON)
	return cmd
}
