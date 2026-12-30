package main

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/home"
	"go.kenn.io/kit/tui/termtext"
)

var backupCmd = &cobra.Command{
	Example: `  docbank backup init --repo ~/backup
  docbank backup create --repo ~/backup`,
	Long: `Snapshots go to a backup repository directory, given by --repo on every
subcommand or once in $DOCBANK_HOME/config.toml ([backup] repo = "/path").
Typical flow: backup init -> backup create -> backup list -> backup verify;
backup restore writes a separate vault directory and proves it (never in place).`,
	GroupID: groupOperations,
	Use:     "backup",
	Short:   "Create, restore, and clean up vault snapshots",
}

var (
	backupInitRepo string
	backupInitJSON bool
)

var backupInitCmd = &cobra.Command{
	Example: `  docbank backup init --repo ~/docbank-backup`,
	Use:     "init",
	Short:   "Initialize a backup repository",
	Args:    cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		repo, err := absoluteBackupRepo(backupInitRepo)
		if err != nil {
			return err
		}
		c, err := daemonconn.Ensure(cmd.Context())
		if err != nil {
			return err
		}
		created, err := c.API().InitBackupRepository(cmd.Context(), &apiclient.InitBackupRepositoryRequestOptions{Body: &apiclient.InitBackupRepositoryBody{Repo: new(repo)}})

		if err != nil {
			return err
		}
		if backupInitJSON {
			return writeBackupJSON(cmd.OutOrStdout(), created)
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "initialized backup repository %s at %s\n",
			created.ID, created.Path)
		if err != nil {
			return fmt.Errorf("writing backup init output: %w", err)
		}
		return nil
	},
}

var (
	backupClaimRepo string
	backupClaimYes  bool
	backupClaimJSON bool
)

var backupClaimCmd = &cobra.Command{
	Use: "claim", Short: "Assign existing backup history to this vault", Args: cobra.NoArgs,
	Example: `  docbank backup claim --repo ~/docbank-backup`,
	RunE: func(cmd *cobra.Command, _ []string) error {
		repo, err := absoluteBackupRepo(backupClaimRepo)
		if err != nil {
			return err
		}
		c, err := daemonconn.Ensure(cmd.Context())
		if err != nil {
			return err
		}
		preview, err := c.API().ClaimBackupRepository(cmd.Context(), &apiclient.ClaimBackupRepositoryRequestOptions{
			Body: &apiclient.ClaimBackupRepositoryBody{Repo: new(repo)},
		})
		if err != nil {
			return err
		}
		previewOut := cmd.OutOrStdout()
		if backupClaimJSON {
			previewOut = cmd.ErrOrStderr()
		}
		newest := preview.NewestAt
		if newest == "" {
			newest = "none"
		}
		if _, err := fmt.Fprintf(previewOut, "repository %s at %s\nsnapshots: %d\nnewest snapshot: %s\n", preview.ID, preview.Path, preview.SnapshotCount, newest); err != nil {
			return fmt.Errorf("writing backup claim preview: %w", err)
		}
		if preview.Owned {
			if backupClaimJSON {
				return writeBackupJSON(cmd.OutOrStdout(), preview)
			}
			if _, err := fmt.Fprintln(cmd.OutOrStdout(), "repository already belongs to this vault"); err != nil {
				return fmt.Errorf("writing backup claim status: %w", err)
			}
			return nil
		}
		if preview.Takeover {
			if _, err := fmt.Fprintln(previewOut, "another installation of this vault, such as the original of a restored copy, owns this repository; claiming it stops that installation's captures"); err != nil {
				return fmt.Errorf("writing backup claim preview: %w", err)
			}
		}
		if !backupClaimYes {
			if _, terminal := inputTerminal(cmd); !terminal {
				return withHint(usageError(errors.New("backup claim requires confirmation")), "review the repository history, then use --yes to confirm without stdin")
			}
			confirmed, err := confirmPrompt(cmd, previewOut, "Assign this repository and its history to this vault?")
			if err != nil {
				return err
			}
			if !confirmed {
				if backupClaimJSON {
					return writeBackupJSON(cmd.OutOrStdout(), preview)
				}
				if _, err := fmt.Fprintln(cmd.OutOrStdout(), "claim declined"); err != nil {
					return fmt.Errorf("writing backup claim decision: %w", err)
				}
				return nil
			}
		}
		// The fingerprint refuses the claim if the repository changed after this preview.
		claimed, err := c.API().ClaimBackupRepository(cmd.Context(), &apiclient.ClaimBackupRepositoryRequestOptions{
			Body: &apiclient.ClaimBackupRepositoryBody{Repo: new(repo), Fingerprint: new(preview.Fingerprint)},
		})
		if err != nil {
			return err
		}
		if backupClaimJSON {
			return writeBackupJSON(cmd.OutOrStdout(), claimed)
		}
		if _, err := fmt.Fprintf(cmd.OutOrStdout(), "claimed backup repository %s for this vault\n", preview.ID); err != nil {
			return fmt.Errorf("writing backup claim result: %w", err)
		}
		return nil
	},
}

