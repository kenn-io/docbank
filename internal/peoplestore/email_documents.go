package peoplestore

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"path"
	"strings"
	"unicode/utf8"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/bundle"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/vaultrecord"
)

var ErrInvalidEmailDocumentRequest = errors.New("invalid email attachment document request")

// PublishEmailDocuments binds already verified durable part blobs to ordinary
// files. External callers use processing.PublishEmailDocuments to verify bytes
// while holding the blob mutation lease.
func (s *People) PublishEmailDocuments(
	ctx context.Context, request document.EmailDocumentPublicationRequest,
) (document.EmailDocumentPublicationReceipt, error) {
	var result document.EmailDocumentPublicationReceipt
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		var err error
		result, err = s.PublishEmailDocumentsTx(ctx, tx, request)
		return err
	})
	return result, err
}

func (s *People) PublishEmailDocumentsTx(
	ctx context.Context, tx *sql.Tx, request document.EmailDocumentPublicationRequest,
) (document.EmailDocumentPublicationReceipt, error) {
	digest, err := document.EmailDocumentRequestDigest(request)
	if err != nil {
		return document.EmailDocumentPublicationReceipt{}, fmt.Errorf("%w: %w", ErrInvalidEmailDocumentRequest, err)
	}
	var receipt document.EmailDocumentPublicationReceipt
	err = func() error {
		old, err := querystore.LoadEmailDocumentPublication(ctx, tx, request.OperationID)
		replayed, found, err := corestore.ReplayReceipt(old.Receipt, err, old.Receipt.RequestDigest == digest, processingstore.ErrEmailDocumentConflict)
		if err != nil || found {
			receipt = replayed
			return err
		}
		view, parts, err := emailDocumentSource(ctx, tx, request)
		if err != nil {
			return err
		}
		dir, err := corestore.LiveDirTx(ctx, tx, request.DestinationID)
		if err != nil {
			return err
		}
		if dir.Revision != request.DestinationRevision {
			return corestore.ErrStaleRevision
		}
		reuse := map[string]document.EmailDocumentReuse{}
		for _, v := range request.Reuse {
			reuse[v.PartPath] = v
		}
		receipt = document.EmailDocumentPublicationReceipt{
			OperationID: request.OperationID, RequestDigest: digest, CreatedAt: corestore.NowRFC3339(),
			InventoryState: string(view.Evidence.Inventory.State), Relations: []document.EmailDocumentRelation{},
		}
		for i, p := range parts {
			if err := ctx.Err(); err != nil {
				return err
			}
			rel := document.EmailDocumentRelation{
				OperationID: request.OperationID, Order: i + 1, Parent: request.Parent,
				GenerationID: request.GenerationID, AttachmentID: request.AttachmentID,
				PartPath: p.Path, SiblingOrder: p.SiblingOrder, Filename: p.Filename.SafeName,
				Outcome: document.EmailDocumentPartOutcome(p),
			}
			chosen, hasReuse := reuse[p.Path]
			delete(reuse, p.Path)
			if rel.Outcome != "decoded" {
				if hasReuse {
					return processingstore.ErrEmailDocumentConflict
				}
				receipt.Relations = append(receipt.Relations, rel)
				continue
			}
			if hasReuse {
				if err := validateEmailDocumentReuse(ctx, tx, chosen, p); err != nil {
					return err
				}
				rel.Child = new(chosen.Child)
			} else {
				name, err := emailDocumentFilename(p, request.OperationID, i+1)
				if err != nil {
					return err
				}
				created, err := s.CreateFileWithReceiptTx(ctx, tx, dir.ID, name, p.Payload.SHA256, p.Payload.Size, emailDocumentMediaType(p.Media, name))
				if errors.Is(err, corestore.ErrExists) {
					return fmt.Errorf("%w: operation %s cannot create %q because the name already exists; "+
						"use a new operation ID or explicitly reuse the existing child", processingstore.ErrEmailDocumentConflict, request.OperationID, name)
				}
				if err != nil {
					return err
				}
				rel.Child = new(DocumentIdentity(created.Version))
			}
			receipt.Relations = append(receipt.Relations, rel)
		}
		if len(reuse) != 0 {
			return processingstore.ErrEmailDocumentConflict
		}
		return InsertEmailDocumentPublication(ctx, tx, request, receipt)
	}()
	if err != nil {
		return document.EmailDocumentPublicationReceipt{}, err
	}
	return receipt, nil
}

