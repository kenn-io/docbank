package main

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"strconv"

	"github.com/spf13/cobra"

	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/daemonconn"
)

var auditCmd = &cobra.Command{
	Example: `  docbank audit status /cases/acme --json
  docbank audit enable /cases/acme`,
	Long: `Enable permanent, irreversible retention for a folder. enable previews the
scope; enable --run --token T --acknowledge-permanent-retention commits it.
Exit 4 means the preview went stale: review a new preview before retrying.
status reports protection; history shows retained events;
verify checks authority.`,
	GroupID: groupOperations,
	Use:     "audit",
	Short:   "Protect permanent document history and inspect its evidence",
}

var (
	auditEnableNodeID      int64
	auditEnableAgentLabel  string
	auditEnableRun         bool
	auditEnableToken       string
	auditEnableAcknowledge bool
	auditEnableJSON        bool
)

var auditEnableCmd = &cobra.Command{
	Example: `  docbank audit enable /cases/acme
  docbank audit enable --run --token <preview-token> --acknowledge-permanent-retention`,
	Use:   "enable [<path-or-id>]",
	Short: "Preview permanent retention, then explicitly enable the reviewed scope",
	Args:  cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		nodeIDSet := cmd.Flags().Changed("node-id")
		if auditEnableRun {
			if len(args) != 0 || nodeIDSet || auditEnableAgentLabel != "" {
				return usageError(errors.New(
					"audit enable --run uses only the reviewed preview token"))
			}
			if auditEnableToken == "" {
				return usageError(errors.New(
					"audit enable --run requires --token from a fresh preview"))
			}
			if !auditEnableAcknowledge {
				return usageError(errors.New(
					"audit enable --run requires --acknowledge-permanent-retention",
				))
			}
			c, err := daemonconn.Ensure(cmd.Context())
			if err != nil {
				return err
			}
			status, err := c.EnableAudit(cmd.Context(), auditEnableToken, true)
			if err != nil {
				return err
			}
			if auditEnableJSON {
				return writeAuditJSON(cmd.OutOrStdout(), status)
			}
			return writeAuditEnabled(cmd.OutOrStdout(), status)
		}
		if auditEnableToken != "" || auditEnableAcknowledge {
			return usageError(errors.New(
				"--token and --acknowledge-permanent-retention require --run"))
		}
		if (len(args) == 1) == nodeIDSet {
			return usageError(errors.New(
				"audit enable preview requires exactly one path or --node-id"))
		}
		if nodeIDSet && auditEnableNodeID < 1 {
			return usageError(errors.New("audit enable --node-id must be positive"))
		}
		opts := daemonconn.AuditPreviewOptions{
			NodeID: auditEnableNodeID, AgentLabel: auditEnableAgentLabel,
		}
		if len(args) == 1 {
			selector, err := parseNodeSelector(args[0])
			if err != nil {
				return err
			}
			if selector.isID() {
				opts.NodeID = selector.id
			} else {
				opts.Path = selector.path
			}
		}
		c, err := daemonconn.Ensure(cmd.Context())
		if err != nil {
			return err
		}
		preview, err := c.PreviewAudit(cmd.Context(), opts)
		if err != nil {
			return err
		}
		if auditEnableJSON {
			return writeAuditJSON(cmd.OutOrStdout(), preview)
		}
		return writeAuditPreview(cmd.OutOrStdout(), preview)
	},
}

var (
	auditStatusNodeID int64
	auditStatusJSON   bool
)

var auditStatusCmd = &cobra.Command{
	Example: `  docbank audit status /cases/acme --json`,
	Use:     "status [<path-or-id>]",
	Short:   "Inspect vault audit authority and optional node protection",
	Args:    cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		nodeIDSet := cmd.Flags().Changed("node-id")
		if len(args) == 1 && nodeIDSet {
			return usageError(errors.New(
				"audit status accepts either a path or --node-id, not both"))
		}
		if nodeIDSet && auditStatusNodeID < 1 {
			return usageError(errors.New("audit status --node-id must be positive"))
		}
		path := ""
		nodeID := auditStatusNodeID
		if len(args) == 1 {
			selector, err := parseNodeSelector(args[0])
			if err != nil {
				return err
			}
			if selector.isID() {
				nodeID = selector.id
			} else {
				path = selector.path
			}
		}
		c, err := daemonconn.Ensure(cmd.Context())
		if err != nil {
			return err
		}
		status, err := c.AuditStatus(cmd.Context(), path, nodeID)
		if err != nil {
			return err
		}
		if auditStatusJSON {
			return writeAuditJSON(cmd.OutOrStdout(), status)
		}
		return writeAuditStatus(cmd.OutOrStdout(), status)
	},
}

