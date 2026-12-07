package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"mime"
	"os"
	"path/filepath"
	"strings"
	"uuid"

	"github.com/spf13/cobra"

	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/daemonconn"
)

var (
	mediaAcquire                                                 bool
	mediaCursor, mediaProfile, mediaInputID                      string
	mediaLimit                                                   int
	mediaFile, mediaReferenceFile, mediaOperationID              string
	mediaOccurrenceRef, mediaOccurrenceRevision, mediaPersonRef  string
	mediaSpeakerLabel, mediaSourceID, mediaOccurrenceID          string
	mediaSourceVersionID, mediaContentVersionID                  string
	mediaArtifactKind, mediaOrigin, mediaProvider, mediaLanguage string
	mediaPlanFile                                                string
)

var mediaCmd = &cobra.Command{
	Example: `  docbank media list`,
	Long: `Retain recordings and transcripts. Output: JSON receipts and pages.
source ID: recording identity from submit or list.
occurrence: one caller's reference and revision for that recording.
origin: registered acquisition site from origins.
consent: permission for one reviewed acquisition plan (consent grant).
acquisition plan: local recognition of a private reference, before any
network access.
Typical flow: submit --processing-profile P -> status -> transcript (without a
profile, submit only retains the bytes); acquisition-plan -> consent grant
before acquiring a remote reference.`,
	GroupID:     groupSources,
	Use:         "media",
	Short:       "Retain and inspect recordings",
	Args:        cobra.NoArgs,
	Annotations: map[string]string{helpOnlyAnnotation: helpOnlyMarker},
	RunE:        func(cmd *cobra.Command, _ []string) error { return cmd.Help() }}

var mediaSubmitCmd = &cobra.Command{
	Example: `  docbank media submit --file ./recording.mp4 --operation-id <uuidv4> --occurrence-ref acme-meeting --revision 1`,
	Use:     "submit",
	Short:   "Retain supplied recording bytes or a private reference",
	Args:    cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		if (mediaFile == "") == (mediaReferenceFile == "") {
			return usageError(errors.New("use exactly one of --file or --reference-file"))
		}
		if err := requireMediaMutationFlags(); err != nil {
			return err
		}
		return oneShot(func(ctx context.Context, c *daemonconn.Connection) error {
			occurrence := mediaOccurrenceFlags(mediaSubmitFilename(mediaFile))
			if mediaReferenceFile != "" {
				reference, err := readPrivateReference(mediaReferenceFile)
				if err != nil {
					return err
				}
				receipt, err := c.SubmitRemoteRecording(ctx, api.MediaReferenceBody{
					OperationID: mediaOperationID, ReferenceURL: reference, Acquire: mediaAcquire,
					Occurrence: occurrence, Processing: mediaProcessingFlags()})
				if err != nil {
					return err
				}
				return writeCLIJSON(cmd.OutOrStdout(), receipt)
			}
			file, metadata, err := openMediaUpload(mediaFile)
			if err != nil {
				return err
			}
			defer func() { _ = file.Close() }()
			metadata.OperationID, metadata.Occurrence, metadata.Processing = mediaOperationID, occurrence, mediaProcessingFlags()
			receipt, err := c.SubmitSuppliedMedia(ctx, metadata, file)
			if err != nil {
				return err
			}
			return writeCLIJSON(cmd.OutOrStdout(), receipt)
		})(cmd, args)
	}}

var mediaListCmd = &cobra.Command{
	Example: `  docbank media list`,
	Use:     listCommand,
	Short:   "List caller-visible recording sources",
	Args:    cobra.NoArgs,
	RunE: oneShot(func(ctx context.Context, c daemonCall) error {
		page, err := c.MediaSources(ctx, mediaCursor, mediaLimit)
		if err != nil {
			return err
		}
		return writeCLIJSON(c.cmd.OutOrStdout(), page)
	})}

var mediaStatusCmd = &cobra.Command{
	Example: `  docbank media status <source-id>`,
	Use:     "status <source-id>",
	Short:   "Show current recording status",
	Args:    cobra.ExactArgs(1),
	RunE: oneShot(func(ctx context.Context, c daemonCall) error {
		receipt, err := c.MediaStatus(ctx, c.args[0])
		if err != nil {
			return err
		}
		return writeCLIJSON(c.cmd.OutOrStdout(), receipt)
	})}