var (
	backupCreateRepo        string
	backupCreateTag         string
	backupCreateJobs        int
	backupCreateForceUnlock bool
	backupCreateJSON        bool
	backupCreateProgress    string
)

var backupCreateCmd = &cobra.Command{
	Example: `  docbank backup create --repo ~/docbank-backup --tag weekly --json`,
	Use:     "create",
	Short:   "Create a verified snapshot of the live vault",
	Args:    cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		repo, err := absoluteBackupRepo(backupCreateRepo)
		if err != nil {
			return err
		}
		c, err := daemonconn.Ensure(cmd.Context())
		if err != nil {
			return err
		}
		opts := daemonconn.BackupCreateOptions{
			Repo: repo, Tag: backupCreateTag, Jobs: backupCreateJobs,
			ForceUnlock: backupCreateForceUnlock,
		}
		var snapshot api.BackupSnapshot
		if backupCreateJSON {
			response, requestErr := c.API().CreateBackupSnapshot(cmd.Context(), &apiclient.CreateBackupSnapshotRequestOptions{Body: &apiclient.CreateBackupSnapshotBody{Repo: new(opts.Repo), Tag: new(opts.Tag), Jobs: new(int64(opts.Jobs)), ForceUnlock: new(opts.ForceUnlock)}})
			err = requestErr
			if err == nil {
				snapshot = *response
			}

		} else {
			mode, modeErr := backupProgressModeFromFlag(backupCreateProgress)
			if modeErr != nil {
				return modeErr
			}
			renderer := newBackupProgressRenderer(cmd.ErrOrStderr(), mode)
			defer renderer.finish()
			snapshot, err = c.BackupCreateStream(cmd.Context(), opts, renderer.handle)
		}
		if err != nil {
			return err
		}
		if backupCreateJSON {
			return writeBackupJSON(cmd.OutOrStdout(), snapshot)
		}
		if snapshot.RepositoryWarning != "" {
			if _, err := fmt.Fprintf(cmd.ErrOrStderr(), "warning: %s\n", snapshot.RepositoryWarning); err != nil {
				return fmt.Errorf("writing backup folder warning: %w", err)
			}
		}
		parent := snapshot.ParentID
		if parent == "" {
			parent = "initial"
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(),
			"created snapshot %s (parent: %s); %d file(s), %d blob(s), %d byte(s) added\n",
			snapshot.ID, parent, snapshot.Files, snapshot.Blobs, snapshot.BytesAdded)
		if err != nil {
			return fmt.Errorf("writing backup create output: %w", err)
		}
		return writeBackupCoverage(cmd.OutOrStdout(), snapshot)
	},
}

var (
	backupListRepo string
	backupListJSON bool
)

