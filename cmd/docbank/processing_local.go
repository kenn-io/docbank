package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"text/tabwriter"

	"github.com/spf13/cobra"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/home"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/kit/embedlocal"
)

func newProcessingLocalCommand() *cobra.Command {
	var server, embeddingServer, embeddingModel string
	var embeddingDimensions int
	var dryRun, jsonOutput bool
	cmd := &cobra.Command{Use: "local", Short: "Set up vault-wide text indexing or an embedding server", Args: cobra.NoArgs,
		Example: "  docbank processing local --server local",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if server != "auto" && server != "local" {
				return usageError(errors.New("--server must be auto or local"))
			}
			if cmd.Flags().Changed("embedding-server") || cmd.Flags().Changed("embedding-model") || cmd.Flags().Changed("embedding-dimensions") {
				if embeddingServer == "" || embeddingModel == "" || embeddingDimensions <= 0 {
					return usageError(errors.New("--embedding-server, --embedding-model, and --embedding-dimensions must be provided together"))
				}
				if cmd.Flags().Changed("server") {
					return usageError(errors.New("--server cannot be combined with --embedding-server"))
				}
			}
			if dryRun != jsonOutput {
				return usageError(errors.New("--dry-run and --json must be provided together"))
			}
			if dryRun {
				return reportLocalTextLanes(cmd, api.LocalTextPlanRequest{Server: server, EmbeddingServer: embeddingServer, EmbeddingModel: embeddingModel, EmbeddingDimensions: embeddingDimensions})
			}
			c, err := daemonconn.Ensure(cmd.Context())
			if err != nil {
				return err
			}
			closeClient := sync.OnceValue(c.Close)
			defer func() { _ = closeClient() }()
			plan, err := c.API().PlanLocalText(cmd.Context(), &apiclient.PlanLocalTextRequestOptions{Body: &api.LocalTextPlanRequest{Server: server, EmbeddingServer: embeddingServer, EmbeddingModel: embeddingModel, EmbeddingDimensions: embeddingDimensions}})
			if err != nil {
				return err
			}
			if err := writeLocalTextPlan(cmd, *plan); err != nil {
				return err
			}
			if err := closeClient(); err != nil {
				return err
			}
			if err := installLocalText(cmd, plan.Managed); err != nil {
				return err
			}
			if err := applyLocalText(cmd.Context(), *plan); err != nil {
				if code, _ := daemonconn.ProblemCode(err); plan.Target != nil && code == "embedding_runtime_unavailable" {
					return withHint(err, fmt.Sprintf("The embedding server choice was not saved. Your current setup stays active. Check that %s is running and reachable from this computer, then run this command again.", plan.Target.EmbeddingServer))
				}
				return err
			}
			layout, err := home.Resolve()
			if err != nil {
				return err
			}
			result := "Text indexing enabled for this vault and new imports."
			if plan.Target != nil {
				result = "Switched to the embedding server."
			}
			_, _, err = daemonconn.Restart(cmd.Context(), layout.Root, false)
			if err != nil {
				return fmt.Errorf("text indexing choice saved; run docbank daemon start to activate it: %w", err)
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), result)
			if err != nil {
				return fmt.Errorf("write text indexing result: %w", err)
			}
			return nil
		}}
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "with --json, report which embedding lanes would move without changing the vault")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "with --dry-run, print the lane report as JSON")
	cmd.Flags().StringVar(&server, "server", "auto", "embedding server: auto or local")
	cmd.Flags().StringVar(&embeddingServer, "embedding-server", "", "embedding server URL")
	cmd.Flags().StringVar(&embeddingModel, "embedding-model", "", "embedding model")
	cmd.Flags().IntVar(&embeddingDimensions, "embedding-dimensions", 0, "embedding dimensions")
	return cmd
}

