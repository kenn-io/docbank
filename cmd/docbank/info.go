package main

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"

	"github.com/spf13/cobra"
)

var infoJSON bool

var infoCmd = &cobra.Command{
	Example: `  docbank vault info
  DOCBANK_HOME=/tmp/scratch-vault docbank vault info --json`,
	Long: `Prints the vault ID, home path and live/trash/history/storage counts.
Creates an empty vault on first use of a new DOCBANK_HOME.`,
	GroupID: groupOperations,
	Use:     "info",
	Short:   "Identify the selected vault and summarize its contents",
	Args:    cobra.NoArgs,
	RunE: oneShot(func(ctx context.Context, c daemonCall) error {
		info, err := c.API().VaultInfo(ctx)

		if err != nil {
			return err
		}
		if infoJSON {
			enc := jsontext.NewEncoder(c.cmd.OutOrStdout(), jsontext.WithIndent("  "))
			return json.MarshalEncode(enc, info)
		}

		physicalBytes := info.Storage.LooseBytes + info.Storage.PackStoredBytes
		_, _ = fmt.Fprintf(c.cmd.OutOrStdout(), "vault: %s\n", info.VaultID)
		_, _ = fmt.Fprintf(c.cmd.OutOrStdout(), "home: %q\n", info.VaultPath)
		_, _ = fmt.Fprintf(c.cmd.OutOrStdout(), "live: %d file(s), %d folder(s)\n",
			info.LiveFiles, info.LiveDirectories)
		_, _ = fmt.Fprintf(c.cmd.OutOrStdout(), "trash: %d node(s)\n", info.TrashedNodes)
		_, _ = fmt.Fprintf(c.cmd.OutOrStdout(), "history: %d version(s), %d logical byte(s)\n",
			info.ContentVersions, info.LogicalVersionBytes)
		_, _ = fmt.Fprintf(c.cmd.OutOrStdout(), "content: %d tracked blob(s), %d raw byte(s)\n",
			info.TrackedBlobs, info.TrackedBlobBytes)
		_, _ = fmt.Fprintf(c.cmd.OutOrStdout(), "blob storage: %d stored byte(s); %d loose blob(s), %d pack(s)\n",
			physicalBytes, info.Storage.LooseBlobs, info.Storage.Packs)
		if info.Storage.DeadPackedBytes > 0 {
			_, _ = fmt.Fprintf(c.cmd.OutOrStdout(), "pending repack: %d stored byte(s)\n",
				info.Storage.DeadPackedBytes)
		}
		return nil
	}),
}

func init() {
	infoCmd.Flags().BoolVar(&infoJSON, "json", false, "print JSON to stdout")
	registerGroupedCommand(vaultCmd, infoCmd, "info")
}
