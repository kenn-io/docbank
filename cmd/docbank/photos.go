package main

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/daemonconn"
)

var (
	photoKind                   string
	photoRole                   string
	photoRevision               int64
	photoExcluded               bool
	photoSidecarOf              string
	photoClearDependentSidecars bool
)

var photosCmd = &cobra.Command{
	Example: `  docbank photos assets inspect id:12`,
	Long: `Assets group camera files (RAW, JPEG, sidecar). import groups a local folder;
albums organize assets. <asset-id> comes from
photos assets inspect <path-or-id>.
Output: JSON asset and album receipts; import prints a job ID
(or JSON with --json).`,
	GroupID:     groupSources,
	Use:         "photos",
	Short:       "Manage photo assets",
	Args:        cobra.NoArgs,
	Annotations: map[string]string{helpOnlyAnnotation: helpOnlyMarker},
	RunE:        func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
}

var photoAssetsCmd = &cobra.Command{
	Long: `create or promote groups a file into an asset; inspect gives its asset ID and
member file IDs for attach, detach, exclude and display. Output: JSON.`,
	Use:         "assets",
	Short:       "Inspect and mutate photo assets",
	Args:        cobra.NoArgs,
	Annotations: map[string]string{helpOnlyAnnotation: helpOnlyMarker},
	RunE:        func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
}

var photoCreateCmd = &cobra.Command{
	Example: `  docbank photos assets create id:12`,
	Use:     "create <path-or-id>",
	Short:   "Create an asset for one file",
	Args:    cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		c, node, err := photoNode(cmd, args[0])
		if err != nil {
			return err
		}
		asset, err := withPhotoHidden(cmd, c, func(cookie string) (api.PhotoAsset, error) {
			return c.CreatePhotoAsset(cmd.Context(), node.ID, photoRole, photoKind, cookie)
		})
		if err != nil {
			return err
		}
		return writeCLIJSON(cmd.OutOrStdout(), asset)
	},
}

var photoInspectCmd = &cobra.Command{
	Example: `  docbank photos assets inspect id:12`,
	Use:     "inspect <asset-id|path-or-id>",
	Short:   "Inspect one asset by its ID or by a member file",
	Args:    cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		var (
			c     *daemonconn.Connection
			asset api.PhotoAsset
			err   error
		)
		if strings.HasPrefix(args[0], nodeIDSelectorPrefix) || strings.HasPrefix(args[0], "/") {
			var selector nodeSelector
			if selector, err = parseNodeSelector(args[0]); err != nil {
				return err
			}
			if c, err = daemonconn.Ensure(cmd.Context()); err != nil {
				return err
			}
			// Read-only: a stable ID may still name a trashed member file.
			var node api.Node
			if node, err = selector.resolveIncludingTrash(cmd.Context(), c); err == nil {
				asset, err = withPhotoHidden(cmd, c, func(cookie string) (api.PhotoAsset, error) {
					return c.PhotoAssetForNode(cmd.Context(), node.ID, cookie)
				})
			}
		} else if c, err = daemonconn.Ensure(cmd.Context()); err == nil {
			asset, err = withPhotoHidden(cmd, c, func(cookie string) (api.PhotoAsset, error) { return c.PhotoAsset(cmd.Context(), args[0], cookie) })
		}
		if err != nil {
			return err
		}
		return writeCLIJSON(cmd.OutOrStdout(), asset)
	},
}

var photoAttachCmd = &cobra.Command{
	Example: `  docbank photos assets attach <asset-id> id:12`,
	Use:     "attach <asset-id> <path-or-id>",
	Short:   "Attach one file to an asset",
	Args:    cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := checkPhotoRevisionFlag(cmd); err != nil {
			return err
		}
		c, node, err := photoNode(cmd, args[1])
		if err != nil {
			return err
		}
		var sidecarOf *string
		if photoSidecarOf != "" {
			sidecarOf = &photoSidecarOf
		}
		asset, err := withPhotoHidden(cmd, c, func(cookie string) (api.PhotoAsset, error) {
			return withPhotoRevision(cmd, photoAssetRevision(cmd, c, args[0], cookie), func(revision *int64) (api.PhotoAsset, error) {
				return c.AttachPhotoFile(cmd.Context(), args[0], *revision, node.ID, photoRole, sidecarOf, cookie)
			})
		})
		if err != nil {
			return err
		}
		return writeCLIJSON(cmd.OutOrStdout(), asset)
	},
}

