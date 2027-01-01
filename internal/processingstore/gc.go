package processingstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"sort"

	"go.kenn.io/docbank/internal/corestore"
)

// CurrentRenditionRootKind identifies the producer retaining an exact current
// rendition build or lexical generation.
type CurrentRenditionRootKind string

const RenditionRootAttachment CurrentRenditionRootKind = "attachment"

const RenditionRootHead CurrentRenditionRootKind = "head"

const RenditionRootRetention CurrentRenditionRootKind = "retention"

const RenditionRootAudit CurrentRenditionRootKind = "audit"

const RenditionRootJob CurrentRenditionRootKind = "job"

const RenditionRootReaderLease CurrentRenditionRootKind = "reader_lease"

const RenditionRootWorkerLease CurrentRenditionRootKind = "worker_lease"

const RenditionRootBackupPin CurrentRenditionRootKind = "backup_pin"

// CurrentRenditionTargetKind distinguishes immutable catalog builds from
// rebuildable lexical projection generations.
type CurrentRenditionTargetKind string

const RenditionRootBuild CurrentRenditionTargetKind = "rendition_build"

const RenditionRootLexicalGeneration CurrentRenditionTargetKind = "lexical_generation"

const RenditionRootEmbeddingSet CurrentRenditionTargetKind = "embedding_set"

const RenditionRootEmbeddingGeneration CurrentRenditionTargetKind = "embedding_input_generation"

const RenditionRootEmbeddingVectorSet CurrentRenditionTargetKind = "embedding_vector_set"

const RenditionRootEmbeddingPayload CurrentRenditionTargetKind = "embedding_payload"

// CurrentRenditionRoot is one fenced exact-root grant. Reader and worker
// leases require ExpiresAt; every other root remains until explicit release.
type CurrentRenditionRoot struct {
	ID           string
	Kind         CurrentRenditionRootKind
	TargetKind   CurrentRenditionTargetKind
	TargetID     string
	FencingToken int64
	RecordedAt   string
	ExpiresAt    string
}

// ErrCurrentRenditionRootFenced reports a stale create, renewal, or release.
var ErrCurrentRenditionRootFenced = errors.New("current rendition root is fenced")

// PurgeRequest selects live rendition attachments or exact builds. All is an
// explicit vault-wide derivative purge; an empty request performs only
// ordinary unreachable derivative collection.
type PurgeRequest struct {
	ContentVersionIDs []string
	AttachmentIDs     []string
	BuildIDs          []string
	All               bool
	// Operator marks the collection that "vault gc --run" asks for. It leaves
	// bytes that a running job has written but not yet published, leaves packs
	// for a repack, and drops index data that a cached search still holds for a
	// deleted document. Only an otherwise empty request uses it.
	Operator bool
}

// IsGC distinguishes ordinary unreachable collection from an explicit purge.
func (request PurgeRequest) IsGC() bool {
	return !request.All && len(request.ContentVersionIDs)+len(request.AttachmentIDs)+len(request.BuildIDs) == 0
}

type PurgeAttachment struct {
	ID, ContentVersionID, BuildID, ProfileFingerprint, ProviderOperationID string
}

func StringColumnTx(
	ctx context.Context, tx *sql.Tx, subject, query string, args ...any,
) (_ []string, retErr error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("querying %s: %w", subject, err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("closing %s: %w", subject, err))
		}
	}()
	var values []string
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return nil, fmt.Errorf("scanning %s: %w", subject, err)
		}
		values = append(values, value)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("querying %s: %w", subject, err)
	}
	return values, nil
}

func DerivativeSortedKeys[V any](values map[string]V) []string {
	result := make([]string, 0, len(values))
	for value := range values {
		result = append(result, value)
	}
	sort.Strings(result)
	return result
}

func RowsAffectedInt(result sql.Result) (int, error) {
	count, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	if count < 0 || count > math.MaxInt {
		return 0, errors.New("SQLite affected-row count exceeds int")
	}
	return int(count), nil
}

func PutCurrentRenditionRootTx(
	ctx context.Context, tx *sql.Tx, root CurrentRenditionRoot, postgres bool,
) error {
	var stored CurrentRenditionRoot
	var storedActive bool
	err := tx.QueryRowContext(ctx, `
			SELECT root_id,root_kind,target_kind,target_id,fencing_token,recorded_at,
			       COALESCE(expires_at,''),active
			FROM current_rendition_roots WHERE root_id=$1`, corestore.StoredString(postgres, root.ID),
	).Scan(&stored.ID, &stored.Kind, &stored.TargetKind, &stored.TargetID,
		&stored.FencingToken, &stored.RecordedAt, &stored.ExpiresAt, &storedActive)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("reading current rendition root %s: %w", root.ID, err)
	}
	if err == nil {
		if root.FencingToken < stored.FencingToken {
			return fmt.Errorf("root %s token %d is older than %d: %w", root.ID,
				root.FencingToken, stored.FencingToken, ErrCurrentRenditionRootFenced)
		}
		if root.FencingToken == stored.FencingToken {
			if !storedActive {
				return fmt.Errorf("root %s token %d was already released: %w",
					root.ID, root.FencingToken, ErrCurrentRenditionRootFenced)
			}
			if root == stored {
				return nil
			}
			return fmt.Errorf("root %s token %d names different authority: %w",
				root.ID, root.FencingToken, ErrCurrentRenditionRootFenced)
		}
	}
	if err := requireCurrentRenditionTargetTx(ctx, tx, root); err != nil {
		return err
	}
	if errors.Is(err, sql.ErrNoRows) {
		_, err = tx.ExecContext(ctx, `
				INSERT INTO current_rendition_roots(
					root_id,root_kind,target_kind,target_id,fencing_token,recorded_at,expires_at,
					active,released_at
				) VALUES($1,$2,$3,$4,$5,$6,NULLIF($7,''),1,NULL)`, corestore.StoredString(postgres, root.ID), root.Kind, root.TargetKind,
			root.TargetID, root.FencingToken, root.RecordedAt, root.ExpiresAt)
		if err != nil {
			return fmt.Errorf("recording current rendition root %s: %w", root.ID, err)
		}
		return nil
	}
	if _, err := tx.ExecContext(ctx, `
			UPDATE current_rendition_roots
			SET root_kind=$1,target_kind=$2,target_id=$3,fencing_token=$4,recorded_at=$5,
			    expires_at=NULLIF($6,''),active=1,released_at=NULL
			WHERE root_id=$7`, root.Kind, root.TargetKind, root.TargetID,
		root.FencingToken, root.RecordedAt, root.ExpiresAt, corestore.StoredString(postgres, root.ID)); err != nil {
		return fmt.Errorf("renewing current rendition root %s: %w", root.ID, err)
	}
	return nil
}

