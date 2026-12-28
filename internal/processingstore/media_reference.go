package processingstore

import (
	"context"
	"database/sql"
	"errors"

	"go.kenn.io/docbank/internal/canonical"
	"go.kenn.io/docbank/internal/corestore"
)

type MediaReferencePublicationRequest struct {
	Operation                             MediaOperation
	Provider, OriginScope, IdentitySHA256 string
	Outcome                               string
	Occurrence                            MediaOccurrenceInput
}

func (s *Processing) RetainMediaReference(
	ctx context.Context, request MediaReferencePublicationRequest,
) (MediaPublicationReceipt, error) {
	outcome := request.Outcome
	if outcome == "" {
		outcome = "access_required"
	}
	if outcome != "access_required" && outcome != "unsupported" {
		return MediaPublicationReceipt{}, ErrMediaOperationConflict
	}
	receiptRaw, err := s.WithMediaOperation(ctx, request.Operation, func(tx *sql.Tx) (string, error) {
		var existingKind, existingProvider, existingScope, existingIdentity string
		err := tx.QueryRowContext(ctx, `SELECT kind,provider,origin_scope,identity_sha256
			FROM media_sources WHERE source_id=$1`, corestore.StoredString(s.PostgresSchema != "", request.Operation.SourceID)).Scan(
			&existingKind, &existingProvider, &existingScope, &existingIdentity)
		if errors.Is(err, sql.ErrNoRows) {
			_, err = tx.ExecContext(ctx, `INSERT INTO media_sources(
				source_id,kind,provider,origin_scope,identity_sha256,created_at
			) VALUES($1,'remote_recording',$2,$3,$4,$5)`, corestore.StoredString(s.PostgresSchema != "", request.Operation.SourceID), corestore.StoredString(s.PostgresSchema != "", request.Provider), corestore.StoredString(s.PostgresSchema != "", request.OriginScope), request.IdentitySHA256, corestore.NowRFC3339())
		} else if err == nil && (existingKind != "remote_recording" || existingProvider != request.Provider ||
			existingScope != request.OriginScope || existingIdentity != request.IdentitySHA256) {
			return "", ErrMediaSourceConflict
		}
		if err != nil {
			return "", err
		}
		existing, found, err := s.MediaOccurrenceByRevisionTx(ctx, tx,
			request.Occurrence.Principal, request.Occurrence.Ref, request.Occurrence.Revision)
		if err != nil {
			return "", err
		}
		if found {
			request.Occurrence.SourceVersionID = existing.SourceVersionID
		}
		if err := s.DeclareMediaOccurrenceTx(ctx, tx, request.Occurrence); err != nil {
			return "", err
		}
		receipt := MediaPublicationReceipt{VaultUID: s.Vault, SourceID: request.Operation.SourceID,
			OccurrenceID: request.Occurrence.ID, OperationID: request.Operation.ID,
			Outcome: outcome, CoverageState: "unprocessed", OperationState: MediaOperationSucceeded}
		encoded, err := canonical.Marshal(receipt)
		return string(encoded), err
	})
	if err != nil {
		return MediaPublicationReceipt{}, err
	}
	return canonical.Decode[MediaPublicationReceipt]([]byte(receiptRaw))
}
