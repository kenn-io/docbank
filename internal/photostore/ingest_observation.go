package photostore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/docbank/internal/auditstore"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/query"
	"go.kenn.io/docbank/internal/vaultrecord"
)

// latestIngestObservationMatchesTx reports whether recording this observation
// would change nothing. The node's latest active observation decides, so
// A→B→A re-points the source at A. When both that observation and run came from
// one CLI scan with the same root set, the latest observation of that path
// also counts when it matches: repeated scans of identical inputs then stay no-ops instead of
// alternating the latest source between them.
func (s *Photos) latestIngestObservationMatchesTx(ctx context.Context, tx *sql.Tx, nodeID int64, run IngestRun, path, mtime, versionID string) (bool, error) {
	pg := s.PostgresSchema != ""
	args := []any{nodeID, corestore.StoredString(pg, run.Record.SourceKind), corestore.StoredString(pg, path), mtime, versionID}
	var latestKind, latestDesc []byte
	var exact bool
	err := tx.QueryRowContext(ctx, `WITH latest AS (
 SELECT p.identity, p.original_path, p.original_mtime, i.source_kind, i.source_desc
 FROM provenance p JOIN ingests i ON i.id=p.ingest_id
 WHERE p.node_id=$1 AND NOT EXISTS (SELECT 1 FROM provenance successor WHERE successor.supersedes=p.identity)
 ORDER BY `+corestore.LatestProvenanceOrderSQL+` LIMIT 1)
 SELECT source_kind, source_desc, (source_kind=$2 AND original_path=$3 AND COALESCE(original_mtime,'')=$4
 AND EXISTS (SELECT 1 FROM provenance_version_bindings b WHERE b.provenance_identity=latest.identity AND b.content_version_id=$5)) FROM latest`, args...).Scan(&latestKind, &latestDesc, &exact)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil || exact {
		return exact, err
	}
	set := CanonicalSourceSet(run.Record.SourceKind, run.Record.SourceDesc)
	if set == "" || set != CanonicalSourceSet(string(latestKind), string(latestDesc)) {
		return false, nil
	}
	var pathDesc []byte
	var pathMatches bool
	err = tx.QueryRowContext(ctx, `WITH latest_path AS (
 SELECT p.identity, p.original_mtime, i.source_desc
 FROM provenance p JOIN ingests i ON i.id=p.ingest_id
 WHERE p.node_id=$1 AND i.source_kind=$2 AND p.original_path=$3
 AND NOT EXISTS (SELECT 1 FROM provenance successor WHERE successor.supersedes=p.identity)
 ORDER BY `+corestore.LatestProvenanceOrderSQL+` LIMIT 1)
 SELECT source_desc, (COALESCE(original_mtime,'')=$4 AND EXISTS (
 SELECT 1 FROM provenance_version_bindings b WHERE b.provenance_identity=latest_path.identity AND b.content_version_id=$5))
 FROM latest_path`, args...).Scan(&pathDesc, &pathMatches)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return pathMatches && CanonicalSourceSet(run.Record.SourceKind, string(pathDesc)) == set, err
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

// CanonicalSourceSet returns an order- and duplicate-insensitive key for a CLI
// scan description, or "" for opaque descriptions that do not encode a set.
func CanonicalSourceSet(kind, desc string) string {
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

func RequireOperationalIngestRun(run IngestRun) error {
	// Watch imports require the dedicated APIs that maintain source cursors.
	if run.operationalWatch || query.IsEmbeddedSourceKind(run.Record.SourceKind) {
		return fmt.Errorf("operational ingest observation rejects source kind %q", run.Record.SourceKind)
	}
	return nil
}

// ObserveOperationalIngestTx publishes one operational membership fact and
// advances the node observation. The caller admits the run in this transaction.
// Identical facts are idempotent within a run.
func (s *Photos) ObserveOperationalIngestTx(
	ctx context.Context, tx *sql.Tx, run IngestRun, prior corestore.Node, fact corestore.MetadataProvenance, ingestAdded bool, observedVersionID string,
) (corestore.Node, error) {
	if err := RequireOperationalIngestRun(run); err != nil {
		return corestore.Node{}, err
	}
	if err := ValidateProvenanceRecord(fact); err != nil {
		return corestore.Node{}, fmt.Errorf("validating operational ingest observation: %w", err)
	}
	var exists bool
	if err := tx.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM provenance WHERE identity=$1)`, fact.Identity,
	).Scan(&exists); err != nil {
		return corestore.Node{}, fmt.Errorf("checking operational ingest observation: %w", err)
	}
	if exists {
		return prior, nil
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO provenance(
		identity,node_id,ingest_id,original_path,original_mtime,supersedes
	) VALUES($1,$2,$3,$4,$5,NULL)`, fact.Identity, fact.NodeID, fact.IngestID,
		corestore.StoredString(s.PostgresSchema != "", fact.OriginalPath), fact.OriginalMTime); err != nil {
		return corestore.Node{}, fmt.Errorf("recording operational ingest observation: %w", err)
	}
	operation, err := corestore.NewContentVersionOperation()
	if err != nil {
		return corestore.Node{}, err
	}
	var latest sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT MAX(b.observed_at) FROM provenance p
 JOIN provenance_version_bindings b ON b.provenance_identity=p.identity WHERE p.node_id=$1`, prior.ID).Scan(&latest); err != nil {
		return corestore.Node{}, fmt.Errorf("reading previous ingest observation time: %w", err)
	}
	if latest.Valid && latest.String >= operation.RecordedAt {
		observed, err := time.Parse(time.RFC3339Nano, latest.String)
		if err != nil {
			return corestore.Node{}, fmt.Errorf("parsing previous ingest observation time: %w", err)
		}
		operation.RecordedAt = observed.Add(time.Nanosecond).UTC().Format(corestore.TimestampLayout)
	}
	var binding *vaultrecord.ProvenanceVersionBinding
	if observedVersionID != "" {
		binding = &vaultrecord.ProvenanceVersionBinding{ProvenanceIdentity: fact.Identity, ContentVersionID: observedVersionID,
			ObservedAt: operation.RecordedAt, BasisRef: vaultrecord.ProvenanceVersionBindingBasis}
		if err := s.BindProvenanceVersionTx(ctx, tx, *binding); err != nil {
			return corestore.Node{}, fmt.Errorf("binding operational ingest observation: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE photo_files SET source_provenance_identity=$1 WHERE node_id=$2 AND source_provenance_identity IS NULL`, fact.Identity, prior.ID); err != nil {
		return corestore.Node{}, fmt.Errorf("recording first photo source: %w", err)
	}
	if err := corestore.BumpRevisionTx(ctx, tx, prior.ID, operation.RecordedAt); err != nil {
		return corestore.Node{}, err
	}
	resulting, err := corestore.NodeByIDTx(ctx, tx, prior.ID)
	if err != nil {
		return corestore.Node{}, err
	}
	if err := s.RefreshPhotoTimelineTx(ctx, tx, prior.ID); err != nil {
		return corestore.Node{}, fmt.Errorf("refreshing observed photo timeline: %w", err)
	}
	if err := s.RefreshNodePhotoWorkTx(ctx, tx, resulting, &prior); err != nil {
		return corestore.Node{}, fmt.Errorf("refreshing observed photo export: %w", err)
	}
	active, err := corestore.AuditAuthorityActiveTx(ctx, tx)
	if err != nil {
		return corestore.Node{}, err
	}
	if active {
		authority, scopes, nodeSequence, err := s.LoadAuditedNodeAuthority(ctx, tx, prior.ID)
		if err != nil {
			return corestore.Node{}, err
		}
		if err := auditstore.PersistAuditedIngestObservation(
			ctx, tx, s.Vault, operation.OperationID, operation.RecordedAt,
			nodeSequence, authority, scopes, prior, resulting, run.Record, fact, binding, ingestAdded,
		); err != nil {
			return corestore.Node{}, err
		}
	}
	return resulting, nil
}
