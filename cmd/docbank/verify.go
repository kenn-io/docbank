package main

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"
)

var verifyCmd = &cobra.Command{
	Example: `  docbank vault verify`,
	Long: `Re-hashes every stored blob and checks metadata. Exit 6 means integrity
findings; exit 5 means the vault is busy; other nonzero codes mean the check
could not finish.`,
	GroupID: groupOperations,
	Use:     "verify",
	Short:   "Validate metadata and re-hash every stored blob",
	Args:    cobra.NoArgs,
	RunE: oneShot(func(ctx context.Context, c daemonCall) error {
		rep, err := c.API().Verify(ctx)

		if err != nil {
			return err
		}
		for _, p := range rep.Problems {
			if p.StoreID == "" {
				_, _ = fmt.Fprintf(c.cmd.OutOrStdout(), "%s: %s\n", p.Problem, p.Hash)
			} else {
				_, _ = fmt.Fprintf(
					c.cmd.OutOrStdout(), "%s: %s (store %s)\n",
					p.Problem, p.Hash, p.StoreID,
				)
			}
		}
		for _, problem := range rep.MetadataProblems {
			_, _ = fmt.Fprintf(c.cmd.OutOrStdout(), "metadata: %s\n", problem)
		}
		problemCount := len(rep.Problems) + len(rep.MetadataProblems)
		_, _ = fmt.Fprintf(c.cmd.OutOrStdout(), "%d blob(s) ok, %d problem(s)\n",
			rep.OK, problemCount)
		if problemCount > 0 {
			return integrityError(fmt.Errorf("verify found %d problem(s)", problemCount))
		}
		return nil
	}),
}

func init() { registerGroupedCommand(vaultCmd, verifyCmd, "verify") }