func writeAuditPreview(w io.Writer, preview api.AuditEnrollmentPreview) error {
	if _, err := fmt.Fprintln(w, "Audit enrollment preview — no changes made"); err != nil {
		return fmt.Errorf("writing audit preview: %w", err)
	}
	lines := []string{
		fmt.Sprintf("Target: %s (%s)", auditDisplayPath(preview.TargetPath),
			formatNodeSelector(preview.TargetNodeID)),
		"Permanent scope: " + preview.ScopeID,
		fmt.Sprintf("Protected tree: %d node(s) — %d directories, %d file(s)",
			preview.MemberCount, preview.DirectoryCount, preview.FileCount),
		fmt.Sprintf("Retained versions: %d version(s), %d logical byte(s), %d unique blob(s), %d unique byte(s)",
			preview.VersionCount, preview.LogicalVersionBytes,
			preview.UniqueBlobs, preview.UniqueBlobBytes),
		fmt.Sprintf("Projected audit JSONL growth: %d byte(s)", preview.AuthorityJSONBytes),
		"Baseline digest: " + preview.BaselineDigest,
	}
	if preview.InitialAuthority {
		lines = append(lines,
			fmt.Sprintf("Vault-wide permanent metadata: %d topology node(s), %d attached metadata record(s)",
				preview.VaultTopologyNodes, preview.VaultAttachmentRecords),
		)
	} else {
		lines = append(lines,
			"Existing vault-wide audit authority remains permanently retained; this scope adds no second genesis.",
		)
	}
	if preview.UnresolvedTrashOrigins > 0 {
		lines = append(lines, fmt.Sprintf("Unresolved retained trash origins: %d",
			preview.UnresolvedTrashOrigins))
	}
	lines = append(lines,
		"This commitment permanently retains protected history plus names, topology, tags, assignments, ingests, provenance, photo decisions, captions, creators, and copyrights across the entire vault, including outside the selected scope.",
		"Ordinary commands cannot disable audit or purge that retained authority.",
		"",
		"After this step, documents outside audited folders can't be added, changed, moved, or removed.",
		"Anywhere in the vault, even in audited folders, Photos takes no new pictures, and you can't create or change albums, hide or unhide photos, add or change people or face names, add files to Photos, exclude photos or add excluded ones back, attach or detach photo files, choose which file a photo shows, or make writable copies.",
		"You also can't set document replacement links or effective dates, or run `trash empty --run` or `versions prune --run`.",
		"The Hidden passcode can't be set, changed, removed, or reset. Forget it and Hidden can never be opened again.",
		"Saved searches and Smart sets can't be saved, changed, deleted, or frozen, or be run or exported by API or agents. Existing ones still open in the web app.",
		"Inside audited folders, you can still tag, rate, flag, caption, and rotate photos.",
		"",
		"Preview expires: "+preview.ExpiresAt,
		"To enable exactly this reviewed scope:",
		fmt.Sprintf("  docbank audit enable --run --token %s --acknowledge-permanent-retention",
			preview.PreviewToken),
	)
	for _, line := range lines {
		if _, err := fmt.Fprintln(w, line); err != nil {
			return fmt.Errorf("writing audit preview: %w", err)
		}
	}
	return nil
}

func writeAuditEnabled(w io.Writer, status api.AuditStatus) error {
	if status.EnabledScopeID == "" {
		return errors.New("audit enable receipt does not identify the new scope")
	}
	var scope api.AuditScopeStatus
	for _, candidate := range status.Scopes {
		if candidate.ID == status.EnabledScopeID {
			scope = candidate
			break
		}
	}
	if scope.ID == "" {
		return errors.New("audit enable receipt omits the new scope")
	}
	path := auditDisplayPath(scope.TargetPath)
	if scope.TargetTrashed {
		path = "(target is in trash)"
	}
	_, err := fmt.Fprintf(w,
		"enabled permanent audit scope %s for %s (%s); protecting %d node(s)\n",
		scope.ID, path, formatNodeSelector(scope.TargetNodeID), scope.MemberCount)
	if err != nil {
		return fmt.Errorf("writing audit result: %w", err)
	}
	return nil
}

