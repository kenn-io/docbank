package corestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"go.kenn.io/docbank/internal/vaultrecord"
	"time"
)

func (s *Core) BindProvenanceVersionTx(
	ctx context.Context, tx *sql.Tx, binding vaultrecord.ProvenanceVersionBinding,
) error {
	if _, err := time.Parse(time.RFC3339Nano, binding.ObservedAt); err != nil {
		return fmt.Errorf("validating provenance binding observation time: %w", err)
	}
	if binding.BasisRef != vaultrecord.ProvenanceVersionBindingBasis {
		return fmt.Errorf("invalid provenance binding basis %q", binding.BasisRef)
	}
	inserted, err := tx.ExecContext(ctx, `
		INSERT INTO provenance_version_bindings(
			provenance_identity,content_version_id,observed_at,basis_ref
		)
		SELECT $1,$2,$3,$4
		WHERE EXISTS(
			SELECT 1 FROM provenance p
			JOIN content_versions cv ON cv.node_id=p.node_id
			WHERE p.identity=$5 AND cv.version_id=$6
		)
		ON CONFLICT(provenance_identity,content_version_id) DO NOTHING`,
		binding.ProvenanceIdentity, binding.ContentVersionID,
		binding.ObservedAt, binding.BasisRef,
		binding.ProvenanceIdentity, binding.ContentVersionID,
	)
	if err != nil {
		return err
	}
	var observedAt, basisRef string
	if err := tx.QueryRowContext(ctx, `
		SELECT observed_at,basis_ref FROM provenance_version_bindings
		WHERE provenance_identity=$1 AND content_version_id=$2`,
		binding.ProvenanceIdentity, binding.ContentVersionID,
	).Scan(&observedAt, &basisRef); errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("provenance binding must identify a version of the same node: %w", ErrProvenanceMismatch)
	} else if err != nil {
		return err
	}
	if observedAt != binding.ObservedAt || basisRef != binding.BasisRef {
		return errors.New("provenance binding conflict")
	}
	count, err := inserted.RowsAffected()
	if err != nil {
		return err
	}
	if count == 0 {
		return nil
	}
	_, err = s.InvalidateDocumentEventsForVersionsTx(ctx, tx, []string{binding.ContentVersionID})
	return err
}

func (s *Core) InvalidateSupersededProvenanceEventsTx(ctx context.Context, tx *sql.Tx, identity string) error {
	rows, err := tx.QueryContext(ctx, `WITH RECURSIVE predecessors(identity,supersedes) AS (
		SELECT identity,supersedes FROM provenance WHERE identity=$1
		UNION ALL
		SELECT p.identity,p.supersedes FROM provenance p
		JOIN predecessors prior ON p.identity=prior.supersedes
	)
	SELECT DISTINCT b.content_version_id FROM provenance_version_bindings b
	JOIN predecessors p ON p.identity=b.provenance_identity`, identity)
	if err != nil {
		return fmt.Errorf("reading superseded provenance versions: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var versionIDs []string
	for rows.Next() {
		var versionID string
		if err := rows.Scan(&versionID); err != nil {
			return fmt.Errorf("scanning superseded provenance version: %w", err)
		}
		versionIDs = append(versionIDs, versionID)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("reading superseded provenance versions: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("closing superseded provenance versions: %w", err)
	}
	if len(versionIDs) == 0 {
		return nil
	}
	_, err = s.InvalidateDocumentEventsForVersionsTx(ctx, tx, versionIDs)
	return err
}

// ProvenanceVersionBindings returns the provenance facts bound to one exact
// content version in stable identity order.
func (s *Core) ProvenanceVersionBindings(
	ctx context.Context, contentVersionID string,
) ([]vaultrecord.ProvenanceVersionBinding, error) {
	rows, err := s.DB.QueryContext(ctx, `
		SELECT provenance_identity,content_version_id,observed_at,basis_ref
		FROM provenance_version_bindings
		WHERE content_version_id=$1
		ORDER BY provenance_identity`, contentVersionID)
	if err != nil {
		return nil, fmt.Errorf("reading provenance version bindings: %w", err)
	}
	defer func() { _ = rows.Close() }()
	bindings := make([]vaultrecord.ProvenanceVersionBinding, 0)
	for rows.Next() {
		var binding vaultrecord.ProvenanceVersionBinding
		if err := rows.Scan(
			&binding.ProvenanceIdentity, &binding.ContentVersionID,
			&binding.ObservedAt, &binding.BasisRef,
		); err != nil {
			return nil, fmt.Errorf("scanning provenance version binding: %w", err)
		}
		bindings = append(bindings, binding)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading provenance version bindings: %w", err)
	}
	return bindings, nil
}
