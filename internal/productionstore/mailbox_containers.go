package productionstore

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"go.kenn.io/docbank/internal/corestore"
)

const MailboxChunkBytes int64 = 64 << 20

const MailboxContainerBytes int64 = 256 << 30

const MailboxMaxChunks = 4096

const mailboxContainerSealed = "sealed"

var ErrMailboxLimit = errors.New("mailbox resource limit exceeded")

var ErrMailboxInvalid = errors.New("invalid mailbox input")

type MailboxContainerRequest struct {
	ID     string `json:"id"`
	Owner  string `json:"owner"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
	Format string `json:"format"`
}

type MailboxChunk struct {
	Index  int    `json:"index"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

type MailboxContainer struct {
	MailboxContainerRequest

	State          string         `json:"state"`
	CreatedAt      string         `json:"created_at"`
	ManifestSHA256 string         `json:"manifest_sha256"`
	Chunks         []MailboxChunk `json:"chunks"`
}

func mailboxText(v string, limit int) bool {
	return len(v) > 0 && len(v) <= limit && utf8.ValidString(v)
}

func mailboxHash(v string) bool {
	if len(v) != 64 {
		return false
	}
	b, e := hex.DecodeString(v)
	return e == nil && hex.EncodeToString(b) == v
}

func validateMailboxContainerRequest(r MailboxContainerRequest) error {
	if !mailboxText(r.ID, 128) || !mailboxText(r.Owner, 256) || !mailboxHash(r.SHA256) || r.Size < 1 || r.Size > MailboxContainerBytes || (r.Format != "mbox" && r.Format != "zip") {
		return ErrMailboxInvalid
	}
	return nil
}

func (s *Productions) mailboxMaxChunksLimit() int {
	if s.MailboxMaxChunks > 0 {
		return s.MailboxMaxChunks
	}
	return MailboxMaxChunks
}

func validateMailboxChunkWithLimit(size int64, ch MailboxChunk, maxChunks int) error {
	if ch.Index < 0 || ch.Index >= maxChunks || int64(ch.Index)*MailboxChunkBytes >= size || ch.Size != min(MailboxChunkBytes, size-int64(ch.Index)*MailboxChunkBytes) || !mailboxHash(ch.SHA256) {
		return ErrMailboxInvalid
	}
	return nil
}

func mailboxManifest(c MailboxContainer) (string, error) {
	return mailboxManifestWithLimit(c, MailboxMaxChunks)
}

func mailboxManifestWithLimit(c MailboxContainer, maxChunks int) (string, error) {
	if err := validateMailboxContainerRequest(c.MailboxContainerRequest); err != nil {
		return "", err
	}
	count := (c.Size + MailboxChunkBytes - 1) / MailboxChunkBytes
	if len(c.Chunks) != int(count) || len(c.Chunks) > maxChunks {
		return "", ErrMailboxInvalid
	}
	for i, ch := range c.Chunks {
		if ch.Index != i || validateMailboxChunkWithLimit(c.Size, ch, maxChunks) != nil {
			return "", ErrMailboxInvalid
		}
	}
	b, err := json.Marshal(struct {
		SHA256 string         `json:"sha256"`
		Size   int64          `json:"size"`
		Chunks []MailboxChunk `json:"chunks"`
	}{c.SHA256, c.Size, c.Chunks})
	if err != nil {
		return "", err
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:]), nil
}

func loadMailboxContainer(ctx context.Context, q corestore.MetadataQuerier, owner, id string, postgres bool) (MailboxContainer, error) {
	return loadMailboxContainerWithLimit(ctx, q, owner, id, postgres, MailboxMaxChunks)
}

