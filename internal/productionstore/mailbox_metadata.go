package productionstore

import (
	"context"
	"database/sql"
	"errors"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/querystore"
)

type metadataMailboxContainer struct {
	Type      string           `json:"type"`
	Container MailboxContainer `json:"container"`
}

func validateRetainedMailboxContainer(ctx context.Context, q corestore.MetadataQuerier, c MailboxContainer) error {
	h, err := mailboxManifest(c)
	if err != nil {
		return err
	}
	if c.State != mailboxContainerSealed || c.ManifestSHA256 != h {
		return ErrMailboxInvalid
	}
	if err = corestore.CheckMetadataTime("mailbox container created_at", c.CreatedAt); err != nil {
		return err
	}
	for _, ch := range c.Chunks {
		var size int64
		if err = q.QueryRowContext(ctx, `SELECT size FROM blobs WHERE hash=$1`, ch.SHA256).Scan(&size); err != nil {
			return err
		}
		if size != ch.Size {
			return ErrMailboxInvalid
		}
	}
	return nil
}
func ExportMailboxMetadata(ctx context.Context, q corestore.MetadataQuerier, write corestore.MetadataWrite, postgres bool) error {
	after := ""
	for {
		var id, owner string
		err := q.QueryRowContext(ctx, `SELECT id,owner FROM mailbox_containers WHERE id>$1 ORDER BY id LIMIT 1`, corestore.StoredString(postgres, after)).Scan(&id, &owner)
		if errors.Is(err, sql.ErrNoRows) {
			return exportMailboxTransfers(ctx, q, write, postgres)
		}
		if err != nil {
			return err
		}
		c, err := loadMailboxContainer(ctx, q, owner, id, postgres)
		if err != nil {
			return err
		}
		after = id
		if c.State == "uploading" {
			continue // Valid transient uploads are not portable authority.
		}
		if err = validateRetainedMailboxContainer(ctx, q, c); err != nil {
			return err
		}
		if err = write(metadataMailboxContainer{Type: "mailbox_container", Container: c}); err != nil {
			return err
		}
	}
}

// MailboxMetadataTables registers the mailbox records for import. Their keyset
// exporters stay in ExportMailboxMetadata and exportMailboxJobs.
var MailboxMetadataTables = []corestore.MetadataRecordCodec{
	corestore.NewMetadataTable(corestore.MetadataTable[metadataMailboxJob]{Record: metadataMailboxJob{Type: "mailbox_job"}, Table: "mailbox_jobs",
		Insert: func(ctx context.Context, tx *sql.Tx, r metadataMailboxJob, postgres bool) error {
			return SaveMailboxJob(ctx, tx, r.Job, true, postgres)
		}}),
	corestore.NewMetadataTable(corestore.MetadataTable[metadataMailboxOccurrence]{
		Record: metadataMailboxOccurrence{Type: "mailbox_occurrence"}, Table: "mailbox_occurrences",
		Insert: func(ctx context.Context, tx *sql.Tx, r metadataMailboxOccurrence, postgres bool) error {
			return insertMailboxOccurrence(ctx, tx, r.Occurrence, postgres)
		}}),
	corestore.NewMetadataTable(corestore.MetadataTable[metadataMailboxArchive]{Record: metadataMailboxArchive{Type: "mailbox_archive"},
		Table: "mailbox_archives", Insert: importMailboxArchive}),
	corestore.NewMetadataTable(corestore.MetadataTable[metadataMailboxTransfer]{
		Record: metadataMailboxTransfer{Type: "mailbox_transfer_receipt"}, Table: "mailbox_transfer_receipts",
		Insert: func(ctx context.Context, tx *sql.Tx, r metadataMailboxTransfer, postgres bool) error {
			return insertMailboxTransferReceipt(ctx, tx, r.Receipt, postgres)
		}}),
	corestore.NewMetadataTable(corestore.MetadataTable[metadataMailboxContainer]{Record: metadataMailboxContainer{Type: "mailbox_container"},
		Table: "mailbox_containers", Insert: importMailboxContainer}),
}

