package querystore

import (
	"context"
	"database/sql"
	"errors"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
)

type EmailDocumentPublicationRecord struct {
	Request document.EmailDocumentPublicationRequest
	Receipt document.EmailDocumentPublicationReceipt
}

func LoadEmailDocumentPublication(ctx context.Context, q corestore.MetadataQuerier, id string) (EmailDocumentPublicationRecord, error) {
	var v EmailDocumentPublicationRecord
	var request, receipt []byte
	var digest, parent, attachment string
	err := q.QueryRowContext(ctx, `SELECT request_digest,parent_version_id,email_attachment_id,request_json,receipt_json FROM email_document_publications WHERE operation_id=$1`, id).Scan(&digest, &parent, &attachment, &request, &receipt)
	if errors.Is(err, sql.ErrNoRows) {
		return v, corestore.ErrNotFound
	}
	if err != nil {
		return v, err
	}
	if len(request) > document.EmailDocumentMaxJSONBytes || len(receipt) > document.EmailDocumentMaxJSONBytes {
		return v, processingstore.ErrEmailCorrupt
	}
	if err = document.UnmarshalEmailDocumentJSON(request, &v.Request); err != nil {
		return v, err
	}
	if err = document.UnmarshalEmailDocumentJSON(receipt, &v.Receipt); err != nil {
		return v, err
	}
	if err = document.ValidateEmailDocumentReceipt(v.Receipt); err != nil {
		return v, err
	}
	want, err := document.EmailDocumentRequestDigest(v.Request)
	if err != nil {
		return v, err
	}
	if v.Request.OperationID != id || v.Receipt.OperationID != id || want != digest || v.Receipt.RequestDigest != digest || parent != v.Request.Parent.VersionID || attachment != v.Request.AttachmentID || len(v.Receipt.Relations) > document.EmailDocumentMaxParts {
		return v, processingstore.ErrEmailCorrupt
	}
	return v, nil
}