var backupListCmd = &cobra.Command{
	Example: `  docbank backup list --repo ~/docbank-backup --json`,
	Use:     listCommand,
	Short:   "List backup snapshots",
	Args:    cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		repo, err := absoluteBackupRepo(backupListRepo)
		if err != nil {
			return err
		}
		c, err := daemonconn.Ensure(cmd.Context())
		if err != nil {
			return err
		}
		snapshots, err := c.API().ListBackupSnapshots(cmd.Context(), &apiclient.ListBackupSnapshotsRequestOptions{Query: &apiclient.ListBackupSnapshotsQuery{Repo: new(repo)}})

		if err != nil {
			return err
		}
		if backupListJSON {
			return writeBackupJSON(cmd.OutOrStdout(), *snapshots)
		}
		return writeBackupList(cmd.OutOrStdout(), snapshots.Items)
	},
}

var (
	backupVerifyRepo        string
	backupVerifyAll         bool
	backupVerifyQuick       bool
	backupVerifyJobs        int
	backupVerifyForceUnlock bool
	backupVerifyJSON        bool
	backupVerifyProgress    string
)

var backupVerifyCmd = &cobra.Command{
	Example: `  docbank backup verify --repo ~/docbank-backup --all --quick`,
	Use:     "verify [<snapshot>]",
	Short:   "Verify backup repository integrity",
	Args:    cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if backupVerifyAll && len(args) > 0 {
			return usageError(errors.New(
				"backup verify: SNAPSHOT and --all are mutually exclusive"))
		}
		repo, err := absoluteBackupRepo(backupVerifyRepo)
		if err != nil {
			return err
		}
		c, err := daemonconn.Ensure(cmd.Context())
		if err != nil {
			return err
		}
		opts := daemonconn.BackupVerifyOptions{
			Repo: repo, All: backupVerifyAll, Quick: backupVerifyQuick,
			Jobs: backupVerifyJobs, ForceUnlock: backupVerifyForceUnlock,
		}
		if len(args) == 1 {
			opts.SnapshotID = args[0]
		}
		var report api.BackupVerifyReport
		if backupVerifyJSON {
			response, requestErr := c.API().VerifyBackupRepository(cmd.Context(), &apiclient.VerifyBackupRepositoryRequestOptions{Body: &apiclient.VerifyBackupRepositoryBody{Repo: new(opts.Repo), SnapshotID: new(opts.SnapshotID), All: new(opts.All), Quick: new(opts.Quick), Jobs: new(int64(opts.Jobs)), ForceUnlock: new(opts.ForceUnlock)}})
			err = requestErr
			if err == nil {
				report = *response
			}

		} else {
			mode, modeErr := backupProgressModeFromFlag(backupVerifyProgress)
			if modeErr != nil {
				return modeErr
			}
			renderer := newBackupProgressRenderer(cmd.ErrOrStderr(), mode)
			defer renderer.finish()
			report, err = c.BackupVerifyStream(cmd.Context(), opts, renderer.handle)
		}
		if err != nil {
			return err
		}
		if backupVerifyJSON {
			if err := writeBackupJSON(cmd.OutOrStdout(), report); err != nil {
				return err
			}
		} else if err := writeBackupVerifyReport(cmd.OutOrStdout(), report); err != nil {
			return err
		}
		if len(report.Problems) > 0 {
			return integrityError(fmt.Errorf(
				"backup verify: found %d problem(s)", len(report.Problems)))
		}
		return nil
	},
}

var (
	backupRestoreRepo        string
	backupRestoreTarget      string
	backupRestoreOverwrite   bool
	backupRestoreJobs        int
	backupRestoreForceUnlock bool
	backupRestoreJSON        bool
	backupRestoreProgress    string
	backupRestoreStoreMap    string
)