func writeAuditStatus(w io.Writer, status api.AuditStatus) error {
	if !status.Enabled {
		if _, err := fmt.Fprintln(w, "audit is not enabled for this vault"); err != nil {
			return fmt.Errorf("writing audit status: %w", err)
		}
	} else {
		if _, err := fmt.Fprintf(w,
			"audit enabled; lineage %s, operation %d, allocation entry %d\n",
			status.LineageID, status.OperationSequenceHighWater,
			status.AllocationEntryCount); err != nil {
			return fmt.Errorf("writing audit status: %w", err)
		}
		if _, err := fmt.Fprintf(w, "allocation head: %s\n", status.AllocationHead); err != nil {
			return fmt.Errorf("writing audit status: %w", err)
		}
		for _, scope := range status.Scopes {
			path := auditDisplayPath(scope.TargetPath)
			if scope.TargetTrashed {
				path = "(target is in trash)"
			}
			if _, err := fmt.Fprintf(w,
				"scope %s: %s (%s), %d member(s), chain entry %d\n"+
					"  baseline: %s\n  chain head: %s\n",
				scope.ID, path, formatNodeSelector(scope.TargetNodeID),
				scope.MemberCount, scope.EntryCount,
				scope.BaselineDigest, scope.ChainHead); err != nil {
				return fmt.Errorf("writing audit status: %w", err)
			}
		}
	}
	if status.Membership != nil {
		member := status.Membership
		coordinate := auditDisplayPath(member.Path)
		if member.Trashed {
			coordinate = formatNodeSelector(member.NodeID) + " in trash"
		}
		if member.Protected {
			_, err := fmt.Fprintf(w, "%s is permanently protected by %d scope(s): %v\n",
				coordinate, len(member.ScopeIDs), member.ScopeIDs)
			if err != nil {
				return fmt.Errorf("writing audit membership: %w", err)
			}
		} else if _, err := fmt.Fprintf(w, "%s is not in an audit scope\n", coordinate); err != nil {
			return fmt.Errorf("writing audit membership: %w", err)
		}
	}
	return nil
}

func auditDisplayPath(path string) string {
	return strconv.QuoteToASCII(path)
}

func writeAuditJSON(w io.Writer, value any) error {
	encoder := jsontext.NewEncoder(w, jsontext.WithIndent("  "))
	if err := json.MarshalEncode(encoder, value); err != nil {
		return fmt.Errorf("writing audit JSON: %w", err)
	}
	return nil
}

func init() {
	auditEnableCmd.Flags().Int64Var(&auditEnableNodeID, "node-id", 0,
		"stable live directory ID (alternative to path)")
	auditEnableCmd.Flags().StringVar(&auditEnableAgentLabel, "agent-label", "",
		"optional actor label retained in the enrollment event")
	auditEnableCmd.Flags().BoolVar(&auditEnableRun, "run", false,
		"permanently enable the reviewed preview; requires --token")
	auditEnableCmd.Flags().StringVar(&auditEnableToken, "token", "",
		"one-use token printed by the preview run")
	auditEnableCmd.Flags().BoolVar(&auditEnableAcknowledge,
		"acknowledge-permanent-retention", false,
		"confirm permanent protected history and vault-wide metadata, including names, topology, tags, assignments, ingests, provenance, photo decisions, captions, creators, and copyrights outside the selected scope")
	auditEnableCmd.Flags().BoolVar(&auditEnableJSON, "json", false, "print JSON to stdout")
	auditStatusCmd.Flags().Int64Var(&auditStatusNodeID, "node-id", 0,
		"inspect one stable node ID (alternative to path)")
	auditStatusCmd.Flags().BoolVar(&auditStatusJSON, "json", false, "print JSON to stdout")
	auditCmd.AddCommand(auditEnableCmd, auditStatusCmd)
	rootCmd.AddCommand(auditCmd)
}