func loadMailboxContainerWithLimit(ctx context.Context, q corestore.MetadataQuerier, owner, id string, postgres bool, maxChunks int) (MailboxContainer, error) {
	var c MailboxContainer
	err := q.QueryRowContext(ctx, `SELECT id,owner,sha256,size,format,state,created_at,manifest_sha256 FROM mailbox_containers WHERE id=$1 AND owner=$2`, corestore.StoredString(postgres, id), corestore.StoredString(postgres, owner)).Scan(&c.ID, &c.Owner, &c.SHA256, &c.Size, &c.Format, &c.State, &c.CreatedAt, &c.ManifestSHA256)
	if errors.Is(err, sql.ErrNoRows) {
		return c, corestore.ErrNotFound
	}
	if err != nil {
		return c, err
	}
	if err = validateMailboxContainerRequest(c.MailboxContainerRequest); err != nil {
		return c, err
	}
	if c.State != "uploading" && c.State != mailboxContainerSealed {
		return c, ErrMailboxInvalid
	}
	rows, err := q.QueryContext(ctx, `SELECT chunk_index,blob_hash,size FROM mailbox_chunks WHERE container_id=$1 ORDER BY chunk_index LIMIT $2`, corestore.StoredString(postgres, id), maxChunks+1)
	if err != nil {
		return c, err
	}
	defer func() { _ = rows.Close() }()
	c.Chunks = []MailboxChunk{}
	for rows.Next() {
		var ch MailboxChunk
		if err = rows.Scan(&ch.Index, &ch.SHA256, &ch.Size); err != nil {
			return c, err
		}
		if err = validateMailboxChunkWithLimit(c.Size, ch, maxChunks); err != nil {
			return c, err
		}
		c.Chunks = append(c.Chunks, ch)
	}
	if err = rows.Err(); err != nil {
		return c, err
	}
	if len(c.Chunks) > maxChunks {
		return c, ErrMailboxLimit
	}
	if c.State == mailboxContainerSealed {
		h, e := mailboxManifestWithLimit(c, maxChunks)
		if e != nil || h != c.ManifestSHA256 {
			return c, ErrMailboxInvalid
		}
	}
	return c, nil
}

func mailboxSessionActive(c MailboxContainer) bool {
	t, e := time.Parse(time.RFC3339Nano, c.CreatedAt)
	return e == nil && c.State == "uploading" && corestore.Now().UTC().Before(t.Add(24*time.Hour))
}

func cleanupMailboxContainersTx(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM mailbox_containers WHERE id IN (SELECT id FROM mailbox_containers WHERE state='uploading' AND created_at<=$1 LIMIT 8)`, corestore.Now().UTC().Add(-24*time.Hour).Format(time.RFC3339Nano))
	return err
}

func (s *Productions) CleanupMailboxContainers(ctx context.Context) error {
	return s.WithStorageTx(ctx, func(tx *sql.Tx) error { return cleanupMailboxContainersTx(ctx, tx) })
}

func (s *Productions) BeginMailboxContainer(ctx context.Context, r MailboxContainerRequest) (MailboxContainer, error) {
	if err := validateMailboxContainerRequest(r); err != nil {
		return MailboxContainer{}, err
	}
	var c MailboxContainer
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		if err := cleanupMailboxContainersTx(ctx, tx); err != nil {
			return err
		}
		old, err := loadMailboxContainer(ctx, tx, r.Owner, r.ID, s.PostgresSchema != "")
		if err == nil {
			if old.MailboxContainerRequest != r {
				return corestore.ErrMailboxConflict
			}
			c = old
			return nil
		}
		if !errors.Is(err, corestore.ErrNotFound) {
			return err
		}
		// IDs are globally unique even though reads are scoped by owner.
		// Return a conflict for another owner's ID instead of exposing the
		// SQLite primary-key error from the insert below.
		var idTaken bool
		if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM mailbox_containers WHERE id=$1)`, corestore.StoredString(s.PostgresSchema != "", r.ID)).Scan(&idTaken); err != nil {
			return err
		}
		if idTaken {
			return corestore.ErrMailboxConflict
		}
		// URL normalization strips these, so the upload could not be discarded.
		// Checked only here: reads must still accept stored ones.
		if r.ID == "." || r.ID == ".." {
			return ErrMailboxInvalid
		}
		var all, owned int
		if err = tx.QueryRowContext(ctx, `SELECT count(*),COALESCE(sum(CASE WHEN owner=$1 THEN 1 ELSE 0 END),0) FROM mailbox_containers WHERE state='uploading'`, corestore.StoredString(s.PostgresSchema != "", r.Owner)).Scan(&all, &owned); err != nil {
			return err
		}
		if owned >= 2 {
			ids, err := unfinishedMailboxIDs(ctx, tx, r.Owner, s.PostgresSchema != "")
			if err != nil {
				return err
			}
			quoted := make([]string, len(ids))
			for i, id := range ids {
				quoted[i] = strconv.Quote(id)
			}
			return mailboxQuotaError(fmt.Sprintf("you already have %d unfinished uploads: %s; finish or discard one, or wait for one to expire 24 hours after it started", len(ids), strings.Join(quoted, ", ")))
		}
		if all >= 8 {
			return ErrMailboxLimit
		}
		c = MailboxContainer{MailboxContainerRequest: r, State: "uploading", CreatedAt: corestore.NowRFC3339(), Chunks: []MailboxChunk{}}
		_, err = tx.ExecContext(ctx, `INSERT INTO mailbox_containers(id,owner,sha256,size,format,state,created_at) VALUES($1,$2,$3,$4,$5,'uploading',$6)`, corestore.StoredString(s.PostgresSchema != "", r.ID), corestore.StoredString(s.PostgresSchema != "", r.Owner), r.SHA256, r.Size, r.Format, c.CreatedAt)
		return err
	})
	return c, err
}