var backupRestoreCmd = &cobra.Command{
	Example: `  docbank backup restore --repo ~/docbank-backup --target ~/restored-vault
  DOCBANK_HOME=~/restored-vault docbank vault info`,
	Long: `Restores the latest snapshot unless <snapshot> (from backup list) is given.
The target must be empty unless --overwrite.`,
	Use:   "restore [<snapshot>]",
	Short: "Restore and prove a snapshot in a separate vault directory",
	Args: func(cmd *cobra.Command, args []string) error {
		if err := cobra.MaximumNArgs(1)(cmd, args); err != nil {
			return err
		}
		if backupRestoreTarget == "" {
			return errors.New("backup restore: --target is required")
		}
		return nil
	},
	RunE: func(cmd *cobra.Command, args []string) error {
		repo, err := absoluteBackupRepo(backupRestoreRepo)
		if err != nil {
			return err
		}
		target, err := absoluteBackupTarget(backupRestoreTarget)
		if err != nil {
			return err
		}
		storeMap := ""
		if backupRestoreStoreMap != "" {
			storeMap, err = home.AbsolutePath(backupRestoreStoreMap)
			if err != nil {
				return usageError(fmt.Errorf(
					"resolving restore store map %q: %w", backupRestoreStoreMap, err,
				))
			}
			storeMap = filepath.Clean(storeMap)
		}
		c, err := daemonconn.Ensure(cmd.Context())
		if err != nil {
			return err
		}
		opts := daemonconn.BackupRestoreOptions{
			Repo: repo, Target: target, Overwrite: backupRestoreOverwrite,
			Jobs: backupRestoreJobs, ForceUnlock: backupRestoreForceUnlock,
			StoreMap: storeMap,
		}
		if len(args) == 1 {
			opts.SnapshotID = args[0]
		}
		interrupt, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		ctx, cancel := context.WithCancel(cmd.Context())
		defer cancel()
		// Restore default signal handling before disconnecting so a second
		// interrupt can exit even if writing progress is blocked.
		stopWatching := context.AfterFunc(interrupt, func() {
			stop()
			cancel()
		})
		defer stopWatching()
		var report api.BackupRestoreReport
		if backupRestoreJSON {
			response, requestErr := c.API().RestoreBackupSnapshot(ctx, &apiclient.RestoreBackupSnapshotRequestOptions{Body: &apiclient.RestoreBackupSnapshotBody{Repo: new(opts.Repo), Target: opts.Target, SnapshotID: new(opts.SnapshotID), Overwrite: new(opts.Overwrite), Jobs: new(int64(opts.Jobs)), ForceUnlock: new(opts.ForceUnlock), StoreMap: new(opts.StoreMap)}})
			err = daemonconn.RestoreRequestError(requestErr)
			if err == nil {
				report = *response
			}

		} else {
			mode, modeErr := backupProgressModeFromFlag(backupRestoreProgress)
			if modeErr != nil {
				return modeErr
			}
			renderer := newBackupProgressRenderer(cmd.ErrOrStderr(), mode)
			defer renderer.finish()
			report, err = c.BackupRestoreStream(ctx, opts, renderer.handle)
		}
		if err != nil {
			return err
		}
		if backupRestoreJSON {
			return writeBackupJSON(cmd.OutOrStdout(), report)
		}
		return writeBackupRestoreReport(cmd.OutOrStdout(), report)
	},
}

func absoluteBackupRepo(repo string) (string, error) {
	if repo == "" {
		return "", nil
	}
	abs, err := home.AbsolutePath(repo)
	if err != nil {
		return "", fmt.Errorf("resolving backup repository %q: %w", repo, err)
	}
	return filepath.Clean(abs), nil
}

func absoluteBackupTarget(target string) (string, error) {
	if target == "" {
		return "", errors.New("backup restore: --target is required")
	}
	abs, err := home.AbsolutePath(target)
	if err != nil {
		return "", fmt.Errorf("resolving backup restore target %q: %w", target, err)
	}
	return filepath.Clean(abs), nil
}

