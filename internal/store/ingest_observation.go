package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/docbank/internal/query"
	"go.kenn.io/docbank/internal/vaultrecord"
)

// latestIngestObservationMatchesTx reports whether recording this observation
// would change nothing. The node's latest active observation decides, so
// A→B→A re-points the source at A. When both that observation and run came from
// one CLI scan with the same root set, the latest observation of that path
// also counts when it matches: repeated scans of identical inputs then stay no-ops instead of
// alternating the latest source between them.
func (s *Store) latestIngestObservationMatchesTx(ctx context.Context, tx *sql.Tx, nodeID int64, run IngestRun, path, mtime, versionID string) (bool, error) {
	pg := s.postgresSchema != ""
	args := []any{nodeID, storedString(pg, run.record.SourceKind), storedString(pg, path), mtime, versionID}
	var latestKind, latestDesc []byte
	var exact bool
	err := tx.QueryRowContext(ctx, `WITH latest AS (
 SELECT p.identity, p.original_path, p.original_mtime, i.source_kind, i.source_desc
 FROM provenance p JOIN ingests i ON i.id=p.ingest_id
 WHERE p.node_id=$1 AND NOT EXISTS (SELECT 1 FROM provenance successor WHERE successor.supersedes=p.identity)
 ORDER BY `+latestProvenanceOrderSQL+` LIMIT 1)
 SELECT source_kind, source_desc, (source_kind=$2 AND original_path=$3 AND COALESCE(original_mtime,'')=$4
 AND EXISTS (SELECT 1 FROM provenance_version_bindings b WHERE b.provenance_identity=latest.identity AND b.content_version_id=$5)) FROM latest`, args...).Scan(&latestKind, &latestDesc, &exact)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil || exact {
		return exact, err
	}
	set := canonicalSourceSet(run.record.SourceKind, run.record.SourceDesc)
	if set == "" || set != canonicalSourceSet(string(latestKind), string(latestDesc)) {
		return false, nil
	}
	var pathDesc []byte
	var pathMatches bool
	err = tx.QueryRowContext(ctx, `WITH latest_path AS (
 SELECT p.identity, p.original_mtime, i.source_desc
 FROM provenance p JOIN ingests i ON i.id=p.ingest_id
 WHERE p.node_id=$1 AND i.source_kind=$2 AND p.original_path=$3
 AND NOT EXISTS (SELECT 1 FROM provenance successor WHERE successor.supersedes=p.identity)
 ORDER BY `+latestProvenanceOrderSQL+` LIMIT 1)
 SELECT source_desc, (COALESCE(original_mtime,'')=$4 AND EXISTS (
 SELECT 1 FROM provenance_version_bindings b WHERE b.provenance_identity=latest_path.identity AND b.content_version_id=$5))
 FROM latest_path`, args...).Scan(&pathDesc, &pathMatches)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return pathMatches && canonicalSourceSet(run.record.SourceKind, string(pathDesc)) == set, err
}

