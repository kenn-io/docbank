package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"text/tabwriter"

	"github.com/spf13/cobra"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/home"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/kit/embedlocal"
)

func newProcessingLocalCommand() *cobra.Command {
	var server, embeddingServer, embeddingModel, keyFile string
	var embeddingDimensions int
	var dryRun, jsonOutput bool
	cmd := &cobra.Command{Use: "local", Short: "Set up vault-wide text indexing or an embedding server", Args: cobra.NoArgs,
		Example: "  docbank processing local --server local",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if server != "auto" && server != "local" {
				return usageError(errors.New("--server must be auto or local"))
			}
			keySet := cmd.Flags().Changed("embedding-api-key-file")
			if keySet || cmd.Flags().Changed("embedding-server") || cmd.Flags().Changed("embedding-model") || cmd.Flags().Changed("embedding-dimensions") {
				if embeddingServer == "" || embeddingModel == "" || embeddingDimensions <= 0 {
					return usageError(errors.New("--embedding-server, --embedding-model, and --embedding-dimensions must be provided together"))
				}
				if cmd.Flags().Changed("server") {
					return usageError(errors.New("--server cannot be combined with --embedding-server"))
				}
			}
			if keySet && strings.TrimSpace(keyFile) == "" {
				return usageError(errors.New("--embedding-api-key-file needs a file path"))
			}
			request := api.LocalTextPlanRequest{Server: server, EmbeddingServer: embeddingServer, EmbeddingModel: embeddingModel, EmbeddingDimensions: embeddingDimensions, EmbeddingAPIKeyFile: keyFile}
			if dryRun != jsonOutput {
				return usageError(errors.New("--dry-run and --json must be provided together"))
			}
			if dryRun {
				return reportLocalTextLanes(cmd, request)
			}
			c, err := daemonconn.Ensure(cmd.Context())
			if err != nil {
				return err
			}
			closeClient := sync.OnceValue(c.Close)
			defer func() { _ = closeClient() }()
			plan, err := c.API().PlanLocalText(cmd.Context(), &apiclient.PlanLocalTextRequestOptions{Body: &request})
			if err != nil {
				return err
			}
			if err := writeLocalTextPlan(cmd, *plan); err != nil {
				return err
			}
			if err := closeClient(); err != nil {
				return err
			}
			if err := installLocalText(cmd, *plan); err != nil {
				return err
			}
			applied, err := applyLocalText(cmd.Context(), *plan)
			if err != nil {
				if plan.Target != nil {
					const unsaved = "The embedding server choice was not saved. Your current setup stays active. "
					switch code, _ := daemonconn.ProblemCode(err); code {
					case "embedding_access_refused":
						return withHint(err, unsaved+"If the server requires a key, pass --embedding-api-key-file with a file that holds a key it accepts. Otherwise, check that the server allows requests from this computer.")
					case "embedding_runtime_unavailable":
						return withHint(err, unsaved+fmt.Sprintf("Check that %s is running and reachable from this computer.", plan.Target.EmbeddingServer))
					}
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
			return writeLocalTextResult(cmd.OutOrStdout(), result, applied.Skipped)
		}}
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "with --json, report which embedding lanes would move without changing the vault")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "print JSON lane report with --dry-run")
	cmd.Flags().StringVar(&server, "server", "auto", "embedding server: auto or local")
	cmd.Flags().StringVar(&embeddingServer, "embedding-server", "", "embedding server URL")
	cmd.Flags().StringVar(&keyFile, "embedding-api-key-file", "", "read the embedding server's API key from this private file")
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
		return writeCLIJSON(cmd.OutOrStdout(), struct {
			Available bool   `json:"available"`
			Reason    string `json:"reason"`
		}{false, "daemon_unavailable"})
	}
	if _, err := c.WaitForVault(cmd.Context(), cmd.ErrOrStderr()); err != nil {
		return err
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
func applyLocalText(ctx context.Context, plan api.LocalTextPlan) (result api.LocalTextResult, retErr error) {
	c, err := daemonconn.Ensure(ctx)
	if err != nil {
		return result, err
	}
	defer func() { retErr = errors.Join(retErr, c.Close()) }()
	body := &api.LocalTextApplyRequest{Server: plan.Server, PlanFingerprint: plan.Fingerprint, Consent: true}
	if plan.Target != nil {
		body.EmbeddingAPIKeyFile = plan.Target.EmbeddingAPIKeyFile
		body.EmbeddingServer, body.EmbeddingModel, body.EmbeddingDimensions = plan.Target.EmbeddingServer, plan.Target.EmbeddingModel, plan.Target.EmbeddingDimensions
	}
	applied, err := c.API().ApplyLocalText(ctx, &apiclient.ApplyLocalTextRequestOptions{Body: body})
	if err != nil {
		return result, err
	}
	return *applied, nil
}

// writeLocalTextResult prints the outcome, then each file setup left unconverted.
func writeLocalTextResult(w io.Writer, result string, skipped []processing.LocalTextSkipped) error {
	if _, err := fmt.Fprintln(w, result); err != nil {
		return fmt.Errorf("write text indexing result: %w", err)
	}
	for _, file := range skipped {
		if _, err := fmt.Fprintf(w, "Not converted: %s (%s)\n", file.Path, skippedReason(file.Code)); err != nil {
			return fmt.Errorf("write text indexing result: %w", err)
		}
	}
	return nil
}

// skippedReason words a setup skip code, adding what to do when the code alone
// doesn't say.
func skippedReason(code string) string {
	switch code {
	case "operator_required":
		return "Docbank couldn't finish converting this file and won't send it again; " +
			"check the daemon log, then add a re-exported copy to convert it"
	case "document_chars_exceeded":
		return "the text is longer than this profile's max_document_chars; " +
			"raise it, restart Docbank, then run setup again"
	}
	return strings.ReplaceAll(code, "_", " ")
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
func installLocalText(cmd *cobra.Command, plan api.LocalTextPlan) error {
	if !plan.Managed {
		return nil
	}
	for _, model := range localTextPlanModels(plan) {
		if err := installLocalTextWithRuntime(cmd, model, embedlocal.Endpoint, embedlocal.Install, stopOldEmbeddingServer); err != nil {
			return err
		}
	}
	return nil
}

func localTextPlanModels(plan api.LocalTextPlan) []string {
	var models []string
	for _, hop := range plan.Flow {
		model := hop.RuntimeDisclosure.Model
		if hop.Capability == "embedding" && model != "" && slices.Contains(hop.InputClasses, string(document.EmbeddingInputRenditionChunk)) && !slices.Contains(models, model) {
			models = append(models, model)
		}
	}
	return models
}

func installLocalTextWithRuntime(cmd *cobra.Command, model string,
	endpoint func(context.Context, embedlocal.Options) (string, error),
	install func(context.Context, embedlocal.InstallOptions) (embedlocal.Installation, error),
	stop func(context.Context, int) error,
) error {
	confirm := func(_ context.Context, bytes int64) (bool, error) {
		if _, err := fmt.Fprintf(cmd.OutOrStdout(), "Downloading local embeddings: %d bytes\n", bytes); err != nil {
			return false, fmt.Errorf("write download size: %w", err)
		}
		return true, nil
	}
	origin := func(ctx context.Context, model string, confirm func(context.Context, int64) (bool, error)) (string, error) {
		return localEmbeddingOriginWithRuntime(ctx, model, confirm, endpoint, install)
	}
	if stop == nil {
		_, err := origin(cmd.Context(), model, confirm)
		return err
	}
	return startWithRestart(cmd.Context(), origin, stop, model, confirm)
}
