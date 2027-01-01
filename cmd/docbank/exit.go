package main

import (
	"cmp"
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"go.kenn.io/kit/backup"
	"go.kenn.io/kit/packstore"

	"go.kenn.io/docbank/internal/backupapp"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/home"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/vaultrecord"
)

const (
	exitSuccess   = 0
	exitGeneral   = 1
	exitUsage     = 2
	exitNotFound  = 3
	exitStale     = 4
	exitBusy      = 5
	exitIntegrity = 6
	exitClaim     = 7
)

const searchQueryHint = `pass words, or filter with --tag, --modified-since or --modified-before; see "docbank search --help"`

func missingBackupRepository(err error) bool {
	return errors.Is(err, daemonconn.ErrBackupRepositoryNotConfigured)
}

// Remove generated transport wrappers by following their error identities.
// Matching suffixes preserves user text (including a path containing the same
// words) and leaves the original error chain available for classification.
func cliErrorMessage(err error) string {
	message := err.Error()
	for cause := err; cause != nil; cause = errors.Unwrap(cause) {
		wrapped := errors.Unwrap(cause)
		if wrapped != nil && cause.Error() == "error executing request: "+wrapped.Error() {
			if before, ok := strings.CutSuffix(message, cause.Error()); ok {
				message = before + wrapped.Error()
			}
		}
	}
	if missingBackupRepository(err) {
		message = strings.Replace(message, "pass repo or set [backup]", "pass --repo <dir> or set [backup]", 1)
	}
	return message
}

type exitError struct {
	code int
	err  error
}

func (e *exitError) Error() string { return e.err.Error() }
func (e *exitError) Unwrap() error { return e.err }

func usageError(err error) error {
	if err == nil {
		return nil
	}
	return &exitError{code: exitUsage, err: err}
}

func integrityError(err error) error {
	if err == nil {
		return nil
	}
	return &exitError{code: exitIntegrity, err: err}
}

func commandExitCode(err error, started bool) int {
	if err == nil {
		return exitSuccess
	}
	if classified, ok := errors.AsType[*exitError](err); ok {
		return classified.code
	}
	if errors.Is(err, daemonconn.ErrIntegrity) {
		return exitIntegrity
	}
	if errors.Is(err, corestore.ErrNotFound) {
		return exitNotFound
	}
	if errors.Is(err, corestore.ErrStaleRevision) ||
		errors.Is(err, corestore.ErrAuditPreviewStale) || errors.Is(err, backupapp.ErrRepositoryClaimChanged) {
		return exitStale
	}
	if errors.Is(err, backupapp.ErrRepositoryClaimRequired) {
		return exitClaim
	}
	if errors.Is(err, home.ErrVaultLocked) || errors.Is(err, backup.ErrRepoLocked) ||
		errors.Is(err, packstore.ErrPackRetirementDeferred) ||
		errors.Is(err, daemonconn.ErrMaintenanceBusy) {
		return exitBusy
	}
	if errors.Is(err, vaultrecord.ErrInvalidName) || errors.Is(err, vaultrecord.ErrInvalidTag) ||
		errors.Is(err, photostore.ErrInvalidPerson) ||
		errors.Is(err, querystore.ErrSearchQueryRequired) ||
		errors.Is(err, corestore.ErrInvalidBatchMove) ||
		errors.Is(err, corestore.ErrInvalidVersionPrune) ||
		errors.Is(err, store.ErrInvalidSupersession) ||
		errors.Is(err, corestore.ErrInvalidAuditCursor) || errors.Is(err, vaultrecord.ErrInvalidPhotoAsset) ||
		errors.Is(err, corestore.ErrPhotoNodeNotEligible) ||
		errors.Is(err, backupapp.ErrRepositoryOwnerConflict) || missingBackupRepository(err) {
		return exitUsage
	}
	switch code, _ := daemonconn.ProblemCode(err); code {
	case "unknown_query_reference":
		return exitNotFound
	case "invalid_query", "invalid_format_query", "validation", "audit_acknowledgment_required", "invalid_kata_evidence":
		return exitUsage
	}
	if !started {
		return exitUsage
	}
	return exitGeneral
}

// hintedError attaches a next step where the CLI understands the failure.
// runProcess prints it after the error, so the error text itself is unchanged.
type hintedError struct {
	err  error
	hint string
}

func (e *hintedError) Error() string { return e.err.Error() }
func (e *hintedError) Unwrap() error { return e.err }

func withHint(err error, hint string) error {
	return &hintedError{err: err, hint: hint}
}