func writeBackupJSON(w io.Writer, value any) error {
	enc := jsontext.NewEncoder(w, jsontext.WithIndent("  "))
	if err := json.MarshalEncode(enc, value); err != nil {
		return fmt.Errorf("writing backup JSON: %w", err)
	}
	return nil
}

func writeBackupList(w io.Writer, snapshots []api.BackupSnapshot) error {
	if len(snapshots) == 0 {
		if _, err := fmt.Fprintln(w, "no snapshots found"); err != nil {
			return fmt.Errorf("writing empty backup list: %w", err)
		}
		return nil
	}
	rows := [][]string{{"SNAPSHOT", "CREATED", "FILES", "BLOBS", "BLOB BYTES", "BYTES ADDED", "PHOTO ASSETS/FILES/BYTES", "ALBUMS/MEMBERS", "HIDDEN/TRASHED", "CHECKOUTS/ENTRIES", "RECEIPTS", "TAG"}}
	var warnings []string
	var exclusions []string
	for _, snapshot := range snapshots {
		tag := snapshot.Tag
		if tag == "" {
			tag = "-"
		}
		coverage := []string{"unrecorded", "-", "-", "-", "-"}
		if snapshot.CoverageWarning != "" {
			coverage[0] = "unsupported"
			warnings = append(warnings, snapshot.ID+": "+snapshot.CoverageWarning)
		}
		if snapshot.Coverage != nil {
			c := snapshot.Coverage.Included
			coverage = []string{
				fmt.Sprintf("%d/%d/%d", c.PhotoAssets, c.PhotoFiles, c.PhotoBlobBytes),
				fmt.Sprintf("%d/%d", c.Albums, c.AlbumMembers),
				fmt.Sprintf("%d/%d", c.HiddenPhotos, c.TrashedPhotos),
				fmt.Sprintf("%d/%d", c.CheckoutDefinitions, c.CheckoutEntries),
				strconv.FormatInt(c.RetainedReceipts, 10),
			}
			for _, exclusion := range snapshot.Coverage.Excluded {
				if !slices.Contains(exclusions, exclusion) {
					exclusions = append(exclusions, exclusion)
				}
			}
		}
		row := []string{snapshot.ID, snapshot.CreatedAt, strconv.FormatInt(snapshot.Files, 10), strconv.FormatInt(snapshot.Blobs, 10), strconv.FormatInt(snapshot.BlobBytes, 10), strconv.FormatInt(snapshot.BytesAdded, 10)}
		row = append(row, coverage...)
		rows = append(rows, append(row, tag))
	}
	if err := termtext.WriteTable(w, rows); err != nil {
		return fmt.Errorf("writing backup list: %w", err)
	}
	for _, warning := range warnings {
		if _, err := fmt.Fprintln(w, warning); err != nil {
			return fmt.Errorf("writing backup coverage warning: %w", err)
		}
	}
	if len(exclusions) > 0 {
		if _, err := fmt.Fprintf(w, "excluded: %s\n", strings.Join(exclusions, ", ")); err != nil {
			return fmt.Errorf("writing backup exclusions: %w", err)
		}
	}
	return nil
}

func writeBackupVerifyReport(w io.Writer, report api.BackupVerifyReport) error {
	for _, problem := range report.Problems {
		if _, err := fmt.Fprintf(w, "problem: snapshot %s: %s\n",
			problem.SnapshotID, problem.Detail); err != nil {
			return fmt.Errorf("writing backup verification problem: %w", err)
		}
	}
	if _, err := fmt.Fprintf(w,
		"verified %d snapshot(s), %d blob(s), %s read; %d problem(s)\n",
		len(report.Snapshots), report.BlobsChecked, formatBackupBytes(report.BytesRead),
		len(report.Problems)); err != nil {
		return fmt.Errorf("writing backup verification summary: %w", err)
	}
	return nil
}