func validateEmailDocumentReuse(ctx context.Context, tx *sql.Tx, chosen document.EmailDocumentReuse, part document.EmailPartV1) error {
	v, err := photostore.EmailVersion(ctx, tx, chosen.Child.VersionID)
	if err != nil {
		return err
	}
	if DocumentIdentity(v) != chosen.Child || v.BlobHash != part.Payload.SHA256 || v.Size != part.Payload.Size {
		return processingstore.ErrEmailDocumentConflict
	}
	node, err := corestore.NodeByIDTx(ctx, tx, v.NodeID)
	if err != nil {
		return err
	}
	if node.Revision != chosen.Revision || node.CurrentVersionID != v.ID || node.TrashedAt != nil {
		return corestore.ErrStaleRevision
	}
	return nil
}

func DocumentIdentity(v corestore.ContentVersion) document.EmailDocumentIdentity {
	return document.EmailDocumentIdentity{NodeID: v.NodeID, VersionID: v.ID, SHA256: v.BlobHash, Size: v.Size}
}

func emailDocumentSource(ctx context.Context, q corestore.MetadataQuerier, r document.EmailDocumentPublicationRequest) (photostore.EmailMetadataView, []document.EmailPartV1, error) {
	v, err := photostore.EmailVersion(ctx, q, r.Parent.VersionID)
	if err != nil {
		return photostore.EmailMetadataView{}, nil, err
	}
	if DocumentIdentity(v) != r.Parent {
		return photostore.EmailMetadataView{}, nil, processingstore.ErrEmailDocumentConflict
	}
	view, err := photostore.LoadEmailMetadataView(ctx, q, v, r.GenerationID)
	if err != nil {
		return view, nil, err
	}
	if view.Attachment.ID != r.AttachmentID {
		return view, nil, processingstore.ErrEmailDocumentConflict
	}
	if view.Evidence.Inventory == nil || len(view.Evidence.Inventory.Parts) > document.EmailDocumentMaxParts {
		return view, nil, ErrEmailPartUnavailable
	}
	parts := document.EmailAttachmentParts(view.Evidence)
	var total int64
	for _, p := range parts {
		if p.Payload != nil {
			if p.Payload.Size < 0 || p.Payload.Size > 128<<20 {
				return view, nil, processingstore.ErrEmailCorrupt
			}
			total += p.Payload.Size
		}
	}
	if total > 256<<20 {
		return view, nil, processingstore.ErrEmailCorrupt
	}
	return view, parts, nil
}

func emailDocumentFilename(p document.EmailPartV1, operation string, order int) (string, error) {
	base, err := document.SafeEmailFilename(p.Filename.SafeName, p.Path)
	if err != nil {
		return "", err
	}
	ext := path.Ext(base)
	if len(ext) > 32 {
		ext = ""
	}
	stem := strings.TrimSuffix(base, ext)
	suffix := fmt.Sprintf("--%s-%04d", operation, order)
	budget := 240 - len(suffix) - len(ext)
	if len(stem) > budget {
		stem = stem[:budget]
		for !utf8.ValidString(stem) {
			stem = stem[:len(stem)-1]
		}
	}
	return vaultrecord.NormalizeName(stem + suffix + ext)
}