func ValidateCurrentRenditionRoot(root CurrentRenditionRoot) error {
	if root.ID == "" || len(root.ID) > MaxCatalogIdentifierBytes ||
		root.TargetID == "" || len(root.TargetID) > MaxCatalogIdentifierBytes ||
		root.FencingToken <= 0 {
		return errors.New("current rendition root identity and fencing token are required")
	}
	switch root.Kind {
	case RenditionRootAttachment, RenditionRootHead, RenditionRootRetention,
		RenditionRootAudit, RenditionRootJob, RenditionRootBackupPin:
		if root.ExpiresAt != "" {
			return errors.New("non-lease current rendition root must not expire")
		}
	case RenditionRootReaderLease, RenditionRootWorkerLease:
		if root.ExpiresAt == "" {
			return errors.New("current rendition lease requires an expiry")
		}
		if err := corestore.CheckMetadataTime("current rendition root expires_at", root.ExpiresAt); err != nil {
			return err
		}
	default:
		return fmt.Errorf("current rendition root kind %q is invalid", root.Kind)
	}
	switch root.TargetKind {
	case RenditionRootBuild, RenditionRootLexicalGeneration, RenditionRootEmbeddingSet,
		RenditionRootEmbeddingGeneration, RenditionRootEmbeddingVectorSet,
		RenditionRootEmbeddingPayload:
	default:
		return fmt.Errorf("current rendition target kind %q is invalid", root.TargetKind)
	}
	if root.Kind == RenditionRootJob && root.TargetKind != RenditionRootBuild &&
		root.TargetKind != RenditionRootLexicalGeneration {
		return fmt.Errorf("current rendition job root target kind %q is invalid", root.TargetKind)
	}
	return corestore.CheckMetadataTime("current rendition root recorded_at", root.RecordedAt)
}

func requireCurrentRenditionTargetTx(
	ctx context.Context, tx *sql.Tx, root CurrentRenditionRoot,
) error {
	var present bool
	switch root.TargetKind {
	case RenditionRootBuild:
		if err := tx.QueryRowContext(ctx,
			`SELECT EXISTS(SELECT 1 FROM rendition_builds WHERE build_id=$1)`, root.TargetID,
		).Scan(&present); err != nil {
			return fmt.Errorf("checking current rendition build root: %w", err)
		}
	case RenditionRootLexicalGeneration:
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
			SELECT 1 FROM rendition_lexical_generations WHERE generation_id=$1
		)`, root.TargetID).Scan(&present); err != nil {
			return fmt.Errorf("checking current lexical generation root: %w", err)
		}
	case RenditionRootEmbeddingSet:
		if err := tx.QueryRowContext(ctx,
			`SELECT EXISTS(SELECT 1 FROM embedding_sets WHERE embedding_set_id=$1)`, root.TargetID,
		).Scan(&present); err != nil {
			return fmt.Errorf("checking embedding set root: %w", err)
		}
	case RenditionRootEmbeddingGeneration:
		if err := tx.QueryRowContext(ctx,
			`SELECT EXISTS(SELECT 1 FROM embedding_input_generations WHERE generation_id=$1)`, root.TargetID,
		).Scan(&present); err != nil {
			return fmt.Errorf("checking embedding generation root: %w", err)
		}
	case RenditionRootEmbeddingVectorSet:
		if err := tx.QueryRowContext(ctx,
			`SELECT EXISTS(SELECT 1 FROM embedding_vector_sets WHERE vector_set_id=$1)`, root.TargetID,
		).Scan(&present); err != nil {
			return fmt.Errorf("checking embedding vector-set root: %w", err)
		}
	case RenditionRootEmbeddingPayload:
		if err := tx.QueryRowContext(ctx,
			`SELECT EXISTS(SELECT 1 FROM embedding_vector_sets WHERE payload_blob_hash=$1)`, root.TargetID,
		).Scan(&present); err != nil {
			return fmt.Errorf("checking embedding payload root: %w", err)
		}
	}
	if !present {
		return fmt.Errorf("current rendition root target %s: %w", root.TargetID, corestore.ErrNotFound)
	}
	return nil
}
