package productionstore

import (
	"context"
	"database/sql"
	"fmt"
	"reflect"

	"go.kenn.io/docbank/document/bundle"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
)

// ExportMailboxCollectionMembers resolves the completed import's exact receipts
// in one read snapshot. Later heads and collection edits cannot replace them.
func (s *Productions) ExportMailboxCollectionMembers(ctx context.Context, owner, collection string) ([]bundle.Member, error) {
	if owner == "" || corestore.ValidateUUIDv4(collection) != nil {
		return nil, bundle.ErrConflict
	}
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	collectionSQL := "json_extract(job_json,'$.collection_id')"
	if s.PostgresSchema != "" {
		collectionSQL = "(query_json::jsonb ->> 'collection_id')"
	}
	ids, err := processingstore.PageMetadataKeys(ctx, tx, `SELECT id FROM mailbox_jobs WHERE owner=$1 AND `+collectionSQL+`=$2 ORDER BY id LIMIT 2`, corestore.StoredString(s.PostgresSchema != "", owner), collection)
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, corestore.ErrNotFound
	}
	if len(ids) != 1 {
		return nil, bundle.ErrConflict
	}
	j, err := loadMailboxJob(ctx, tx, owner, ids[0], s.PostgresSchema != "")
	if err != nil {
		return nil, err
	}
	if j.State != "complete" || j.CollectionID != collection {
		return nil, bundle.ErrConflict
	}
	if j.Checkpoint > bundle.MaxMembers {
		return nil, bundle.ErrLimit
	}
	settings, err := j.Settings.Canonical()
	if err != nil {
		return nil, err
	}
	var members []bundle.Member
	var after int64
	for {
		rows, err := mailboxOccurrences(ctx, tx, j.ID, after, 100, s.PostgresSchema != "")
		if err != nil {
			return nil, err
		}
		for _, o := range rows {
			if o.Ordinal != after+1 || o.Target == nil || o.Outcome != "imported" || len(members) >= bundle.MaxMembers {
				return nil, bundle.ErrConflict
			}
			r, err := loadMailboxTransferReceipt(ctx, tx, o.ReceiptID)
			if err != nil {
				return nil, err
			}
			if r.Target != *o.Target || r.Location == nil || !reflect.DeepEqual(*r.Location, o.Location) || r.Request.ArchiveID != "mailbox:"+collection || r.Request.Reference != fmt.Sprintf("%d:%d", o.Location.EntryIndex, o.Location.Sequence) || r.Request.Settings != settings || r.Request.DestinationID != j.Settings.DestinationID {
				return nil, bundle.ErrConflict
			}
			m := o.Target
			members = append(members, bundle.Member{NodeID: m.NodeID, VersionID: m.VersionID, SHA256: m.SHA256, Size: m.Size})
			after = o.Ordinal
		}
		if len(rows) < 100 {
			break
		}
	}
	if after != j.Checkpoint || int64(len(members)) != j.Imported {
		return nil, bundle.ErrConflict
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return members, nil
}