func writeBackupRestoreReport(w io.Writer, report api.BackupRestoreReport) error {
	lines := []string{
		fmt.Sprintf("restored snapshot %s to %s\n", report.SnapshotID, report.Target),
		fmt.Sprintf("database: %s (%s)\n", report.DatabasePath,
			formatBackupBytes(report.DatabaseBytes)),
		fmt.Sprintf("documents: %d blob(s), %s; %d packed in %d pack(s), %d loose\n",
			report.DocumentBlobs, formatBackupBytes(report.DocumentBytes), report.PackedBlobs,
			report.Packs, report.LooseBlobs),
	}
	if len(report.Fallbacks) > 0 {
		parts := make([]string, 0, len(report.Fallbacks))
		for _, fallback := range report.Fallbacks {
			parts = append(parts, fmt.Sprintf("%s=%d", fallback.Reason, fallback.Count))
		}
		lines = append(lines, "pack fallbacks: "+strings.Join(parts, ", ")+"\n")
	}
	if report.ExtrasFiles > 0 {
		lines = append(lines, fmt.Sprintf("extras: %d file(s)\n", report.ExtrasFiles))
	}
	if report.Storage != nil {
		lines = append(lines, fmt.Sprintf(
			"restored storage: %d loose file(s), %d live packed blob(s) in %d pack(s)\n",
			report.Storage.LooseBlobs, report.Storage.PackedBlobs, report.Storage.Packs))
		if report.Storage.DeadPackedBytes > 0 {
			lines = append(lines, fmt.Sprintf(
				"pending repack: %s still occupies immutable pack files; set DOCBANK_HOME to %q, "+
					"then run `docbank storage status` and `docbank storage repack` when ready\n",
				formatBackupBytes(report.Storage.DeadPackedBytes), report.Target))
		}
	}
	if report.StorageWarning != "" {
		lines = append(lines, "warning: "+report.StorageWarning+"\n")
	}
	lines = append(lines,
		"proof: content verified, SQLite integrity ok, manifest stats match\n",
		fmt.Sprintf("duration: %.1fs\n", report.DurationSeconds))
	for _, line := range lines {
		if _, err := io.WriteString(w, line); err != nil {
			return fmt.Errorf("writing backup restore output: %w", err)
		}
	}
	return nil
}