var mediaOperationCmd = &cobra.Command{
	Example: `  docbank media operation <operation-id>`,
	Use:     "operation <operation-id>",
	Short:   "Show a saved recording-link receipt",
	Args:    cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		operationID, err := uuid.Parse(args[0])
		if err != nil {
			return usageError(fmt.Errorf("operation ID must be a UUID: %w", err))
		}
		return oneShot(func(ctx context.Context, c *daemonconn.Connection) error {
			receipt, err := c.MediaOperationReceipt(ctx, operationID)
			if err != nil {
				return err
			}
			return writeCLIJSON(cmd.OutOrStdout(), receipt)
		})(cmd, args)
	}}

var mediaTranscriptCmd = &cobra.Command{
	Example: `  docbank media transcript <source-id> --source-version-id <source-version-id> --content-version-id <version-uuid>`,
	Use:     "transcript <source-id>",
	Short:   "Read one exact retained transcript",
	Args:    cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if mediaSourceVersionID == "" || mediaContentVersionID == "" {
			return usageError(errors.New("--source-version-id and --content-version-id are required"))
		}
		return oneShot(func(ctx context.Context, c *daemonconn.Connection) error {
			transcript, err := c.MediaTranscript(ctx, args[0], mediaSourceVersionID, mediaContentVersionID)
			if err != nil {
				return err
			}
			return writeCLIJSON(cmd.OutOrStdout(), transcript)
		})(cmd, args)
	}}

var mediaRetryCmd = &cobra.Command{
	Example: `  docbank media retry <source-id> --operation-id <uuidv4> --processing-profile <profile>`,
	Use:     "retry <source-id>",
	Short:   "Retry explicitly authorized transcript processing",
	Args:    cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if mediaOperationID == "" || mediaProfile == "" {
			return usageError(errors.New("--operation-id and --processing-profile are required"))
		}
		return oneShot(func(ctx context.Context, c *daemonconn.Connection) error {
			receipt, err := c.RetryMedia(ctx, args[0], api.MediaRetryBody{OperationID: mediaOperationID,
				Processing: &api.MediaProcessingBody{Profile: mediaProfile, SuppliedInputID: mediaInputID}})
			if err != nil {
				return err
			}
			return writeCLIJSON(cmd.OutOrStdout(), receipt)
		})(cmd, args)
	}}

var mediaImportCmd = &cobra.Command{
	Example: `  docbank media import-artifact <source-id> --file ./captions.vtt --kind caption --occurrence-id <occurrence-id> --operation-id <uuidv4>`,
	Use:     "import-artifact <source-id>",
	Short:   "Retain a bounded original input artifact",
	Args:    cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if mediaOperationID == "" || mediaFile == "" || mediaOccurrenceID == "" || mediaArtifactKind == "" {
			return usageError(errors.New("--operation-id, --occurrence-id, --kind, and --file are required"))
		}
		file, supplied, err := openMediaUpload(mediaFile)
		if err != nil {
			return err
		}
		defer func() { _ = file.Close() }()
		return oneShot(func(ctx context.Context, c *daemonconn.Connection) error {
			receipt, err := c.ImportMediaArtifact(ctx, args[0], api.MediaArtifactMetadata{
				OperationID: mediaOperationID, OccurrenceID: mediaOccurrenceID, Kind: mediaArtifactKind,
				Origin: mediaOrigin, Provider: mediaProvider, Language: mediaLanguage,
				Filename: supplied.Filename, MediaType: supplied.MediaType, SHA256: supplied.SHA256,
				ByteLength: supplied.ByteLength}, file)
			if err != nil {
				return err
			}
			return writeCLIJSON(cmd.OutOrStdout(), receipt)
		})(cmd, args)
	}}

var mediaOccurrencesCmd = &cobra.Command{
	Long: `Occurrences bind a caller reference/revision to one recording source.
list returns occurrence IDs; declare adds a revision; revoke withdraws one.
Output: JSON.`,
	Use:         "occurrences",
	Short:       "Inspect or revoke recording occurrences",
	Args:        cobra.NoArgs,
	Annotations: map[string]string{helpOnlyAnnotation: helpOnlyMarker},
	RunE:        func(cmd *cobra.Command, _ []string) error { return cmd.Help() }}

