package auditstore

import (
	"context"
	"database/sql"
	"errors"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/query"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func PersistAuditedIngestObservation(
	ctx context.Context, tx *sql.Tx, vaultID, operationID, recordedAt string,
	nodeSequence int64, authority AuditAuthorityState, scopes []AuditScopeState,
	priorNode, resultingNode corestore.Node, ingest vaultrecord.MetadataIngest, provenance corestore.MetadataProvenance,
	binding *vaultrecord.ProvenanceVersionBinding, ingestAdded bool,
) error {
	if query.IsEmbeddedSourceKind(ingest.SourceKind) {
		return errors.New("audited ingest observation requires an operational source kind")
	}
	if provenance.Supersedes != nil {
		return errors.New("audited ingest observation cannot supersede provenance")
	}
	if priorNode.ID != resultingNode.ID || priorNode.CurrentVersionID != resultingNode.CurrentVersionID {
		return errors.New("audited ingest observation changes content identity")
	}
	return persistAuditedProvenanceMutation(
		ctx, tx, vaultID, operationID, recordedAt, nodeSequence, authority, scopes,
		priorNode, resultingNode, ingest, provenance, binding, "ingest_observe", ingestAdded,
	)
}
