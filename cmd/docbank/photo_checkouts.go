package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/store"
)

func checkoutSelection(cmd *cobra.Command) (store.PhotoCheckoutSelection, error) {
	assets, _ := cmd.Flags().GetStringSlice("asset")
	albums, _ := cmd.Flags().GetStringSlice("album")
	all, _ := cmd.Flags().GetBool("all")
	years, _ := cmd.Flags().GetString("years")
	selection := store.PhotoCheckoutSelection{AssetIDs: assets, AlbumIDs: albums, All: all}
	if years != "" {
		from, to, found := strings.Cut(years, ":")
		if !found {
			to = from
		}
		start, err := strconv.Atoi(from)
		if err != nil {
			return selection, errors.New("years must be YYYY or YYYY:YYYY")
		}
		end, err := strconv.Atoi(to)
		if err != nil {
			return selection, errors.New("years must be YYYY or YYYY:YYYY")
		}
		selection.Years = &store.PhotoCheckoutYears{From: start, To: end}
	}
	return selection, store.ValidatePhotoCheckoutSelection(selection)
}

func newPhotoCheckoutCmd() *cobra.Command {
	command := &cobra.Command{Use: "checkout", Short: "Create writable photo copies", Long: `Estimate a selection, then create verified writable copies in an empty folder.
The folder must be on the daemon's computer. List or inspect saved checkouts.
Use retire to release source holds.`, Args: cobra.NoArgs, Annotations: map[string]string{helpOnlyAnnotation: helpOnlyMarker},
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() }}
	for _, create := range []bool{false, true} {
		use, short, args := "estimate", "Estimate selected files and bytes", cobra.NoArgs
		example := "  docbank photos checkout estimate --years 2024:2025"
		if create {
			example = "  docbank photos checkout create ./photos --all --byte-limit 1000000000"
			use, short, args = "create <destination>", "Copy selected photos to an empty daemon-host folder", cobra.ExactArgs(1)
		}
		child := &cobra.Command{Use: use, Short: short, Example: example, Args: args, RunE: func(cmd *cobra.Command, args []string) error {
			selection, err := checkoutSelection(cmd)
			if err != nil {
				return usageError(err)
			}
			var request api.PhotoCheckoutCreateRequest
			if create {
				if args[0] == "" {
					return usageError(errors.New("destination must not be empty"))
				}
				destination, err := filepath.Abs(args[0])
				if err != nil {
					return err
				}
				limit, _ := cmd.Flags().GetInt64("byte-limit")
				request = api.PhotoCheckoutCreateRequest{Selection: selection, Destination: destination, ByteLimit: limit}
			}
			return oneShot(func(ctx context.Context, connection *daemonconn.Connection) error {
				if create {
					result, err := connection.CreatePhotoCheckout(ctx, request)
					if err != nil {
						return err
					}
					return writeCLIJSON(cmd.OutOrStdout(), result)
				}
				estimate, err := connection.EstimatePhotoCheckout(ctx, selection)
				if err != nil {
					return err
				}
				return writeCLIJSON(cmd.OutOrStdout(), estimate)
			})(cmd, args)
		}}
		child.Flags().StringSlice("asset", nil, "asset IDs")
		child.Flags().StringSlice("album", nil, "album IDs")
		child.Flags().String("years", "", "capture year or inclusive YYYY:YYYY range")
		child.Flags().Bool("all", false, "select the full visible library")
		if create {
			child.Flags().Int64("byte-limit", 0, "maximum copied bytes; required with --all")
		}
		command.AddCommand(child)
	}
	command.AddCommand(&cobra.Command{Use: listCommand, Short: "List photo checkouts", Example: "  docbank photos checkout list", Args: cobra.NoArgs, RunE: oneShot(func(ctx context.Context, c daemonCall) error {
		out, err := c.PhotoCheckouts(ctx)
		if err != nil {
			return err
		}
		for _, checkout := range out {
			if checkout.SkippedPhotoCount > 0 {
				if _, err := fmt.Fprintf(c.cmd.ErrOrStderr(), "%s: %d photos skipped\n", checkout.ID, checkout.SkippedPhotoCount); err != nil {
					return fmt.Errorf("writing checkout skip summary: %w", err)
				}
			}
		}
		return writeCLIJSON(c.cmd.OutOrStdout(), out)
	})})
	status := &cobra.Command{Use: "status <checkout-id>", Short: "Inspect photo checkout progress", Example: "  docbank photos checkout status 00000000-0000-4000-8000-000000000001", Args: cobra.ExactArgs(1), RunE: oneShot(func(ctx context.Context, c daemonCall) error {
		after, _ := c.cmd.Flags().GetString("after")
		limit, _ := c.cmd.Flags().GetInt("limit")
		out, err := c.PhotoCheckoutStatus(ctx, c.args[0], after, limit)
		if err != nil {
			return err
		}
		if out.Checkout.SkippedPhotoCount > 0 {
			if _, err := fmt.Fprintf(c.cmd.ErrOrStderr(), "%d photos skipped\n", out.Checkout.SkippedPhotoCount); err != nil {
				return fmt.Errorf("writing checkout skip summary: %w", err)
			}
		}
		return writeCLIJSON(c.cmd.OutOrStdout(), out)
	})}
	status.Flags().String("after", "", "file ID from the previous page")
	status.Flags().Int("limit", 100, "entries per page (1-250)")
	command.AddCommand(status)
	command.AddCommand(&cobra.Command{Use: "retire <checkout-id>", Short: "Release source holds; the destination stays protected until copies are cleared", Example: "  docbank photos checkout retire 00000000-0000-4000-8000-000000000001", Args: cobra.ExactArgs(1), RunE: oneShot(func(ctx context.Context, c daemonCall) error {
		out, err := c.RetirePhotoCheckout(ctx, c.args[0])
		if err != nil {
			return err
		}
		return writeCLIJSON(c.cmd.OutOrStdout(), out)
	})})
	for _, spec := range []struct{ action, short string }{
		{"scan", "Inspect checkout edits and untracked files"},
		{"commit", "Commit stable checkout edits as new versions"},
		{"rebind", "Verify and bind a restored checkout folder"},
	} {
		action := spec.action
		args := cobra.ExactArgs(1)
		use := action + " <checkout-id>"
		example := "  docbank photos checkout " + action + " 00000000-0000-4000-8000-000000000001"
		if action == "rebind" {
			use += " <destination>"
			args = cobra.ExactArgs(2)
			example += " ./photos"
		}
		command.AddCommand(&cobra.Command{Use: use, Example: example, Short: spec.short, Args: args, RunE: func(cmd *cobra.Command, args []string) error {
			if action == "rebind" && args[1] == "" {
				return usageError(errors.New("destination must not be empty"))
			}
			return oneShot(func(ctx context.Context, connection *daemonconn.Connection) error {
				if action == "commit" {
					out, err := connection.CommitPhotoCheckout(ctx, args[0])
					if err != nil {
						return err
					}
					return writeCLIJSON(cmd.OutOrStdout(), out)
				}
				var out api.PhotoCheckoutCreateResult
				var err error
				if action == "scan" {
					out, err = connection.ScanPhotoCheckout(ctx, args[0])
				} else {
					destination, pathErr := filepath.Abs(args[1])
					if pathErr != nil {
						return pathErr
					}
					out, err = connection.RebindPhotoCheckout(ctx, args[0], destination)
				}
				if err != nil {
					return err
				}
				return writeCLIJSON(cmd.OutOrStdout(), out)
			})(cmd, args)
		}})
	}
	return command
}

func init() { photosCmd.AddCommand(newPhotoCheckoutCmd()) }
