package corestore

import (
	"context"
	"errors"
	"fmt"
)

const MetadataBatchTagReceiptType = "batch_tag_receipt"

type MetadataBatchTagReceipt struct {
	Type          string `json:"type"`
	OperationID   string `json:"operation_id" db:"operation_id"`
	RequestDigest string `json:"request_digest" db:"request_digest"`
	ReceiptJSON   []byte `json:"receipt_json" format:"byte" db:"receipt_json"`
}

var BatchTagReceiptMetadata = NewMetadataTable(MetadataTable[MetadataBatchTagReceipt]{
	Record: MetadataBatchTagReceipt{Type: MetadataBatchTagReceiptType}, Table: "batch_tag_receipts",
	Suffix: "ORDER BY operation_id", Validate: validateBatchTagMetadataRecord, CheckExport: true})

func validateBatchTagMetadataRecord(record MetadataBatchTagReceipt) error {
	if record.Type != MetadataBatchTagReceiptType {
		return errors.New("invalid batch tag receipt metadata type")
	}
	if err := ValidateUUIDv4(record.OperationID); err != nil {
		return fmt.Errorf("invalid batch tag receipt operation ID: %w", err)
	}
	receipt, err := DecodeBatchTagReceiptV1(record.ReceiptJSON)
	if err != nil {
		return err
	}
	if receipt.OperationID != record.OperationID || receipt.RequestDigest != record.RequestDigest {
		return errors.New("batch tag receipt metadata identity does not match receipt JSON")
	}
	return nil
}

func ValidateBatchTagReceiptMetadataState(ctx context.Context, tx MetadataQuerier) error {
	return BatchTagReceiptMetadata.ValidateRows(ctx, tx)
}
