package peoplestore

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"errors"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/querystore"
	"reflect"
)

type MetadataEmailDocumentPublication struct {
	Type    string                                   `json:"type"`
	Request document.EmailDocumentPublicationRequest `json:"request"`
	Receipt document.EmailDocumentPublicationReceipt `json:"receipt"`
}

// EmailDocumentPublicationMetadata decodes through the email document codec,
// whose byte, depth and integer budgets DecodeMetadataRecord lacks.
var EmailDocumentPublicationMetadata = corestore.NewMetadataTable(corestore.MetadataTable[MetadataEmailDocumentPublication]{
	Record: MetadataEmailDocumentPublication{Type: "email_document_publication"},
	Table:  "email_document_publications",
	Decode: func(raw jsontext.Value, v *MetadataEmailDocumentPublication) error {
		return document.UnmarshalEmailDocumentJSON(raw, v)
	},
	Validate: func(v MetadataEmailDocumentPublication) error {
		return document.ValidateEmailDocumentReceipt(v.Receipt)
	},
	Insert: func(ctx context.Context, tx *sql.Tx, v MetadataEmailDocumentPublication, postgres bool) error {
		return InsertEmailDocumentPublication(ctx, tx, v.Request, v.Receipt)
	}})

func ExportEmailDocumentMetadata(ctx context.Context, q corestore.MetadataQuerier, write corestore.MetadataWrite) error {
	// Page keys so each receipt stays bounded without loading all publications.
	after := ""
	for {
		var id string
		err := q.QueryRowContext(ctx, `SELECT operation_id FROM email_document_publications WHERE operation_id>$1 ORDER BY operation_id LIMIT 1`, after).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		v, err := querystore.LoadEmailDocumentPublication(ctx, q, id)
		if err != nil {
			return err
		}
		if err = ValidateEmailDocumentPublication(ctx, q, v); err != nil {
			return err
		}
		if err = write(MetadataEmailDocumentPublication{Type: "email_document_publication", Request: v.Request, Receipt: v.Receipt}); err != nil {
			return err
		}
		after = id
	}
}
func ValidateEmailDocumentPublication(ctx context.Context, q corestore.MetadataQuerier, v querystore.EmailDocumentPublicationRecord) error {
	digest, err := document.EmailDocumentRequestDigest(v.Request)
	if err != nil {
		return err
	}
	if digest != v.Receipt.RequestDigest || v.Receipt.OperationID != v.Request.OperationID {
		return processingstore.ErrEmailCorrupt
	}
	if err = corestore.CheckMetadataTime("email document publication created_at", v.Receipt.CreatedAt); err != nil {
		return err
	}
	view, parts, err := emailDocumentSource(ctx, q, v.Request)
	if err != nil {
		return err
	}
	if len(parts) != len(v.Receipt.Relations) || v.Receipt.InventoryState != string(view.Evidence.Inventory.State) {
		return processingstore.ErrEmailCorrupt
	}
	reuse := map[string]document.EmailDocumentReuse{}
	for _, r := range v.Request.Reuse {
		reuse[r.PartPath] = r
	}
	for i, p := range parts {
		r := v.Receipt.Relations[i]
		expected := document.EmailDocumentRelation{OperationID: v.Request.OperationID, Order: i + 1, Parent: v.Request.Parent, GenerationID: v.Request.GenerationID, AttachmentID: v.Request.AttachmentID, PartPath: p.Path, SiblingOrder: p.SiblingOrder, Filename: p.Filename.SafeName, Outcome: document.EmailDocumentPartOutcome(p), Child: r.Child}
		if !reflect.DeepEqual(r, expected) || (r.Child != nil) != (r.Outcome == "decoded") {
			return processingstore.ErrEmailCorrupt
		}
		if r.Child != nil {
			if err = document.ValidateEmailDocumentIdentity(*r.Child); err != nil {
				return err
			}
			child, err := photostore.EmailVersion(ctx, q, r.Child.VersionID)
			if err != nil {
				return err
			}
			if DocumentIdentity(child) != *r.Child || child.BlobHash != p.Payload.SHA256 || child.Size != p.Payload.Size {
				return processingstore.ErrEmailCorrupt
			}
			if chosen, ok := reuse[p.Path]; ok {
				if chosen.Child != *r.Child {
					return processingstore.ErrEmailCorrupt
				}
				delete(reuse, p.Path)
			}
		}
		var linked sql.NullString
		if err = q.QueryRowContext(ctx, `SELECT child_version_id FROM email_document_relations WHERE operation_id=$1 AND occurrence_order=$2`, r.OperationID, r.Order).Scan(&linked); err != nil {
			return err
		}
		if linked.Valid != (r.Child != nil) || (r.Child != nil && linked.String != r.Child.VersionID) {
			return processingstore.ErrEmailCorrupt
		}
	}
	if len(reuse) != 0 {
		return processingstore.ErrEmailCorrupt
	}
	var count int
	if err = q.QueryRowContext(ctx, `SELECT count(*) FROM email_document_relations WHERE operation_id=$1`, v.Request.OperationID).Scan(&count); err != nil {
		return err
	}
	if count != len(parts) {
		return processingstore.ErrEmailCorrupt
	}
	return nil
}
