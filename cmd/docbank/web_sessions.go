package main

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/docbank/internal/api"
)

var webSessionsJSON bool

var webSessionsCmd = &cobra.Command{
	Use: "sessions", Short: "List scoped browser sign-ins", Args: cobra.NoArgs,
	Long: `List browser sessions created by API key sign-in, with their expiry.
IDs are non-secret digests; revoke one to end that tab's access at once.
Sessions created by docbank web are not listed.`,
	Example: `  docbank web sessions --json
  docbank web sessions revoke <session-id>`,
	RunE: oneShot(func(ctx context.Context, c daemonCall) error {
		records, err := c.WebSignIns(ctx)
		if err != nil {
			return err
		}
		if webSessionsJSON {
			return json.MarshalWrite(c.cmd.OutOrStdout(), struct {
				Items []api.WebSignInRecord `json:"items"`
			}{Items: records})
		}
		for _, record := range records {
			if _, err := fmt.Fprintf(c.cmd.OutOrStdout(), "%s  expires %s\n", record.ID, record.ExpiresAt.UTC().Format(time.RFC3339)); err != nil {
				return fmt.Errorf("printing browser sign-ins: %w", err)
			}
		}
		if len(records) == 0 {
			_, err = fmt.Fprintln(c.cmd.OutOrStdout(), "no scoped browser sign-ins")
		}
		if err != nil {
			return fmt.Errorf("printing browser sign-in status: %w", err)
		}
		return nil
	}),
}

var webSessionsRevokeCmd = &cobra.Command{
	Use: "revoke <session-id>", Short: "Revoke a scoped browser sign-in", Args: cobra.ExactArgs(1),
	Example: `  docbank web sessions revoke <session-id>`,
	RunE: oneShot(func(ctx context.Context, c daemonCall) error {
		if err := c.RevokeWebSignIn(ctx, c.args[0]); err != nil {
			return err
		}
		_, err := fmt.Fprintln(c.cmd.OutOrStdout(), "browser sign-in revoked")
		if err != nil {
			return fmt.Errorf("printing browser sign-in status: %w", err)
		}
		return nil
	}),
}

func init() {
	webSessionsCmd.Flags().BoolVar(&webSessionsJSON, "json", false, "print JSON with session IDs and expiry dates")
	webSessionsCmd.AddCommand(webSessionsRevokeCmd)
	webCmd.AddCommand(webSessionsCmd)
}