func importMailboxArchive(ctx context.Context, tx *sql.Tx, r metadataMailboxArchive, postgres bool) error {
	a := r.Archive
	if !mailboxText(a.ID, 128) || !mailboxText(a.Owner, 256) || !mailboxText(a.Description, 1024) {
		return ErrMailboxInvalid
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO mailbox_archives(id,owner,description) VALUES($1,$2,$3)`, corestore.StoredString(postgres, a.ID), corestore.StoredString(postgres, a.Owner), corestore.StoredString(postgres, a.Description))
	return err
}

func importMailboxContainer(ctx context.Context, tx *sql.Tx, r metadataMailboxContainer, postgres bool) error {
	c := r.Container
	if err := validateRetainedMailboxContainer(ctx, tx, c); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO mailbox_containers(id,owner,sha256,size,format,state,created_at,manifest_sha256) VALUES($1,$2,$3,$4,$5,$6,$7,$8)`, corestore.StoredString(postgres, c.ID), corestore.StoredString(postgres, c.Owner), c.SHA256, c.Size, c.Format, c.State, c.CreatedAt, c.ManifestSHA256); err != nil {
		return err
	}
	for _, ch := range c.Chunks {
		if _, err := tx.ExecContext(ctx, `INSERT INTO mailbox_chunks(container_id,chunk_index,blob_hash,size) VALUES($1,$2,$3,$4)`, corestore.StoredString(postgres, c.ID), ch.Index, ch.SHA256, ch.Size); err != nil {
			return err
		}
	}
	return nil
}

type metadataMailboxArchive struct {
	Type    string         `json:"type"`
	Archive MailboxArchive `json:"archive"`
}
type metadataMailboxTransfer struct {
	Type    string                 `json:"type"`
	Receipt MailboxTransferReceipt `json:"receipt"`
}

func exportMailboxTransfers(ctx context.Context, q corestore.MetadataQuerier, write corestore.MetadataWrite, postgres bool) error {
	after := ""
	for {
		var a MailboxArchive
		err := q.QueryRowContext(ctx, `SELECT id,owner,description FROM mailbox_archives WHERE id>$1 ORDER BY id LIMIT 1`, corestore.StoredString(postgres, after)).Scan(&a.ID, &a.Owner, &a.Description)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return err
		}
		if !mailboxText(a.ID, 128) || !mailboxText(a.Owner, 256) || !mailboxText(a.Description, 1024) {
			return ErrMailboxInvalid
		}
		if err = write(metadataMailboxArchive{Type: "mailbox_archive", Archive: a}); err != nil {
			return err
		}
		after = a.ID
	}
	after = ""
	for {
		var id string
		err := q.QueryRowContext(ctx, `SELECT id FROM mailbox_transfer_receipts WHERE id>$1 ORDER BY id LIMIT 1`, after).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return exportMailboxJobs(ctx, q, write, postgres)
		}
		if err != nil {
			return err
		}
		r, err := loadMailboxTransferReceipt(ctx, q, id)
		if err != nil {
			return err
		}
		v, err := photostore.EmailVersion(ctx, q, r.Target.VersionID)
		if err != nil {
			return err
		}
		if peoplestore.DocumentIdentity(v) != r.Target {
			return ErrMailboxInvalid
		}
		p, err := querystore.LoadEmailDocumentPublication(ctx, q, r.DocumentPublicationID)
		if err != nil {
			return err
		}
		if p.Request.Parent != r.Target || p.Request.AttachmentID != r.EmailAttachmentID {
			return ErrMailboxInvalid
		}
		if err = write(metadataMailboxTransfer{Type: "mailbox_transfer_receipt", Receipt: r}); err != nil {
			return err
		}
		after = id
	}
}
