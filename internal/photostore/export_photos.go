package photostore

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"

	"go.kenn.io/docbank/document/bundle"
	"go.kenn.io/docbank/internal/corestore"
)

const MaxPhotoExportKeywordBytes = 1 << 20

// PhotoKeywordNames bounds the portable snapshot but fingerprints every name,
// including names beyond the export limit, with length framing.
func PhotoKeywordNames(ctx context.Context, q corestore.MetadataQuerier, nodeID int64) ([]string, string, error) {
	names := []string{}
	digest := sha256.New()
	keywordBytes := 0
	err := corestore.QueryRows(ctx, q, `SELECT t.name FROM node_tags nt JOIN tags t ON t.id=nt.tag_id WHERE nt.node_id=$1 ORDER BY t.name,t.id`, []any{nodeID}, func(rows *sql.Rows) error {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		var length [8]byte
		binary.BigEndian.PutUint64(length[:], uint64(len(name)))
		_, _ = digest.Write(length[:])
		_, _ = digest.Write([]byte(name))
		keywordBytes += len(name)
		if keywordBytes > MaxPhotoExportKeywordBytes {
			names = nil
		} else {
			names = append(names, name)
		}
		return nil
	})
	if err == nil && keywordBytes > MaxPhotoExportKeywordBytes {
		err = bundle.ErrLimit
	}
	return names, hex.EncodeToString(digest.Sum(nil)), err
}