var mediaOccurrencesListCmd = &cobra.Command{
	Example: `  docbank media occurrences list --source-id <source-id>`,
	Use:     listCommand,
	Short:   "List caller-visible occurrences",
	Args:    cobra.NoArgs,
	RunE: oneShot(func(ctx context.Context, c daemonCall) error {
		page, err := c.MediaOccurrences(ctx, daemonconn.MediaOccurrenceOptions{
			Cursor: mediaCursor, Limit: mediaLimit, SourceID: mediaSourceID})
		if err != nil {
			return err
		}
		return writeCLIJSON(c.cmd.OutOrStdout(), page)
	})}

var mediaOccurrencesDeclareCmd = &cobra.Command{
	Example: `  docbank media occurrences declare <source-id> --operation-id <uuidv4> --occurrence-ref acme-meeting --revision 2`,
	Use:     "declare <source-id>",
	Short:   "Declare an immutable occurrence revision",
	Args:    cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireMediaMutationFlags(); err != nil {
			return err
		}
		return oneShot(func(ctx context.Context, c *daemonconn.Connection) error {
			receipt, err := c.DeclareMediaOccurrence(ctx, api.MediaOccurrenceMutationBody{
				OperationID: mediaOperationID, SourceID: args[0], Occurrence: mediaOccurrenceFlags("")})
			if err != nil {
				return err
			}
			return writeCLIJSON(cmd.OutOrStdout(), receipt)
		})(cmd, args)
	}}

var mediaOccurrencesRevokeCmd = &cobra.Command{
	Example: `  docbank media occurrences revoke <occurrence-id> --operation-id <uuidv4> --revision 2`,
	Use:     "revoke <occurrence-id>",
	Short:   "Revoke one occurrence revision",
	Args:    cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if mediaOperationID == "" || mediaOccurrenceRevision == "" {
			return usageError(errors.New("--operation-id and --revision are required"))
		}
		return oneShot(func(ctx context.Context, c *daemonconn.Connection) error {
			receipt, err := c.RevokeMediaOccurrence(ctx, args[0], api.MediaOccurrenceRevokeBody{
				OperationID: mediaOperationID, Revision: mediaOccurrenceRevision})
			if err != nil {
				return err
			}
			return writeCLIJSON(cmd.OutOrStdout(), receipt)
		})(cmd, args)
	}}

var mediaOriginsCmd = &cobra.Command{
	Example: `  docbank media origins`,
	Use:     "origins",
	Short:   "List registered acquisition origins",
	Args:    cobra.NoArgs,
	RunE: oneShot(func(ctx context.Context, c daemonCall) error {
		page, err := c.MediaOrigins(ctx)
		if err != nil {
			return err
		}
		return writeCLIJSON(c.cmd.OutOrStdout(), page)
	})}

var mediaAcquisitionPlanCmd = &cobra.Command{
	Example: `  docbank media acquisition-plan --reference-file ./reference.txt > plan.json`,
	Use:     "acquisition-plan",
	Short:   "Recognize a private reference without egress",
	Args:    cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		if mediaReferenceFile == "" {
			return usageError(errors.New("--reference-file is required"))
		}
		reference, err := readPrivateReference(mediaReferenceFile)
		if err != nil {
			return err
		}
		return oneShot(func(ctx context.Context, c *daemonconn.Connection) error {
			plan, err := c.PlanMediaAcquisition(ctx, api.MediaReferenceBody{ReferenceURL: reference})
			if err != nil {
				return err
			}
			return writeCLIJSON(cmd.OutOrStdout(), plan)
		})(cmd, args)
	}}

var mediaConsentCmd = &cobra.Command{
	Long: `Grant or revoke consent for a registered acquisition origin. Review the JSON
from acquisition-plan before grant --plan-file. revoke uses the origin ID
from that plan or origins. Output: JSON.`,
	Use:         "consent",
	Short:       "Grant or revoke acquisition consent",
	Args:        cobra.NoArgs,
	Annotations: map[string]string{helpOnlyAnnotation: helpOnlyMarker},
	RunE:        func(cmd *cobra.Command, _ []string) error { return cmd.Help() }}

