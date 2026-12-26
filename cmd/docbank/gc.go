package main

import (
	"fmt"

	"github.com/spf13/cobra"

	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/daemonconn"
)

var gcRun bool

var gcCmd = &cobra.Command{
	Example: `  docbank vault gc
  docbank vault gc --run`,
	GroupID: groupOperations,
	Use:     "gc",
	Short:   "Reclaim unreachable blobs (dry-run unless --run)",
	Long: `Remove authority for blobs with no remaining references, and text extracted from
documents that were permanently deleted. With --run, loose files
are reclaimed immediately; packed payload becomes logically dead and requires a
separate storage repack to reclaim physical pack space.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		c, err := daemonconn.Ensure(cmd.Context())
		if err != nil {
			return err
		}
		rep, err := c.API().Gc(cmd.Context(), &apiclient.GcRequestOptions{Body: &apiclient.GcBody{Run: gcRun}})

		if err != nil {
			return err
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(),
			"%d candidate blob(s), %d untracked file(s), %d loose byte(s) reclaimable\n",
			rep.CandidateBlobs, rep.UntrackedFiles, rep.ReclaimableBytes)
		if rep.UnattachedTexts > 0 {
			state := "keep deleted documents on disk"
			if gcRun {
				state = "of deleted documents removed"
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%d extracted text(s) %s\n", rep.UnattachedTexts, state)
		}
		if rep.PendingPackedBlobs > 0 {
			_, _ = fmt.Fprintf(cmd.OutOrStdout(),
				"%d packed blob(s), %d stored byte(s) pending repack\n",
				rep.PendingPackedBlobs, rep.PendingPackedBytes)
			if gcRun {
				_, _ = fmt.Fprintln(cmd.OutOrStdout(), "Run docbank storage repack to reclaim space. Default thresholds can skip recent or small sparse packs; see docbank storage repack --help.")
			}
		}
		if !gcRun {
			if rep.CandidateBlobs+rep.UntrackedFiles+rep.UnattachedTexts > 0 {
				_, _ = fmt.Fprintln(cmd.OutOrStdout(), "dry run — pass --run to delete")
			}
			return nil
		}
		if rep.Removed > 0 {
			_, _ = fmt.Fprintf(cmd.OutOrStdout(),
				"removed %d blob record(s); reclaimed %d loose file(s), %d byte(s)\n",
				rep.RemovedBlobs, rep.ReclaimedFiles, rep.ReclaimableBytes)
		}
		return nil
	},
}

func init() {
	gcCmd.Flags().BoolVar(&gcRun, "run", false, "apply the change (default is a dry run)")
	registerGroupedCommand(vaultCmd, gcCmd, "gc")
}
