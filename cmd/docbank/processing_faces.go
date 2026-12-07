package main

import (
	"context"
	"io"

	"github.com/spf13/cobra"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/kit/embedlocal"
)

func newProcessingFacesCommand() *cobra.Command {
	return &cobra.Command{Use: "faces", Short: "Turn on local face suggestions", Example: "  docbank processing faces", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, args []string) error {
		// The model download can outlast the daemon's idle exit, so the plan
		// and the apply each run against their own connection.
		var fingerprint string
		err := oneShot(func(ctx context.Context, c *daemonconn.Connection) error {
			plan, err := c.API().PlanFaces(ctx)
			if err != nil {
				return err
			}
			fingerprint = plan.Fingerprint
			return writeLocalTextPlan(cmd, *plan)
		})(cmd, args)
		if err != nil {
			return err
		}
		if err := installLocalTextWithRuntime(cmd, true, embedlocal.FaceModel, embedlocal.Endpoint, embedlocal.Install); err != nil {
			return err
		}
		return oneShot(func(ctx context.Context, c *daemonconn.Connection) error {
			_, err := c.API().ApplyFaces(ctx, &apiclient.ApplyFacesRequestOptions{Body: &api.FaceSetupApplyRequest{PlanFingerprint: fingerprint, Consent: true}})
			if err != nil {
				return err
			}
			_, err = io.WriteString(cmd.OutOrStdout(), "Face suggestions enabled.\n")
			return err
		})(cmd, args)
	}}
}