func InsertEmailDocumentPublication(ctx context.Context, tx *sql.Tx, request document.EmailDocumentPublicationRequest, receipt document.EmailDocumentPublicationReceipt) error {
	req, err := json.Marshal(request)
	if err != nil {
		return err
	}
	rec, err := json.Marshal(receipt)
	if err != nil {
		return err
	}
	if len(req) > document.EmailDocumentMaxJSONBytes || len(rec) > document.EmailDocumentMaxJSONBytes {
		return ErrInvalidEmailDocumentRequest
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO email_document_publications(operation_id,request_digest,parent_version_id,email_attachment_id,request_json,receipt_json) VALUES($1,$2,$3,$4,$5,$6)`, request.OperationID, receipt.RequestDigest, request.Parent.VersionID, request.AttachmentID, string(req), string(rec)); err != nil {
		return err
	}
	for _, r := range receipt.Relations {
		var child any
		if r.Child != nil {
			child = r.Child.VersionID
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO email_document_relations(operation_id,occurrence_order,child_version_id) VALUES($1,$2,$3)`, request.OperationID, r.Order, child); err != nil {
			return err
		}
	}
	return nil
}

func (s *People) EmailDocumentPublication(ctx context.Context, operationID string) (document.EmailDocumentPublicationReceipt, error) {
	v, err := querystore.LoadEmailDocumentPublication(ctx, s.DB, operationID)
	return v.Receipt, err
}

type mailboxRetentionConflictError string

func (e mailboxRetentionConflictError) Error() string { return string(e) }
func (mailboxRetentionConflictError) Unwrap() error   { return corestore.ErrMailboxConflict }

// RemoveEmailDocumentPublication releases one exact receipt and its references.
// Ordinary child files survive; callers explicitly give up this retry identity.
func (s *People) RemoveEmailDocumentPublication(ctx context.Context, operationID, digest string) error {
	return s.WithStorageTxRetryBegin(ctx, func(tx *sql.Tx) error {
		v, err := querystore.LoadEmailDocumentPublication(ctx, tx, operationID)
		if err != nil {
			return err
		}
		if v.Receipt.RequestDigest != digest {
			return processingstore.ErrEmailDocumentConflict
		}
		var retained bool
		if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM mailbox_transfer_receipts WHERE document_publication_id=$1)`, operationID).Scan(&retained); err != nil {
			return err
		}
		if retained {
			return mailboxRetentionConflictError(fmt.Sprintf("operation %s is retained by a mailbox import receipt and cannot be released", operationID))
		}
		if err = corestore.QueryRows(ctx, tx, `SELECT canonical_json FROM export_documents`, nil, func(rows *sql.Rows) error {
			var raw []byte
			if err := rows.Scan(&raw); err != nil {
				return err
			}
			var reference struct {
				Inventory *bundle.AttachmentInventory `json:"attachment_inventory"`
			}
			if err := json.Unmarshal(raw, &reference); err != nil {
				return fmt.Errorf("reading export attachment reference: %w", err)
			}
			if reference.Inventory != nil && reference.Inventory.OperationID == operationID {
				return bundle.ErrRetained
			}
			return nil
		}); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM email_document_publications WHERE operation_id=$1`, operationID)
		return err
	})
}

// emailDocumentMediaType keeps a specific declared type. A missing or generic
// application/octet-stream label, which many mail programs send for any file,
// gives way to the detected type so the child opens as what it is.
func emailDocumentMediaType(media document.EmailMediaV1, name string) string {
	const generic = "application/octet-stream"
	// Mail programs send CSV and TSV files under many labels, Excel's among
	// them. The name says which it is if the content is plain text, which a
	// workbook is not.
	if media.Detected != nil && *media.Detected == "text/plain" {
		switch strings.ToLower(path.Ext(name)) {
		case ".csv":
			return "text/csv"
		case ".tsv":
			return "text/tab-separated-values"
		}
	}
	if media.Declared != nil && *media.Declared != generic {
		return *media.Declared
	}
	if media.Detected != nil {
		return *media.Detected
	}
	return generic
}
