package productionstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/bundle"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/querystore"
)

const exportInventoryComplete = "complete"

func resolveExportDocumentRows(ctx context.Context, q corestore.MetadataQuerier, member bundle.Member, policies []bundle.RolePolicy, selected string, paths map[int64]string, write func(bundle.Document) error) error {
	var attachments []bundle.RolePolicy
	for _, p := range policies {
		if p.Role == "attachment_original" || p.Role == "attachment_pdf" {
			attachments = append(attachments, p)
		}
	}
	var publication querystore.EmailDocumentPublicationRecord
	var inventory *bundle.AttachmentInventory
	if len(attachments) > 0 {
		var err error
		publication, err = exportAttachmentPublication(ctx, q, member.VersionID, selected)
		if selected != "" && errors.Is(err, corestore.ErrNotFound) {
			return bundle.ErrConflict
		}
		if err != nil && !errors.Is(err, corestore.ErrNotFound) {
			return err
		}
		if errors.Is(err, corestore.ErrNotFound) {
			inventory = &bundle.AttachmentInventory{State: processingstore.MediaCoverageUnavailable}
		} else {
			if err = peoplestore.ValidateEmailDocumentPublication(ctx, q, publication); err != nil {
				return err
			}
			p, r := publication.Request, publication.Receipt
			if p.Parent != (document.EmailDocumentIdentity{NodeID: member.NodeID, VersionID: member.VersionID, SHA256: member.SHA256, Size: member.Size}) {
				return bundle.ErrConflict
			}
			inventory = &bundle.AttachmentInventory{OperationID: p.OperationID, RequestDigest: r.RequestDigest, GenerationID: p.GenerationID, AttachmentID: p.AttachmentID, State: r.InventoryState, Total: len(r.Relations)}
		}
		if inventory.State != exportInventoryComplete {
			for _, policy := range attachments {
				if !policy.AllowUnavailable {
					return fmt.Errorf("%w: attachment inventory for %d/%s is %s", bundle.ErrUnavailable, member.NodeID, member.VersionID, inventory.State)
				}
			}
		}
	} else if selected != "" {
		return bundle.ErrConflict
	}
	// The selected attachment inventory also binds the parent's body PDF.
	parent, err := resolveExportDocument(ctx, q, member, policies, publication.Request.GenerationID, paths)
	if err != nil {
		return err
	}
	parent.Inventory = inventory
	if err = write(parent); err != nil {
		return err
	}
	for _, relation := range publication.Receipt.Relations {
		d := bundle.Document{Member: parent.Member, Name: parent.Name, Path: parent.Path, MediaType: parent.MediaType, Attachment: new(relation), Roles: []bundle.Role{}}
		for _, policy := range attachments {
			role := bundle.Role{Role: policy.Role, Status: processingstore.MediaCoverageUnavailable, Reason: relation.Outcome}
			if relation.Child != nil {
				child, e := photostore.EmailVersion(ctx, q, relation.Child.VersionID)
				if e != nil {
					return e
				}
				if peoplestore.DocumentIdentity(child) != *relation.Child {
					return bundle.ErrConflict
				}
				base := fmt.Sprintf("documents/%d/%s/attachments/%04d/", parent.NodeID, parent.VersionID, relation.Order)
				if policy.Role == "attachment_original" {
					role = bundle.Role{Role: policy.Role, Status: RoleAvailable, Path: base + "original", SHA256: child.BlobHash, Size: child.Size, MediaType: child.MimeType}
				} else {
					role, e = resolveExportEmailPDF(ctx, q, child.ID, "", policy, base)
					if e != nil && !errors.Is(e, corestore.ErrNotFound) && !errors.Is(e, sql.ErrNoRows) {
						return e
					}
					if e != nil {
						role = bundle.Role{Status: processingstore.MediaCoverageUnavailable, Reason: "No qualified retained email PDF for this child and recipe."}
					}
					role.Role = policy.Role
				}
			}
			if role.Status == processingstore.MediaCoverageUnavailable && !policy.AllowUnavailable {
				return fmt.Errorf("%w: %s for %d/%s part %s: %s", bundle.ErrUnavailable, policy.Role, parent.NodeID, parent.VersionID, relation.PartPath, role.Reason)
			}
			d.Roles = append(d.Roles, role)
		}
		if err = write(d); err != nil {
			return err
		}
	}
	return nil
}

func exportAttachmentPublication(ctx context.Context, q corestore.MetadataQuerier, version, selected string) (querystore.EmailDocumentPublicationRecord, error) {
	if selected == "" {
		rows, err := q.QueryContext(ctx, `SELECT operation_id FROM email_document_publications WHERE parent_version_id=$1 ORDER BY operation_id LIMIT 2`, version)
		if err != nil {
			return querystore.EmailDocumentPublicationRecord{}, err
		}
		defer func() { _ = rows.Close() }()
		var ids []string
		for rows.Next() {
			var id string
			if err = rows.Scan(&id); err != nil {
				break
			}
			ids = append(ids, id)
		}
		err = errors.Join(err, rows.Err(), rows.Close())
		if err != nil {
			return querystore.EmailDocumentPublicationRecord{}, err
		}
		if len(ids) == 0 {
			return querystore.EmailDocumentPublicationRecord{}, corestore.ErrNotFound
		}
		if len(ids) != 1 {
			return querystore.EmailDocumentPublicationRecord{}, fmt.Errorf("%w: select an attachment publication for %s", bundle.ErrConflict, version)
		}
		selected = ids[0]
	}
	p, err := querystore.LoadEmailDocumentPublication(ctx, q, selected)
	if err == nil && p.Request.Parent.VersionID != version {
		return p, bundle.ErrConflict
	}
	return p, err
}

func validateExportAttachmentAuthority(ctx context.Context, q corestore.MetadataQuerier, d bundle.Document) error {
	if d.Inventory == nil && d.Attachment == nil {
		return nil
	}
	var id string
	if d.Inventory != nil {
		id = d.Inventory.OperationID
	} else {
		id = d.Attachment.OperationID
	}
	if id == "" {
		return nil
	}
	p, err := querystore.LoadEmailDocumentPublication(ctx, q, id)
	if err != nil {
		return err
	}
	if p.Request.Parent != (document.EmailDocumentIdentity{NodeID: d.NodeID, VersionID: d.VersionID, SHA256: d.SHA256, Size: d.Size}) {
		return bundle.ErrConflict
	}
	if d.Inventory != nil {
		i := d.Inventory
		if i.Total != len(p.Receipt.Relations) || i.State != p.Receipt.InventoryState || i.RequestDigest != p.Receipt.RequestDigest || i.GenerationID != p.Request.GenerationID || i.AttachmentID != p.Request.AttachmentID {
			return bundle.ErrConflict
		}
	} else {
		r := d.Attachment
		if r.Order < 1 || r.Order > len(p.Receipt.Relations) || !reflect.DeepEqual(*r, p.Receipt.Relations[r.Order-1]) {
			return bundle.ErrConflict
		}
	}
	return nil
}