// DescribeSourceSet is the ingest description of a CLI scan's source roots, in
// input order.
func DescribeSourceSet(sources []string) string {
	quoted := make([]string, len(sources))
	for i, source := range sources {
		quoted[i] = strconv.QuoteToASCII(source)
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

// canonicalSourceSet returns an order- and duplicate-insensitive key for a CLI
// scan description, or "" for opaque descriptions that do not encode a set.
func canonicalSourceSet(kind, desc string) string {
	if kind != "cli" || len(desc) < 3 || desc[0] != '[' || desc[len(desc)-1] != ']' {
		return ""
	}
	rest := desc[1 : len(desc)-1]
	var roots []string
	for rest != "" {
		quoted, err := strconv.QuotedPrefix(rest)
		if err != nil {
			return ""
		}
		root, err := strconv.Unquote(quoted)
		if err != nil {
			return ""
		}
		roots = append(roots, root)
		rest = rest[len(quoted):]
		if rest == "" {
			break
		}
		var ok bool
		if rest, ok = strings.CutPrefix(rest, ", "); !ok || rest == "" {
			return ""
		}
	}
	slices.Sort(roots)
	return DescribeSourceSet(slices.Compact(roots))
}

// IngestFileWithMembership performs one logical operational import. When the
// bytes already identify an existing node, it records that node as a member of
// run without creating a content version or reporting added content.
func (s *Store) IngestFileWithMembership(
	ctx context.Context, run IngestRun, parentID int64,
	name, blobHash string, size int64, mimeType, originalPath, originalMtime string,
	physical ...BlobPhysical,
) (Node, bool, error) {
	if err := requireOperationalIngestRun(run); err != nil {
		return Node{}, false, err
	}
	receipt, added, _, err := s.ingestFile(
		ctx, run, parentID, name, blobHash, size, mimeType, originalPath, originalMtime,
		ingestFileOptions{observeMembership: true}, physical...,
	)
	return receipt.Node, added, err
}

// IngestFileWithMembershipPlanned binds directory resolution and creation to
// the transaction that publishes the labeled filesystem observation.
func (s *Store) IngestFileWithMembershipPlanned(
	ctx context.Context, run IngestRun, plan IngestDirectoryPlan,
	name, blobHash string, size int64, mimeType, originalPath, originalMtime string,
	physical ...BlobPhysical,
) (Node, bool, IngestDirectoryResolution, error) {
	if err := requireOperationalIngestRun(run); err != nil {
		return Node{}, false, IngestDirectoryResolution{}, err
	}
	if run.initialLabel == nil {
		return Node{}, false, IngestDirectoryResolution{},
			errors.New("planned filesystem ingest requires an initial label")
	}
	receipt, added, resolution, err := s.ingestFile(
		ctx, run, 0, name, blobHash, size, mimeType, originalPath, originalMtime,
		ingestFileOptions{observeMembership: true, directoryPlan: &plan}, physical...,
	)
	return receipt.Node, added, resolution, err
}

// IngestFileExactPlanned is the exact-create form of a planned labeled
// filesystem import.
func (s *Store) IngestFileExactPlanned(
	ctx context.Context, run IngestRun, plan IngestDirectoryPlan,
	name, blobHash string, size int64, mimeType, originalPath, originalMtime string,
	physical ...BlobPhysical,
) (Node, IngestDirectoryResolution, error) {
	if err := requireOperationalIngestRun(run); err != nil {
		return Node{}, IngestDirectoryResolution{}, err
	}
	if run.initialLabel == nil {
		return Node{}, IngestDirectoryResolution{},
			errors.New("planned filesystem ingest requires an initial label")
	}
	receipt, _, resolution, err := s.ingestFile(
		ctx, run, 0, name, blobHash, size, mimeType, originalPath, originalMtime,
		ingestFileOptions{exact: true, directoryPlan: &plan}, physical...,
	)
	return receipt.Node, resolution, err
}

func requireOperationalIngestRun(run IngestRun) error {
	// Watch imports require the dedicated APIs that maintain source cursors.
	if run.operationalWatch || query.IsEmbeddedSourceKind(run.record.SourceKind) {
		return fmt.Errorf("operational ingest observation rejects source kind %q", run.record.SourceKind)
	}
	return nil
}

// observeOperationalIngestTx publishes one operational membership fact and
// advances the node observation. The caller admits the run in this transaction.
// Identical facts are idempotent within a run.
func (s *Store) observeOperationalIngestTx(
	ctx context.Context, tx *sql.Tx, run IngestRun, prior Node, fact metadataProvenance, ingestAdded bool, observedVersionID string,
) (Node, error) {
	if err := requireOperationalIngestRun(run); err != nil {
		return Node{}, err
	}
	if err := validateProvenanceRecord(fact); err != nil {
		return Node{}, fmt.Errorf("validating operational ingest observation: %w", err)
	}
	var exists bool
	if err := tx.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM provenance WHERE identity=$1)`, fact.Identity,
	).Scan(&exists); err != nil {
		return Node{}, fmt.Errorf("checking operational ingest observation: %w", err)
	}
	if exists {
		return prior, nil
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO provenance(
		identity,node_id,ingest_id,original_path,original_mtime,supersedes
	) VALUES($1,$2,$3,$4,$5,NULL)`, fact.Identity, fact.NodeID, fact.IngestID,
		storedString(s.postgresSchema != "", fact.OriginalPath), fact.OriginalMTime); err != nil {
		return Node{}, fmt.Errorf("recording operational ingest observation: %w", err)
	}
	operation, err := newContentVersionOperation()
	if err != nil {
		return Node{}, err
	}
	var latest sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT MAX(b.observed_at) FROM provenance p
 JOIN provenance_version_bindings b ON b.provenance_identity=p.identity WHERE p.node_id=$1`, prior.ID).Scan(&latest); err != nil {
		return Node{}, fmt.Errorf("reading previous ingest observation time: %w", err)
	}
	if latest.Valid && latest.String >= operation.recordedAt {
		observed, err := time.Parse(time.RFC3339Nano, latest.String)
		if err != nil {
			return Node{}, fmt.Errorf("parsing previous ingest observation time: %w", err)
		}
		operation.recordedAt = observed.Add(time.Nanosecond).UTC().Format(timestampLayout)
	}
	var binding *vaultrecord.ProvenanceVersionBinding
	if observedVersionID != "" {
		binding = &vaultrecord.ProvenanceVersionBinding{ProvenanceIdentity: fact.Identity, ContentVersionID: observedVersionID,
			ObservedAt: operation.recordedAt, BasisRef: vaultrecord.ProvenanceVersionBindingBasis}
		if err := s.bindProvenanceVersionTx(ctx, tx, *binding); err != nil {
			return Node{}, fmt.Errorf("binding operational ingest observation: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE photo_files SET source_provenance_identity=$1 WHERE node_id=$2 AND source_provenance_identity IS NULL`, fact.Identity, prior.ID); err != nil {
		return Node{}, fmt.Errorf("recording first photo source: %w", err)
	}
	if err := bumpRevisionTx(ctx, tx, prior.ID, operation.recordedAt); err != nil {
		return Node{}, err
	}
	resulting, err := nodeByIDTx(ctx, tx, prior.ID)
	if err != nil {
		return Node{}, err
	}
	if err := s.refreshPhotoTimelineTx(ctx, tx, prior.ID); err != nil {
		return Node{}, fmt.Errorf("refreshing observed photo timeline: %w", err)
	}
	if err := s.refreshNodePhotoWorkTx(ctx, tx, resulting, &prior); err != nil {
		return Node{}, fmt.Errorf("refreshing observed photo export: %w", err)
	}
	active, err := auditAuthorityActiveTx(ctx, tx)
	if err != nil {
		return Node{}, err
	}
	if active {
		authority, scopes, nodeSequence, err := s.loadAuditedNodeAuthority(ctx, tx, prior.ID)
		if err != nil {
			return Node{}, err
		}
		if err := persistAuditedIngestObservation(
			ctx, tx, s.vaultID, operation.operationID, operation.recordedAt,
			nodeSequence, authority, scopes, prior, resulting, run.record, fact, binding, ingestAdded,
		); err != nil {
			return Node{}, err
		}
	}
	return resulting, nil
}