// Hints belong to the CLI process boundary, not the daemon's problem contract.
func commandErrorHint(cmd *cobra.Command, err error, code int, started bool) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, corestore.ErrUnsupportedDevelopmentSchema) {
		return ""
	}
	if hinted, ok := errors.AsType[*hintedError](err); ok {
		return "hint: " + hinted.hint
	}
	if !started && strings.Contains(err.Error(), "\nDid you mean") {
		return ""
	}
	if facts, ok := daemonconn.ExtractProblemFacts(err); ok && facts.ApprovalURL != "" {
		return "hint: approve this computer at " + facts.ApprovalURL + ", then run the command again"
	}
	path := canonicalCommandPath(cmd)
	help := fmt.Sprintf("run %q for flags and examples", path+" --help")
	switch problem, _ := daemonconn.ProblemCode(err); problem {
	case "bates_source_unstampable":
		return ""
	case "kata_request_failed", "kata_timeout":
		// The error says what to do; the daemon answered and is not at fault.
		return ""
	case "unknown_query_reference":
		return "hint: check names with docbank tag list and paths in the document tree"
	case "backup_repository":
		return `hint: check --repo and repository permissions, or set [backup] repo in $DOCBANK_HOME/config.toml; initialize a new repository with "docbank backup init --repo <dir>"`
	case "export_capacity":
		return `hint: run "docbank export list" to see your jobs; use "docbank export release <job-id>" only for an unneeded finished job you own, or wait for cleanup`
	}
	if errors.Is(err, daemonconn.ErrDaemonConfigInvalid) {
		return `hint: fix $DOCBANK_HOME/config.toml or its startup environment overrides, then retry; see "docbank daemon start --help"`
	}
	if errors.Is(err, querystore.ErrSearchQueryRequired) {
		return "hint: " + searchQueryHint
	}
	if errors.Is(err, daemonconn.ErrProcessingUnavailable) {
		return `hint: inspect "docbank processing profiles" and configure an available profile before planning again`
	}
	if (cmd == processingBuildCmd || cmd == searchCmd) &&
		(errors.Is(err, daemonconn.ErrProcessingConsent) || errors.Is(err, daemonconn.ErrProcessingPlanChanged)) {
		return `hint: review a fresh "docbank processing plan <path-or-id> --profile <profile>"; build only with its --plan-fingerprint and --consent`
	}
	if (cmd == mediaSubmitCmd || cmd == mediaRetryCmd) && errors.Is(err, daemonconn.ErrProcessingConsent) {
		return mediaConsentHint(cmd, cmp.Or(mediaProfile, "<profile>"))
	}
	if cmd == processingBuildCmd && code == exitGeneral {
		return `hint: if a job id was returned, inspect "docbank processing status <job-id> --json" before starting more work; otherwise inspect "docbank jobs" for an accepted job before retrying`
	}
	switch code {
	case exitUsage:
		if started {
			return "hint: " + help
		}
		if cmd == nil || cmd == rootCmd {
			return `hint: run "docbank --help"`
		}
		usage := strings.Replace(cmd.UseLine(), cmd.CommandPath(), path, 1)
		if len(usage) <= 120 && !strings.ContainsAny(usage, "\n\r") {
			return "hint: usage: " + usage + "; " + help
		}
		return fmt.Sprintf("hint: run %q", path+" --help")
	case exitBusy:
		// A vault lock can block the daemon itself, so "docbank jobs" would
		// fail the same way; that error already names the likely holder.
		switch {
		case errors.Is(err, backup.ErrRepoLocked):
			return `hint: wait for the backup repository owner; use --force-unlock only when its owner is known to be gone`
		case errors.Is(err, daemonconn.ErrMaintenanceBusy):
			return `hint: wait and retry; "docbank jobs" shows active work`
		default:
			return `hint: wait for the resource owner to finish; inspect "docbank daemon status" before retrying`
		}
	case exitNotFound:
		if path == canonicalCommandPath(rmCmd) || path == canonicalCommandPath(mvCmd) {
			return `hint: list paths with "docbank document tree" or find by name with "docbank search <name>"; trashed nodes: "docbank trash list"`
		}
		if path == canonicalCommandPath(restoreCmd) {
			return `hint: list restorable ids with "docbank trash list"; permanently removed nodes cannot be restored`
		}
		return "hint: check the requested identity; " + help
	case exitStale:
		if errors.Is(err, corestore.ErrAuditPreviewStale) {
			return `hint: review a fresh audit preview before confirming; see "docbank audit --help"`
		}
		return "hint: re-read the affected object and review any fresh preview before retrying with its current revision; " + help
	case exitIntegrity:
		return `hint: run "docbank vault verify" for a full report; do not trust affected bytes or retry writes until resolved`
	case exitClaim:
		return `hint: review the history with "docbank backup claim", then confirm it`
	default:
		return "hint: " + help + `; inspect "docbank daemon status" before deciding whether to retry`
	}
}

// mediaConsentHint names the commands that grant consent and then use it. Media
// receipts carry no document ID, so it says how to look it up. The retry reuses
// the finished build; it is what makes media status show the transcript.
func mediaConsentHint(cmd *cobra.Command, profile string) string {
	// A refused submit retains nothing, so there may be no document yet.
	find := `get the recording's node ID with "docbank document versions show <content-version-id>", using content_version_id from "docbank media status <source-id>"`
	if cmd == mediaSubmitCmd {
		find = `submit without --processing-profile, then ` + find
	}
	consent := fmt.Sprintf(`then "docbank processing build id:<node-id> --profile %s --plan-fingerprint <fingerprint> --consent"`, profile)
	retry := profile
	if mediaInputID != "" {
		// A build can't select an input: it would process the newest one instead.
		consent = `then grant its fingerprint through POST /api/v1/processing/consent/grants ("processing build" would use the newest supplied input, not the one you chose)`
		retry += " --supplied-input-id " + mediaInputID
	}
	// The last step is a retry after a submit too: the submit without a profile
	// already used its operation ID.
	return fmt.Sprintf(`hint: %s; run "docbank processing plan id:<node-id> --profile %s", %s, and last "docbank media retry <source-id> --processing-profile %s --operation-id <new-uuid>"`,
		find, profile, consent, retry)
}

func exitCodeName(code int) string {
	switch code {
	case exitUsage:
		return "usage"
	case exitNotFound:
		return "not_found"
	case exitStale:
		return "stale"
	case exitBusy:
		return "busy"
	case exitIntegrity:
		return "integrity"
	case exitClaim:
		return "claim_required"
	default:
		return "error"
	}
}