var mediaConsentGrantCmd = &cobra.Command{
	Example: `  docbank media consent grant --plan-file ./plan.json --operation-id <uuidv4>`,
	Use:     "grant",
	Short:   "Grant one exact acquisition plan",
	Args:    cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		if mediaOperationID == "" || mediaPlanFile == "" {
			return usageError(errors.New("--operation-id and --plan-file are required"))
		}
		data, err := os.ReadFile(mediaPlanFile)
		if err != nil {
			return err
		}
		var plan api.MediaAcquisitionPlan
		if err := json.Unmarshal(data, &plan, json.RejectUnknownMembers(true)); err != nil || plan.PlanToken == "" {
			return usageError(errors.New("plan file is not a media acquisition plan"))
		}
		return oneShot(func(ctx context.Context, c *daemonconn.Connection) error {
			receipt, err := c.GrantMediaAcquisition(ctx, api.MediaAcquisitionGrantBody{
				OperationID: mediaOperationID, PlanToken: plan.PlanToken})
			if err != nil {
				return err
			}
			return writeCLIJSON(cmd.OutOrStdout(), receipt)
		})(cmd, args)
	}}

var mediaConsentRevokeCmd = &cobra.Command{
	Example: `  docbank media consent revoke --origin <origin-id> --operation-id <uuidv4>`,
	Use:     "revoke",
	Short:   "Revoke acquisition consent for one origin",
	Args:    cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		if mediaOperationID == "" || mediaOrigin == "" {
			return usageError(errors.New("--operation-id and --origin are required"))
		}
		return oneShot(func(ctx context.Context, c *daemonconn.Connection) error {
			receipt, err := c.RevokeMediaAcquisition(ctx, api.MediaAcquisitionRevokeBody{
				OperationID: mediaOperationID, OriginID: mediaOrigin})
			if err != nil {
				return err
			}
			return writeCLIJSON(cmd.OutOrStdout(), receipt)
		})(cmd, args)
	}}

func init() {
	mediaSubmitCmd.Flags().StringVar(&mediaFile, "file", "", "recording file path")
	mediaSubmitCmd.Flags().StringVar(&mediaReferenceFile, "reference-file", "", "private reference file path, or - for stdin")
	mediaSubmitCmd.Flags().BoolVar(&mediaAcquire, "acquire", false, "request separately consented acquisition")
	for _, command := range []*cobra.Command{mediaSubmitCmd, mediaOccurrencesDeclareCmd} {
		command.Flags().StringVar(&mediaOccurrenceRef, "occurrence-ref", "", "caller occurrence reference")
		command.Flags().StringVar(&mediaOccurrenceRevision, "revision", "", "caller occurrence revision")
		command.Flags().StringVar(&mediaPersonRef, "person-ref", "", "optional person reference")
		command.Flags().StringVar(&mediaSpeakerLabel, "speaker-label", "", "optional speaker label")
	}
	for _, command := range []*cobra.Command{mediaSubmitCmd, mediaRetryCmd} {
		command.Flags().StringVar(&mediaProfile, "processing-profile", "", "explicit processing profile")
		command.Flags().StringVar(&mediaInputID, "supplied-input-id", "", "exact supplied input identity")
	}
	for _, command := range []*cobra.Command{mediaSubmitCmd, mediaRetryCmd, mediaImportCmd,
		mediaOccurrencesDeclareCmd, mediaOccurrencesRevokeCmd, mediaConsentGrantCmd, mediaConsentRevokeCmd} {
		command.Flags().StringVar(&mediaOperationID, "operation-id", "", "idempotent UUIDv4 operation identity")
	}
	mediaListCmd.Flags().StringVar(&mediaCursor, "cursor", "", "opaque page cursor")
	mediaListCmd.Flags().IntVar(&mediaLimit, "limit", 100, "page size")
	mediaTranscriptCmd.Flags().StringVar(&mediaSourceVersionID, "source-version-id", "", "exact source version identity")
	mediaTranscriptCmd.Flags().StringVar(&mediaContentVersionID, "content-version-id", "", "expected content version identity")
	mediaImportCmd.Flags().StringVar(&mediaFile, "file", "", "artifact file path")
	mediaImportCmd.Flags().StringVar(&mediaOccurrenceID, "occurrence-id", "", "bound occurrence identity")
	mediaImportCmd.Flags().StringVar(&mediaArtifactKind, "kind", "", "media, caption, or transcript")
	mediaImportCmd.Flags().StringVar(&mediaOrigin, "origin", "supplied", "artifact origin")
	mediaImportCmd.Flags().StringVar(&mediaProvider, "provider", "", "artifact provider")
	mediaImportCmd.Flags().StringVar(&mediaLanguage, "language", "", "source-supported language")
	mediaOccurrencesListCmd.Flags().StringVar(&mediaCursor, "cursor", "", "opaque page cursor")
	mediaOccurrencesListCmd.Flags().IntVar(&mediaLimit, "limit", 100, "page size")
	mediaOccurrencesListCmd.Flags().StringVar(&mediaSourceID, "source-id", "", "source filter")
	mediaOccurrencesRevokeCmd.Flags().StringVar(&mediaOccurrenceRevision, "revision", "", "expected caller revision")
	mediaAcquisitionPlanCmd.Flags().StringVar(&mediaReferenceFile, "reference-file", "", "private reference file path, or - for stdin")
	mediaConsentGrantCmd.Flags().StringVar(&mediaPlanFile, "plan-file", "", "JSON acquisition plan file")
	mediaConsentRevokeCmd.Flags().StringVar(&mediaOrigin, "origin", "", "registered origin ID")
	mediaOccurrencesCmd.AddCommand(mediaOccurrencesListCmd, mediaOccurrencesDeclareCmd, mediaOccurrencesRevokeCmd)
	mediaConsentCmd.AddCommand(mediaConsentGrantCmd, mediaConsentRevokeCmd)
	mediaCmd.AddCommand(mediaSubmitCmd, mediaListCmd, mediaStatusCmd, mediaOperationCmd, mediaTranscriptCmd, mediaRetryCmd, mediaImportCmd,
		mediaOccurrencesCmd, mediaOriginsCmd, mediaAcquisitionPlanCmd, mediaConsentCmd)
	rootCmd.AddCommand(mediaCmd)
}

