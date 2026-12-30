package processingstore

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"go.kenn.io/docbank/internal/corestore"
)

func deleteEmailAuthorityForVersionsTx(ctx context.Context, tx *sql.Tx, versions []string) error {
	for _, id := range versions {
		retained, err := StringColumnTx(ctx, tx, "retaining email publications", `SELECT operation_id FROM email_document_publications WHERE parent_version_id=$1 UNION SELECT operation_id FROM email_document_relations WHERE child_version_id=$2 ORDER BY operation_id`, id, id)
		if err != nil {
			return err
		}
		if len(retained) != 0 {
			return EmailDocumentRetentionConflict(ctx, tx, retained)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM email_attachments WHERE content_version_id=$1`, id); err != nil {
			return err
		}
	}
	return nil
}

func EmailDocumentRetentionConflict(ctx context.Context, q corestore.MetadataQuerier, operationIDs []string) error {
	commands := make([]string, len(operationIDs))
	for i, id := range operationIDs {
		var mailbox bool
		if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM mailbox_transfer_receipts WHERE document_publication_id=$1)`, id).Scan(&mailbox); err != nil {
			return err
		}
		if mailbox {
			return fmt.Errorf("%w: operation %s is retained by a mailbox import receipt and cannot be released; inspect with docbank email-documents show %s", ErrEmailDocumentConflict, id, id)
		}
		commands[i] = "docbank email-documents show " + id
	}
	return fmt.Errorf("%w: retained by operations %s; inspect with %s; release each receipt with docbank email-documents release <operation-id> --request-digest <request-digest>", ErrEmailDocumentConflict, strings.Join(operationIDs, ", "), strings.Join(commands, "; "))
}