func init() {
	backupClaimCmd.Flags().StringVar(&backupClaimRepo, "repo", "", "backup repository directory")
	backupClaimCmd.Flags().BoolVar(&backupClaimYes, "yes", false, "confirm adoption without prompting")
	backupClaimCmd.Flags().BoolVar(&backupClaimJSON, "json", false, "print JSON to stdout")
	backupInitCmd.Flags().StringVar(&backupInitRepo, "repo", "", "backup repository directory")
	backupInitCmd.Flags().BoolVar(&backupInitJSON, "json", false, "print JSON to stdout")
	backupCreateCmd.Flags().StringVar(&backupCreateRepo, "repo", "", "backup repository directory")
	backupCreateCmd.Flags().StringVar(&backupCreateTag, "tag", "", "label recorded on the snapshot")
	backupCreateCmd.Flags().IntVar(&backupCreateJobs, "jobs", 0,
		"concurrent blob readers (0 uses one per CPU; use 1 for spinning disks or NAS shares)")
	backupCreateCmd.Flags().BoolVar(&backupCreateForceUnlock, "force-unlock", false,
		"break a fresh repository lock only when its owner is known to be gone")
	backupCreateCmd.Flags().BoolVar(&backupCreateJSON, "json", false, "print JSON to stdout")
	backupCreateCmd.Flags().StringVar(&backupCreateProgress, "progress", "auto",
		"progress output mode: auto, bar, or plain (suppressed by --json)")
	backupListCmd.Flags().StringVar(&backupListRepo, "repo", "", "backup repository directory")
	backupListCmd.Flags().BoolVar(&backupListJSON, "json", false, "print JSON to stdout")
	backupVerifyCmd.Flags().StringVar(&backupVerifyRepo, "repo", "", "backup repository directory")
	backupVerifyCmd.Flags().BoolVar(&backupVerifyAll, "all", false, "verify every snapshot")
	backupVerifyCmd.Flags().BoolVar(&backupVerifyQuick, "quick", false,
		"check repository structure without reading content bytes")
	backupVerifyCmd.Flags().IntVar(&backupVerifyJobs, "jobs", 0,
		"concurrent blob readers (0 uses one per CPU; use 1 for spinning disks or NAS shares)")
	backupVerifyCmd.Flags().BoolVar(&backupVerifyForceUnlock, "force-unlock", false,
		"break a fresh repository lock only when its owner is known to be gone")
	backupVerifyCmd.Flags().BoolVar(&backupVerifyJSON, "json", false, "print JSON to stdout")
	backupVerifyCmd.Flags().StringVar(&backupVerifyProgress, "progress", "auto",
		"progress output mode: auto, bar, or plain (suppressed by --json)")
	backupRestoreCmd.Flags().StringVar(&backupRestoreRepo, "repo", "", "backup repository directory")
	backupRestoreCmd.Flags().StringVar(&backupRestoreTarget, "target", "", "directory to restore into (required)")
	backupRestoreCmd.Flags().BoolVar(&backupRestoreOverwrite, "overwrite", false,
		"allow restoring into a non-empty target directory")
	backupRestoreCmd.Flags().IntVar(&backupRestoreJobs, "jobs", 0,
		"concurrent pack readers (0 uses one per CPU; use 1 for spinning disks or NAS shares)")
	backupRestoreCmd.Flags().BoolVar(&backupRestoreForceUnlock, "force-unlock", false,
		"break a fresh repository lock only when its owner is known to be gone")
	backupRestoreCmd.Flags().BoolVar(&backupRestoreJSON, "json", false, "print JSON to stdout")
	backupRestoreCmd.Flags().StringVar(&backupRestoreProgress, "progress", "auto",
		"progress output mode: auto, bar, or plain (suppressed by --json)")
	backupRestoreCmd.Flags().StringVar(&backupRestoreStoreMap, "store-map", "",
		"owner-private TOML mapping from source store IDs to configured target bindings")
	backupCmd.AddCommand(backupInitCmd, backupClaimCmd, backupCreateCmd, backupListCmd, backupVerifyCmd,
		backupRestoreCmd, backupForgetCmd, backupPruneCmd)
	rootCmd.AddCommand(backupCmd)
}

func writeBackupCoverage(w io.Writer, snapshot api.BackupSnapshot) error {
	if snapshot.CoverageWarning != "" {
		if _, err := fmt.Fprintf(w, "%s coverage: unsupported; %s\n", snapshot.ID, snapshot.CoverageWarning); err != nil {
			return fmt.Errorf("writing backup coverage warning: %w", err)
		}
		return nil
	}
	if snapshot.Coverage == nil {
		_, err := fmt.Fprintf(w, "%s coverage: unrecorded\n", snapshot.ID)
		if err != nil {
			return fmt.Errorf("writing backup coverage: %w", err)
		}
		return nil
	}
	c := snapshot.Coverage.Included
	_, err := fmt.Fprintf(w, "%s coverage: %d photo asset(s), %d photo file(s), %d verified photo byte(s); %d album(s), %d member(s), %d hidden, %d trashed; %d checkout(s), %d entries, %d receipt(s)\nexcluded: %s\n", snapshot.ID,
		c.PhotoAssets, c.PhotoFiles, c.PhotoBlobBytes, c.Albums, c.AlbumMembers, c.HiddenPhotos, c.TrashedPhotos, c.CheckoutDefinitions, c.CheckoutEntries, c.RetainedReceipts, strings.Join(snapshot.Coverage.Excluded, ", "))
	if err != nil {
		return fmt.Errorf("writing backup coverage: %w", err)
	}
	return nil
}