func mediaSubmitFilename(file string) string {
	if file == "" {
		return ""
	}
	return filepath.Base(file)
}

func requireMediaMutationFlags() error {
	if mediaOperationID == "" || mediaOccurrenceRef == "" || mediaOccurrenceRevision == "" {
		return usageError(errors.New("--operation-id, --occurrence-ref, and --revision are required"))
	}
	return nil
}

func mediaOccurrenceFlags(filename string) api.MediaOccurrenceBody {
	return api.MediaOccurrenceBody{Ref: mediaOccurrenceRef, Revision: mediaOccurrenceRevision,
		Filename: filename, PersonRef: mediaPersonRef, SpeakerLabel: mediaSpeakerLabel}
}

func mediaProcessingFlags() *api.MediaProcessingBody {
	if mediaProfile == "" {
		return nil
	}
	return &api.MediaProcessingBody{Profile: mediaProfile, SuppliedInputID: mediaInputID}
}

var mediaUploadTypes = map[string]string{
	".m4a": "audio/mp4", ".mp3": "audio/mpeg", ".mp4": "video/mp4", ".srt": "application/x-subrip",
	".txt": "text/plain; charset=utf-8", ".wav": "audio/wav",
}

func openMediaUpload(path string) (*os.File, api.MediaSuppliedMetadata, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, api.MediaSuppliedMetadata{}, err
	}
	hash := sha256.New()
	size, err := io.Copy(hash, file)
	if err != nil {
		_ = file.Close()
		return nil, api.MediaSuppliedMetadata{}, err
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		_ = file.Close()
		return nil, api.MediaSuppliedMetadata{}, err
	}
	mediaType := mediaUploadTypes[strings.ToLower(filepath.Ext(path))]
	if mediaType == "" {
		mediaType = mime.TypeByExtension(strings.ToLower(filepath.Ext(path)))
	}
	if mediaType == "" {
		mediaType = "application/octet-stream"
	}
	return file, api.MediaSuppliedMetadata{Filename: filepath.Base(path), MediaType: mediaType,
		SHA256: hex.EncodeToString(hash.Sum(nil)), ByteLength: size}, nil
}

func readPrivateReference(path string) (string, error) {
	var reader io.Reader
	if path == "-" {
		reader = os.Stdin
	} else {
		file, err := os.Open(path)
		if err != nil {
			return "", err
		}
		defer func() { _ = file.Close() }()
		reader = file
	}
	data, err := io.ReadAll(io.LimitReader(reader, 8193))
	if err != nil || len(data) > 8192 {
		return "", errors.New("reading private media reference: bounded reference required")
	}
	value := strings.TrimSpace(string(data))
	if value == "" {
		return "", errors.New("private media reference is empty")
	}
	return value, nil
}