var photoDetachCmd = &cobra.Command{
	Example: `  docbank photos assets detach <asset-id> <file-id>`,
	Use:     "detach <asset-id> <file-id>",
	Short:   "Detach one file from an asset",
	Args:    cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := checkPhotoRevisionFlag(cmd); err != nil {
			return err
		}
		c, err := daemonconn.Ensure(cmd.Context())
		if err != nil {
			return err
		}
		asset, err := withPhotoHidden(cmd, c, func(cookie string) (api.PhotoAsset, error) {
			return withPhotoRevision(cmd, photoAssetRevision(cmd, c, args[0], cookie), func(revision *int64) (api.PhotoAsset, error) {
				return c.DetachPhotoFile(cmd.Context(), args[0], *revision, args[1], photoClearDependentSidecars, cookie)
			})
		})
		if err != nil {
			return err
		}
		return writeCLIJSON(cmd.OutOrStdout(), asset)
	},
}

var photoTrashCmd = &cobra.Command{
	Example: `  docbank photos assets trash <asset-id>
  docbank trash list`,
	Use:   "trash <asset-id>",
	Short: "Move every asset member to recoverable trash",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := checkPhotoRevisionFlag(cmd); err != nil {
			return err
		}
		c, err := daemonconn.Ensure(cmd.Context())
		if err != nil {
			return err
		}
		asset, err := withPhotoHidden(cmd, c, func(cookie string) (api.PhotoAsset, error) {
			return withPhotoRevision(cmd, photoAssetRevision(cmd, c, args[0], cookie), func(revision *int64) (api.PhotoAsset, error) {
				return c.TrashPhotoAsset(cmd.Context(), args[0], *revision, cookie)
			})
		})
		if err != nil {
			return err
		}
		return writeCLIJSON(cmd.OutOrStdout(), asset)
	},
}

var photoExcludeCmd = &cobra.Command{
	Example: `  docbank photos assets exclude <asset-id>`,
	Use:     "exclude <asset-id>",
	Short:   "Exclude or include an asset",
	Args:    cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := checkPhotoRevisionFlag(cmd); err != nil {
			return err
		}
		c, err := daemonconn.Ensure(cmd.Context())
		if err != nil {
			return err
		}
		asset, err := withPhotoHidden(cmd, c, func(cookie string) (api.PhotoAsset, error) {
			return withPhotoRevision(cmd, photoAssetRevision(cmd, c, args[0], cookie), func(revision *int64) (api.PhotoAsset, error) {
				return c.ExcludePhotoAsset(cmd.Context(), args[0], *revision, photoExcluded, cookie)
			})
		})
		if err != nil {
			return err
		}
		return writeCLIJSON(cmd.OutOrStdout(), asset)
	},
}

var photoPromoteCmd = &cobra.Command{
	Example: `  docbank photos assets promote id:12`,
	Use:     "promote <path-or-id>",
	Short:   "Promote one file into an asset",
	Args:    cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := checkPhotoRevisionFlag(cmd); err != nil {
			return err
		}
		c, node, err := photoNode(cmd, args[0])
		if err != nil {
			return err
		}
		asset, err := withPhotoHidden(cmd, c, func(cookie string) (api.PhotoAsset, error) {
			current := func() (*int64, error) {
				asset, err := c.PhotoAssetForNode(cmd.Context(), node.ID, cookie)
				if errors.Is(err, corestore.ErrNotFound) {
					return nil, nil //nolint:nilnil // an unowned node has no asset yet, so promotion sends no revision
				}
				if err != nil {
					return nil, err
				}
				return &asset.Revision, nil
			}
			return withPhotoRevision(cmd, current, func(revision *int64) (api.PhotoAsset, error) {
				return c.PromotePhotoNode(cmd.Context(), node.ID, revision, photoRole, photoKind, cookie)
			})
		})
		if err != nil {
			return err
		}
		return writeCLIJSON(cmd.OutOrStdout(), asset)
	},
}

var photoDisplayCmd = &cobra.Command{
	Example: `  docbank photos assets display <asset-id> <file-id>`,
	Use:     "display <asset-id> [file-id]",
	Short:   "Set or reset an asset display override",
	Args:    cobra.RangeArgs(1, 2),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := checkPhotoRevisionFlag(cmd); err != nil {
			return err
		}
		c, err := daemonconn.Ensure(cmd.Context())
		if err != nil {
			return err
		}
		var fileID *string
		if len(args) == 2 {
			fileID = &args[1]
		}
		asset, err := withPhotoHidden(cmd, c, func(cookie string) (api.PhotoAsset, error) {
			return withPhotoRevision(cmd, photoAssetRevision(cmd, c, args[0], cookie), func(revision *int64) (api.PhotoAsset, error) {
				return c.SetPhotoDisplay(cmd.Context(), args[0], *revision, fileID, cookie)
			})
		})
		if err != nil {
			return err
		}
		return writeCLIJSON(cmd.OutOrStdout(), asset)
	},
}

