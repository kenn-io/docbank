package peoplestore

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
)

// DocumentPeopleBuild is one durable, idempotent full-rebuild receipt.
type DocumentPeopleBuild struct {
	OperationID, RequestSHA256, ResolverFingerprint, State string
	TargetEpoch, Scanned, Published, Failed                int64
	StartedAt, UpdatedAt, FinishedAt                       string
}

// DocumentPeopleCoverage reports current-file attribution coverage and the
// bounded authority that still needs operator attention.
type DocumentPeopleCoverage struct {
	ContractVersion, ResolverFingerprint                                     string
	BindingEpoch, PublicationEpoch                                           int64
	Published, Pending, Failed, Unavailable                                  int64
	UnresolvedActors, SuppressedActors, UnresolvedCustodians, OpenCandidates int64
	CandidateQueueFull                                                       bool
}

func DocumentPeopleRebuildDigest(fingerprint string) string {
	digest := sha256.Sum256([]byte("people-rebuild\x00" + fingerprint))
	return hex.EncodeToString(digest[:])
}

var ErrDocumentPeopleBuildConflict = fmt.Errorf("document people rebuild operation conflicts: %w", corestore.ErrExists)

func (s *People) DocumentPeopleCoverage(ctx context.Context) (DocumentPeopleCoverage, error) {
	coverage := DocumentPeopleCoverage{
		ContractVersion: document.PersonContractV1, ResolverFingerprint: document.PersonResolverFingerprint(),
	}
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return coverage, fmt.Errorf("starting document people coverage: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	err = tx.QueryRowContext(ctx, `SELECT binding_epoch,publication_epoch FROM document_people_state WHERE singleton=1`).Scan(
		&coverage.BindingEpoch, &coverage.PublicationEpoch)
	if err != nil {
		return coverage, err
	}
	var selected int64
	err = tx.QueryRowContext(ctx, `SELECT count(*),
		COALESCE(sum(CASE WHEN ph.node_revision=n.revision AND ph.event_generation_id=eh.generation_id AND ph.binding_epoch=$1 AND ph.resolver_fingerprint=$2 AND ph.state='published' THEN 1 ELSE 0 END),0),
		COALESCE(sum(CASE WHEN ph.node_revision=n.revision AND ph.event_generation_id=eh.generation_id AND ph.binding_epoch=$3 AND ph.resolver_fingerprint=$4 AND ph.state='failed' THEN 1 ELSE 0 END),0),
		COALESCE(sum(CASE WHEN ph.node_revision=n.revision AND ph.event_generation_id=eh.generation_id AND ph.binding_epoch=$5 AND ph.resolver_fingerprint=$6 AND ph.state='unavailable' THEN 1 ELSE 0 END),0),
		COALESCE(sum(CASE WHEN ph.node_revision=n.revision AND ph.event_generation_id=eh.generation_id AND ph.binding_epoch=$7 AND ph.resolver_fingerprint=$8 THEN ph.unresolved_actors ELSE 0 END),0),
		COALESCE(sum(CASE WHEN ph.node_revision=n.revision AND ph.event_generation_id=eh.generation_id AND ph.binding_epoch=$9 AND ph.resolver_fingerprint=$10 THEN ph.suppressed_actors ELSE 0 END),0)
		FROM nodes n JOIN content_versions cv ON cv.version_id=n.current_version_id LEFT JOIN document_event_heads eh ON eh.content_version_id=cv.version_id
		LEFT JOIN document_people_heads ph ON ph.content_version_id=cv.version_id WHERE n.kind='file'`,
		coverage.BindingEpoch, coverage.ResolverFingerprint, coverage.BindingEpoch, coverage.ResolverFingerprint,
		coverage.BindingEpoch, coverage.ResolverFingerprint, coverage.BindingEpoch, coverage.ResolverFingerprint,
		coverage.BindingEpoch, coverage.ResolverFingerprint).Scan(&selected, &coverage.Published, &coverage.Failed,
		&coverage.Unavailable, &coverage.UnresolvedActors, &coverage.SuppressedActors)
	if err != nil {
		return coverage, err
	}
	coverage.Pending = selected - coverage.Published - coverage.Failed - coverage.Unavailable
	if coverage.Pending < 0 {
		return coverage, ErrDocumentPeopleCorrupt
	}
	err = tx.QueryRowContext(ctx, `SELECT count(*) FROM custodian_assignments ca LEFT JOIN persons p ON p.person_id=ca.person_id WHERE ca.retired_at IS NULL AND (ca.person_id IS NULL OR p.person_id IS NULL OR p.state='retired')`).Scan(&coverage.UnresolvedCustodians)
	if err != nil {
		return coverage, err
	}
	coverage.OpenCandidates, coverage.CandidateQueueFull, err = s.CountOpenPersonCandidates(ctx, tx)
	if err != nil {
		return coverage, err
	}
	if err := tx.Commit(); err != nil {
		return DocumentPeopleCoverage{}, fmt.Errorf("closing document people coverage: %w", err)
	}
	return coverage, nil
}