func (s *Productions) MailboxContainer(ctx context.Context, owner, id string) (MailboxContainer, error) {
	return loadMailboxContainerWithLimit(ctx, s.DB, owner, id, s.PostgresSchema != "", s.mailboxMaxChunksLimit())
}

func unfinishedMailboxIDs(ctx context.Context, q corestore.MetadataQuerier, owner string, postgres bool) ([]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT id FROM mailbox_containers WHERE owner=$1 AND state='uploading' ORDER BY created_at DESC,id`, corestore.StoredString(postgres, owner))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, errors.Join(rows.Err(), rows.Close())
}

// UnfinishedMailboxContainers lists the owner's uploads that can still be
// finished, newest first.
func (s *Productions) UnfinishedMailboxContainers(ctx context.Context, owner string) ([]MailboxContainer, error) {
	ids, err := unfinishedMailboxIDs(ctx, s.DB, owner, s.PostgresSchema != "")
	if err != nil {
		return nil, err
	}
	out := []MailboxContainer{}
	for _, id := range ids {
		c, err := s.MailboxContainer(ctx, owner, id)
		if errors.Is(err, corestore.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if mailboxSessionActive(c) {
			out = append(out, c)
		}
	}
	return out, nil
}

// PutMailboxChunk records a verified durable blob under the caller's mutation
// lease. It never replaces an accepted index with a different digest.
func (s *Productions) PutMailboxChunk(ctx context.Context, owner, id string, ch MailboxChunk) error {
	maxChunks := s.mailboxMaxChunksLimit()
	return s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		c, err := loadMailboxContainerWithLimit(ctx, tx, owner, id, s.PostgresSchema != "", maxChunks)
		if err != nil {
			return err
		}
		if err = validateMailboxChunkWithLimit(c.Size, ch, maxChunks); err != nil {
			return err
		}
		for _, old := range c.Chunks {
			if old.Index == ch.Index {
				if old == ch && (c.State == mailboxContainerSealed || mailboxSessionActive(c)) {
					return nil
				}
				return corestore.ErrMailboxConflict
			}
		}
		if !mailboxSessionActive(c) {
			return corestore.ErrMailboxConflict
		}
		var size int64
		if err = tx.QueryRowContext(ctx, `SELECT size FROM blobs WHERE hash=$1`, ch.SHA256).Scan(&size); err != nil {
			return err
		}
		if size != ch.Size {
			return corestore.ErrMailboxConflict
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO mailbox_chunks(container_id,chunk_index,blob_hash,size) VALUES($1,$2,$3,$4)`, corestore.StoredString(s.PostgresSchema != "", id), ch.Index, ch.SHA256, ch.Size)
		return err
	})
}

// SealMailboxContainer accepts the full digest/size freshly verified by the
// streaming service under its blob mutation lease, then binds ordered identity.
func (s *Productions) SealMailboxContainer(ctx context.Context, owner, id, verifiedHash string, verifiedSize int64) (MailboxContainer, error) {
	maxChunks := s.mailboxMaxChunksLimit()
	var c MailboxContainer
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		var err error
		c, err = loadMailboxContainerWithLimit(ctx, tx, owner, id, s.PostgresSchema != "", maxChunks)
		if err != nil {
			return err
		}
		if c.SHA256 != verifiedHash || c.Size != verifiedSize {
			return corestore.ErrMailboxConflict
		}
		h, err := mailboxManifestWithLimit(c, maxChunks)
		if err != nil {
			return err
		}
		if c.State == mailboxContainerSealed {
			return nil
		}
		if !mailboxSessionActive(c) {
			return corestore.ErrMailboxConflict
		}
		c.State = mailboxContainerSealed
		c.ManifestSHA256 = h
		_, err = tx.ExecContext(ctx, `UPDATE mailbox_containers SET state='sealed',manifest_sha256=$1 WHERE id=$2`, h, corestore.StoredString(s.PostgresSchema != "", id))
		return err
	})
	return c, err
}

func (s *Productions) AbortMailboxContainer(ctx context.Context, owner, id string) error {
	return s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		c, err := loadMailboxContainer(ctx, tx, owner, id, s.PostgresSchema != "")
		if err != nil {
			return err
		}
		if c.State != "uploading" {
			return fmt.Errorf("%w: sealed source authority cannot be aborted", corestore.ErrMailboxConflict)
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM mailbox_containers WHERE id=$1`, corestore.StoredString(s.PostgresSchema != "", id))
		return err
	})
}
