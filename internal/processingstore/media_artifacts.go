package processingstore

import (
	"context"
	"database/sql"

	"go.kenn.io/docbank/internal/canonical"
	"go.kenn.io/docbank/internal/corestore"
)

type MediaInputArtifactRequest struct {
	Operation                                  MediaOperation
	InputID, OccurrenceID, SourceVersionID     string
	VirtualPath, MediaType                     string
	ByteLength                                 int64
	Physical                                   corestore.BlobPhysical
	Kind, Origin, Provider, Language, InputSHA string
}

func (s *Processing) QueueMediaRetry(
	ctx context.Context, op MediaOperation, receipt MediaPublicationReceipt,
) (MediaPublicationReceipt, error) {
	receiptRaw, err := s.WithMediaOperation(ctx, op, func(*sql.Tx) (string, error) {
		encoded, err := canonical.Marshal(receipt)
		return string(encoded), err
	})
	if err != nil {
		return MediaPublicationReceipt{}, err
	}
	return canonical.Decode[MediaPublicationReceipt]([]byte(receiptRaw))
}
