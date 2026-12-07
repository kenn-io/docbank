package main

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"

	"go.kenn.io/docbank/internal/apiclient"
)

var gcRun bool

var gcCmd = &cobra.Command{
	Example: `  docbank vault gc
  docbank vault gc --run`,
	GroupID: groupOperations,
	Use:     "gc",
	Short:   "Reclaim unreachable blobs (dry-run unless --run)",
	Long: `Remove authority for blobs with no remaining references. With --run, loose files
are reclaimed immediately; packed payload becomes logically dead and requires a
separate storage repack to reclaim physical pack space.`,
	Args: cobra.NoArgs,
	RunE: oneShot(func(ctx context.Context, c daemonCall) error {
		rep, err := c.API().Gc(ctx, &apiclient.GcRequestOptions{Body: &apiclient.GcBody{Run: gcRun}})

		if err != nil {
			return err
		}
		_, _ = fmt.Fprintf(c.cmd.OutOrStdout(),
			"%d candidate blob(s), %d untracked file(s), %d loose byte(s) reclaimable\n",
			rep.CandidateBlobs, rep.UntrackedFiles, rep.ReclaimableBytes)
		if rep.PendingPackedBlobs > 0 {
			_, _ = fmt.Fprintf(c.cmd.OutOrStdout(),
				"%d packed blob(s), %d stored byte(s) pending repack\n",
				rep.PendingPackedBlobs, rep.PendingPackedBytes)
			if gcRun {
				_, _ = fmt.Fprintln(c.cmd.OutOrStdout(), "Run docbank storage repack to reclaim space. Default thresholds can skip recent or small sparse packs; see docbank storage repack --help.")
			}
		}
		if !gcRun {
			if rep.CandidateBlobs+rep.UntrackedFiles > 0 {
				_, _ = fmt.Fprintln(c.cmd.OutOrStdout(), "dry run — pass --run to delete")
			}
			return nil
		}
		if rep.Removed > 0 {
			_, _ = fmt.Fprintf(c.cmd.OutOrStdout(),
				"removed %d blob record(s); reclaimed %d loose file(s), %d byte(s)\n",
				rep.RemovedBlobs, rep.ReclaimedFiles, rep.ReclaimableBytes)
		}
		return nil
	}),
}

func init() {
	gcCmd.Flags().BoolVar(&gcRun, "run", false, "apply the change (default is a dry run)")
	registerGroupedCommand(vaultCmd, gcCmd, "gc")
}