func reportLocalTextLanes(cmd *cobra.Command, request api.LocalTextPlanRequest) (retErr error) {
	c, ok, err := daemonconn.Running(cmd.Context())
	if err != nil {
		return err
	}
	if !ok {
		layout, err := home.Resolve()
		if err != nil {
			return err
		}
		_, _, running, err := daemonconn.Find(cmd.Context(), layout.Root)
		if err != nil {
			return err
		}
		reason := "daemon_unavailable"
		if running {
			reason = "daemon_version_mismatch"
		}
		return writeCLIJSON(cmd.OutOrStdout(), struct {
			Available bool   `json:"available"`
			Reason    string `json:"reason"`
		}{false, reason})
	}
	defer func() { retErr = errors.Join(retErr, c.Close()) }()
	result, err := c.API().ReportLocalTextLanes(cmd.Context(), &apiclient.ReportLocalTextLanesRequestOptions{Body: &request})
	if err != nil {
		return err
	}
	return writeCLIJSON(cmd.OutOrStdout(), struct {
		Available bool                       `json:"available"`
		Lanes     []processing.LocalTextLane `json:"lanes"`
		Reason    *string                    `json:"reason,omitempty"`
	}{true, result.Lanes, result.Reason})
}

// applyLocalText acquires a fresh proven connection after any download.
func applyLocalText(ctx context.Context, plan api.LocalTextPlan) (retErr error) {
	c, err := daemonconn.Ensure(ctx)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, c.Close()) }()
	body := &api.LocalTextApplyRequest{Server: plan.Server, PlanFingerprint: plan.Fingerprint, Consent: true}
	if plan.Target != nil {
		body.EmbeddingServer, body.EmbeddingModel, body.EmbeddingDimensions = plan.Target.EmbeddingServer, plan.Target.EmbeddingModel, plan.Target.EmbeddingDimensions
	}
	_, err = c.API().ApplyLocalText(ctx, &apiclient.ApplyLocalTextRequestOptions{Body: body})
	return err
}

func writeLocalTextPlan(cmd *cobra.Command, p api.LocalTextPlan) error {
	w := tabwriter.NewWriter(cmd.OutOrStdout(), 2, 4, 2, ' ', 0)
	if p.Target != nil {
		names := make([]string, 0, len(p.Profiles))
		for _, profile := range p.Profiles {
			names = append(names, profile.Name)
		}
		_, _ = fmt.Fprintf(w, "profiles:\t%s\n", strings.Join(names, ", "))
		_, _ = fmt.Fprintf(w, "server:\t%s\nmodel:\t%s\ndimensions:\t%d\n", p.Target.EmbeddingServer, p.Target.EmbeddingModel, p.Target.EmbeddingDimensions)
	} else {
		_, _ = fmt.Fprintf(w, "profile:\t%s\nserver:\t%s\n", p.Profile, p.Server)
	}
	_, _ = fmt.Fprintf(w, "index:\t%s\nscope:\t%s\n", p.VectorEffect, p.Scope)
	_, _ = fmt.Fprintf(w, "retained:\t%s\n", strings.Join(p.RetainedClasses, ", "))
	for _, reason := range p.Retained {
		_, _ = fmt.Fprintf(w, "kept:\t%s\n", reason)
	}
	if err := w.Flush(); err != nil {
		return fmt.Errorf("write local text plan: %w", err)
	}
	return writeProcessingFlow(cmd, p.Flow)
}

// installLocalText installs the shared embeddings server when it is missing.
// Running the command is the approval, so Kit's pre-download callback only
// reports the download size.
func installLocalText(cmd *cobra.Command, managed bool) error {
	return installLocalTextWithRuntime(cmd, managed, embedlocal.TextModel, embedlocal.Endpoint, embedlocal.Install)
}

func installLocalTextWithRuntime(cmd *cobra.Command, managed bool, model string,
	endpoint func(context.Context, embedlocal.Options) (string, error),
	install func(context.Context, embedlocal.InstallOptions) (embedlocal.Installation, error),
) error {
	if !managed {
		return nil
	}
	confirm := func(_ context.Context, bytes int64) (bool, error) {
		if _, err := fmt.Fprintf(cmd.OutOrStdout(), "Downloading local embeddings: %d bytes\n", bytes); err != nil {
			return false, fmt.Errorf("write download size: %w", err)
		}
		return true, nil
	}
	_, err := localEmbeddingOriginWithRuntime(cmd.Context(), model, confirm, endpoint, install)
	return err
}
