package corestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"go.kenn.io/docbank/internal/query"
)

// ProvenanceAppendInput describes one post-ingest origin assertion. A positive
// IfRevision is required; UnconditionalRev is reserved for embedded callers
// that have already serialized the operation through their own lifecycle.
type ProvenanceAppendInput struct {
	NodeID            int64
	IfRevision        int64
	SourceKind        string
	SourceDescription string
	OriginalPath      string
	OriginalMTime     *string
	Supersedes        *string
}

// ProvenanceAppendResult is the authority committed by AppendNodeProvenance.
type ProvenanceAppendResult struct {
	Node Node
	Path string
	Fact ProvenanceFact
}

func ValidateProvenancePredecessorTx(
	ctx context.Context, tx *sql.Tx, nodeID int64, identity string,
) error {
	var predecessorNode int64
	var sourceKind string
	if err := tx.QueryRowContext(ctx,
		`SELECT p.node_id, i.source_kind
		 FROM provenance p JOIN ingests i ON i.id=p.ingest_id WHERE p.identity=$1`, identity,
	).Scan(&predecessorNode, &sourceKind); errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("provenance predecessor %s was not found: %w", identity, ErrProvenanceMismatch)
	} else if err != nil {
		return fmt.Errorf("reading provenance predecessor %s: %w", identity, err)
	}
	if predecessorNode != nodeID {
		return fmt.Errorf("provenance predecessor %s belongs to node %d, not %d: %w",
			identity, predecessorNode, nodeID, ErrProvenanceMismatch)
	}
	// Operational facts anchor re-ingest idempotency. Corrections may retire
	// caller-supplied evidence, but must leave those ingest observations active.
	if !query.IsEmbeddedSourceKind(sourceKind) {
		return fmt.Errorf("operational ingest provenance cannot be superseded: %w", ErrProvenanceMismatch)
	}
	var successor bool
	if err := tx.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM provenance WHERE supersedes=$1)`, identity,
	).Scan(&successor); err != nil {
		return fmt.Errorf("checking provenance predecessor %s: %w", identity, err)
	}
	if successor {
		return fmt.Errorf("provenance predecessor %s is already superseded: %w", identity, ErrProvenanceMismatch)
	}
	return nil
}