var photoSettingsCmd = &cobra.Command{
	Long: `Set raw or image to change the display preference, or set
hidden_unlock_lifetime to a duration such as 15m. Reset hidden_unlock_lifetime
to return to five minutes. Backup schedule overrides live under
"docbank backup schedule". Output: JSON.`,
	Use:         "settings",
	Short:       "Inspect or change photo settings",
	Args:        cobra.NoArgs,
	Annotations: map[string]string{helpOnlyAnnotation: helpOnlyMarker},
	RunE:        func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
}

var photoSettingsShowCmd = &cobra.Command{
	Example: `  docbank photos settings show`,
	Use:     "show",
	Short:   "Show stored photo settings",
	Long:    `An absent Hidden lifetime override uses five minutes.`,
	Args:    cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		c, err := daemonconn.Ensure(cmd.Context())
		if err != nil {
			return err
		}
		settings, err := c.PhotoSettings(cmd.Context())
		if err != nil {
			return err
		}
		return writeCLIJSON(cmd.OutOrStdout(), settings)
	},
}

var photoSettingsSetCmd = &cobra.Command{
	Example: `  docbank photos settings set image`,
	Use:     "set [raw|image|key] [value]",
	Short:   "Set a photo setting",
	Args:    cobra.MaximumNArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := checkPhotoRevisionFlag(cmd); err != nil {
			return err
		}
		if len(args) == 0 {
			if !cmd.Flags().Changed("burst-gap-seconds") {
				return usageError(errors.New("provide a preference or --burst-gap-seconds"))
			}
			return writePhotoSettings(cmd, api.SetPhotoSettingsRequest{})
		}
		if len(args) == 2 {
			if args[0] == "raw" || args[0] == "image" {
				return usageError(fmt.Errorf("unexpected argument %q after preference %q", args[1], args[0]))
			}
			return writePhotoOverride(cmd, args[0], &args[1])
		}
		if args[0] == hiddenUnlockLifetimeKey {
			return usageError(fmt.Errorf("%s requires a value", args[0]))
		}
		if args[0] != "raw" && args[0] != "image" {
			return usageError(errors.New("preference must be raw or image"))
		}
		return writePhotoSettings(cmd, api.SetPhotoSettingsRequest{Preference: &args[0]})
	},
}

var photoSettingsResetCmd = &cobra.Command{
	Example: `  docbank photos settings reset`,
	Use:     "reset [key]",
	Short:   "Reset a photo setting",
	Args:    cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := checkPhotoRevisionFlag(cmd); err != nil {
			return err
		}
		if len(args) == 1 {
			return writePhotoOverride(cmd, args[0], nil)
		}
		return writePhotoSettings(cmd, api.SetPhotoSettingsRequest{ResetPreference: true})
	},
}

func writePhotoSettings(cmd *cobra.Command, request api.SetPhotoSettingsRequest) error {
	if cmd.Flags().Changed("burst-gap-seconds") {
		value, _ := cmd.Flags().GetInt("burst-gap-seconds")
		if value < 1 || value > 30 {
			return usageError(errors.New("burst gap must be 1 to 30 seconds"))
		}
		request.BurstGapSeconds = &value
	}
	c, err := daemonconn.Ensure(cmd.Context())
	if err != nil {
		return err
	}
	current := func() (*int64, error) {
		settings, err := c.PhotoSettings(cmd.Context())
		if err != nil {
			return nil, err
		}
		return &settings.Revision, nil
	}
	settings, err := withPhotoRevision(cmd, current, func(revision *int64) (api.PhotoSettings, error) {
		return c.SetPhotoSettings(cmd.Context(), *revision, request)
	})
	if err != nil {
		return err
	}
	return writeCLIJSON(cmd.OutOrStdout(), settings)
}

func photoNode(cmd *cobra.Command, raw string) (*daemonconn.Connection, api.Node, error) {
	selector, err := parseNodeSelector(raw)
	if err != nil {
		return nil, api.Node{}, err
	}
	c, err := daemonconn.Ensure(cmd.Context())
	if err != nil {
		return nil, api.Node{}, err
	}
	node, err := selector.resolve(cmd.Context(), c)
	if err != nil {
		return nil, api.Node{}, err
	}
	return c, node, nil
}

func checkPhotoRevisionFlag(cmd *cobra.Command) error {
	if cmd.Flags().Changed("revision") && photoRevision < 1 {
		return usageError(errors.New("--revision must be a positive integer"))
	}
	return nil
}

func photoAssetRevision(cmd *cobra.Command, c *daemonconn.Connection, assetID, cookie string) func() (*int64, error) {
	return func() (*int64, error) {
		asset, err := c.PhotoAsset(cmd.Context(), assetID, cookie)
		if err != nil {
			return nil, err
		}
		return &asset.Revision, nil
	}
}

// withPhotoRevision sends an explicit --revision unchanged. Without one it
// reads the current revision and retries once when a concurrent write makes
// that revision stale.
func withPhotoRevision[T any](cmd *cobra.Command, current func() (*int64, error), write func(*int64) (T, error)) (T, error) {
	if cmd.Flags().Changed("revision") {
		return write(&photoRevision)
	}
	for attempt := 0; ; attempt++ {
		revision, err := current()
		if err != nil {
			var zero T
			return zero, err
		}
		result, err := write(revision)
		if attempt == 0 && errors.Is(err, corestore.ErrStaleRevision) {
			continue
		}
		return result, err
	}
}

func init() {
	photoAssetsCmd.AddCommand(photoCreateCmd, photoInspectCmd, photoAttachCmd, photoDetachCmd,
		photoExcludeCmd, photoTrashCmd, photoPromoteCmd, photoDisplayCmd)
	photoSettingsCmd.AddCommand(photoSettingsShowCmd, photoSettingsSetCmd, photoSettingsResetCmd)
	photosCmd.AddCommand(photoAssetsCmd, photoSettingsCmd, photoFacesCommand())
	rootCmd.AddCommand(photosCmd)

	for _, command := range []*cobra.Command{photoCreateCmd, photoPromoteCmd} {
		command.Flags().StringVar(&photoKind, "kind", "", "asset kind: photo or video")
		command.Flags().StringVar(&photoRole, "role", "", "file role: raw, image, video, or sidecar")
	}
	photoSettingsSetCmd.Flags().Int("burst-gap-seconds", 0, "maximum gap between burst frames in seconds (1 to 30; unchanged when omitted)")
	photoAttachCmd.Flags().StringVar(&photoRole, "role", "", "file role: raw, image, video, or sidecar")
	photoAttachCmd.Flags().StringVar(&photoSidecarOf, "sidecar-of-file-id", "", "same-asset RAW file ID for a sidecar")
	photoDetachCmd.Flags().BoolVar(&photoClearDependentSidecars, "clear-dependent-sidecars", false, "detach dependent sidecars with a RAW file")
	photoExcludeCmd.Flags().BoolVar(&photoExcluded, "excluded", true, "exclude the asset")
	for _, command := range []*cobra.Command{photoAttachCmd, photoDetachCmd, photoExcludeCmd, photoTrashCmd, photoDisplayCmd,
		photoSettingsSetCmd, photoSettingsResetCmd} {
		command.Flags().Int64Var(&photoRevision, "revision", 0, "expected asset or settings revision (default: current, retried once)")
	}
	photoPromoteCmd.Flags().Int64Var(&photoRevision, "revision", 0, "expected existing asset revision (default: current, retried once)")
}

const hiddenUnlockLifetimeKey = "hidden_unlock_lifetime"

func writePhotoOverride(cmd *cobra.Command, key string, value *string) error {
	if cmd.Flags().Changed("burst-gap-seconds") {
		return usageError(errors.New("a setting key cannot be combined with --burst-gap-seconds"))
	}
	if key != hiddenUnlockLifetimeKey {
		return usageError(fmt.Errorf("unknown setting %q; the only key is %s, and backup overrides use \"docbank backup schedule\"", key, hiddenUnlockLifetimeKey))
	}
	request := api.SetPhotoSettingsRequest{ResetHiddenUnlockLifetime: value == nil}
	if value != nil {
		seconds, err := wholeSeconds(*value)
		if err != nil {
			return err
		}
		request.HiddenUnlockLifetimeSeconds = &seconds
	}
	return writePhotoSettings(cmd, request)
}

// wholeSeconds parses a Go duration such as 15m or 1h into whole seconds.
func wholeSeconds(value string) (int64, error) {
	d, err := time.ParseDuration(value)
	if err != nil || d%time.Second != 0 {
		return 0, usageError(errors.New("setting requires a whole-second duration such as 15m or 1h"))
	}
	return int64(d / time.Second), nil
}
