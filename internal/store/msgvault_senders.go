package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.kenn.io/docbank/document"
)

// MsgvaultOccurrence identifies one message, not a hash-wide sender or thread.
// The archive supplies an opaque message reference rather than a network ID.
type MsgvaultOccurrence struct {
	NodeID                                     int64
	VersionID, BlobHash, ArchiveID, MessageRef string
}

// MsgvaultSender is source evidence, never an operator assertion. Revision is
// zero for an insertion and the observed source revision for a replacement.
type MsgvaultSender struct {
	Kind, Value, SentAt string
	Revision            int64
}

type metadataMsgvaultSender struct {
	Type       string `json:"type"`
	VersionID  string `json:"content_version_id" db:"content_version_id"`
	ArchiveID  string `json:"archive_id" db:"archive_id"`
	MessageRef string `json:"message_ref" db:"message_ref"`
	SentAt     string `json:"sent_at" db:"sent_at"`
	Kind       string `json:"sender_kind" db:"sender_kind"`
	Value      string `json:"sender_value" db:"sender_value"`
	Revision   int64  `json:"revision" db:"revision"`
}

var msgvaultSenderMetadata = newMetadataTable(metadataTable[metadataMsgvaultSender]{
	record: metadataMsgvaultSender{Type: "msgvault_sender"}, table: "msgvault_senders",
	suffix: "ORDER BY content_version_id,archive_id,message_ref", checkExport: true,
	validate: func(r metadataMsgvaultSender) error {
		if validateUUIDv4(r.VersionID) != nil || validateCatalogSHA256(r.ArchiveID, "archive") != nil || validateCatalogSHA256(r.MessageRef, "message") != nil || r.Revision < 1 {
			return ErrInvalidPerson
		}
		_, err := r.actor()
		return err
	},
})

func (r metadataMsgvaultSender) actor() (DocumentPeopleActor, error) {
	a := DocumentPeopleActor{Role: "sender", EvidenceKind: "msgvault_sender", DisplayName: "Msgvault sender"}
	// Keep provider identifiers, raw addresses and archive IDs out of evidence IDs.
	a.EvidenceID = fmt.Sprintf("%x", sha256.Sum256([]byte(r.ArchiveID+":"+r.MessageRef)))
	if r.SentAt != "" {
		sent, err := time.Parse(time.RFC3339Nano, r.SentAt)
		if err != nil || sent.Year() < 1 || sent.UTC().Format(time.RFC3339Nano) != r.SentAt {
			return a, ErrInvalidPerson
		}
		a.AxisKey = sent.UTC().Format("2006-01-02T15:04:05.000000000")
	}
	switch r.Kind {
	case "vcard_uid":
		key, err := document.ExternalPersonActorKey("msgvault", r.ArchiveID, r.Value)
		if err != nil || strings.TrimSpace(r.Value) != r.Value {
			return a, ErrInvalidPerson
		}
		a.ActorKey = key
		a.Address = r.Value
	case "email", "phone", "handle":
		identity, err := document.NormalizePersonIdentity(document.PersonIdentityKind(r.Kind), r.Value)
		if err != nil {
			return a, ErrInvalidPerson
		}
		a.ActorKey, err = document.ActorKey(identity)
		if err != nil {
			return a, ErrInvalidPerson
		}
		a.Address = r.Value
	case "withdrawn":
		if r.Value != "" {
			return a, ErrInvalidPerson
		}
	default:
		return a, ErrInvalidPerson
	}
	return a, nil
}

// MsgvaultSenderRevision checks an exact, live upload receipt. Without a sender
// this is an authenticated probe; no message identity has to cross the wire
// before the client knows the server supports this contract and owns the bytes.
func (s *Store) MsgvaultSenderRevision(ctx context.Context, o MsgvaultOccurrence, sender *MsgvaultSender) (int64, error) {
	if o.NodeID <= 0 || validateUUIDv4(o.VersionID) != nil || validateCatalogSHA256(o.BlobHash, "blob") != nil ||
		validateCatalogSHA256(o.ArchiveID, "archive") != nil || validateCatalogSHA256(o.MessageRef, "message") != nil {
		return 0, ErrInvalidPerson
	}
	var rev int64
	run := s.withLogicalTx
	if sender == nil {
		run = s.withReadTx
	}
	err := run(ctx, func(tx *sql.Tx) error {
		node, err := liveFileTx(ctx, tx, o.NodeID)
		if err != nil {
			return err
		}
		if node.CurrentVersionID != o.VersionID || node.BlobHash != o.BlobHash {
			return ErrStaleRevision
		}
		var uploaded bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM provenance_version_bindings b
   JOIN provenance p ON p.identity=b.provenance_identity JOIN ingests i ON i.id=p.ingest_id
   WHERE b.content_version_id=$1 AND p.node_id=$2 AND i.source_kind='upload')`, o.VersionID, o.NodeID).Scan(&uploaded); err != nil {
			return err
		}
		if !uploaded {
			return ErrNotFound
		}
		var previous MsgvaultSender
		err = tx.QueryRowContext(ctx, `SELECT sender_kind,sender_value,sent_at,revision FROM msgvault_senders
   WHERE content_version_id=$1 AND archive_id=$2 AND message_ref=$3`, o.VersionID, o.ArchiveID, o.MessageRef).
			Scan(&previous.Kind, &previous.Value, &previous.SentAt, &previous.Revision)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		rev = previous.Revision
		if sender == nil {
			return nil
		}
		claim := metadataMsgvaultSender{Type: "msgvault_sender", VersionID: o.VersionID, ArchiveID: o.ArchiveID, MessageRef: o.MessageRef,
			SentAt: sender.SentAt, Kind: sender.Kind, Value: sender.Value, Revision: rev + 1}
		if _, err := claim.actor(); err != nil {
			return err
		}
		if sender.Revision < 0 {
			return ErrInvalidPerson
		}
		if (previous.Kind == sender.Kind && previous.Value == sender.Value && previous.SentAt == sender.SentAt) || (rev == 0 && sender.Kind == "withdrawn") {
			return nil
		}
		if sender.Revision != rev {
			return ErrStaleRevision
		}
		if rev == 0 {
			var count int
			if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM msgvault_senders WHERE content_version_id=$1`, o.VersionID).Scan(&count); err != nil {
				return err
			}
			if count >= document.MaxPersonEdgesPerVersion {
				return ErrInvalidPerson
			}
		}
		result, err := tx.ExecContext(ctx, `INSERT INTO msgvault_senders(content_version_id,archive_id,message_ref,sent_at,sender_kind,sender_value,revision)
   VALUES($1,$2,$3,$4,$5,$6,$7) ON CONFLICT(content_version_id,archive_id,message_ref)
   DO UPDATE SET sent_at=excluded.sent_at,sender_kind=excluded.sender_kind,sender_value=excluded.sender_value,revision=excluded.revision
   WHERE msgvault_senders.revision=$8`, o.VersionID, o.ArchiveID, o.MessageRef, claim.SentAt, claim.Kind, claim.Value, claim.Revision, rev)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrStaleRevision
		}
		rev = claim.Revision
		return invalidateDocumentPeopleForVersionsTx(ctx, tx, []string{o.VersionID})
	})
	if err != nil {
		return 0, err
	}
	return rev, nil
}

// Source revisions are monotonic, including withdrawals. Invalidate only this
// version, not every person binding in the vault, and fence in-flight rebuilds.
func msgvaultSenderRevisionTx(ctx context.Context, tx *sql.Tx, versionID string) (int64, error) {
	var revision int64
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(revision),0) FROM msgvault_senders WHERE content_version_id=$1`, versionID).Scan(&revision)
	return revision, err
}

type msgvaultClaims struct {
	actors []DocumentPeopleActor
	uids   map[string]metadataMsgvaultSender
}

// Use the indexed archive and UID lookup, including retired UID aliases. The
// hashed external actor key alone cannot be reversed to query this tuple.
func (c msgvaultClaims) bindings(ctx context.Context, tx *sql.Tx, key string) ([]Person, error) {
	r, ok := c.uids[key]
	if !ok {
		return peopleBoundToActorKeyTx(ctx, tx, key)
	}
	resolution, err := resolvePersonUIDTx(ctx, tx, "msgvault", r.ArchiveID, r.Value)
	if errors.Is(err, ErrNotFound) {
		var unlinked bool
		err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM person_external_identities
 WHERE system='msgvault' AND archive_id=$1 AND uid=$2 AND uid_state='unlinked')`, r.ArchiveID, r.Value).Scan(&unlinked)
		if err != nil || !unlinked {
			return nil, err
		}
		return []Person{{State: personStateRetired}}, nil
	}
	if err != nil {
		return nil, err
	}
	person, _, err := personByIDTx(ctx, tx, resolution.PersonID)
	if err != nil {
		return nil, err
	}
	return []Person{person}, nil
}

func msgvaultSenderClaimsTx(ctx context.Context, tx *sql.Tx, versionID string) (msgvaultClaims, error) {
	claims := msgvaultClaims{uids: make(map[string]metadataMsgvaultSender)}

	rows, err := tx.QueryContext(ctx, `SELECT archive_id,message_ref,sent_at,sender_kind,sender_value FROM msgvault_senders
 WHERE content_version_id=$1 AND sender_kind<>'withdrawn' ORDER BY archive_id,message_ref LIMIT $2`, versionID, document.MaxPersonEdgesPerVersion+1)
	if err != nil {
		return claims, err
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		if len(claims.actors) >= document.MaxPersonEdgesPerVersion {
			return claims, ErrPeopleInputsTooLarge
		}
		var r metadataMsgvaultSender
		if err := rows.Scan(&r.ArchiveID, &r.MessageRef, &r.SentAt, &r.Kind, &r.Value); err != nil {
			return claims, err
		}
		actor, err := r.actor()
		if err != nil {
			return claims, err
		}
		claims.actors = append(claims.actors, actor)
		if r.Kind == "vcard_uid" {
			claims.uids[actor.ActorKey] = r
		}
	}
	return claims, rows.Err()
}

func requireNoMsgvaultSenders(ctx context.Context, q metadataQuerier) error {
	var present bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM msgvault_senders)`).Scan(&present); err != nil {
		return err
	}
	if present {
		return fmt.Errorf("mirrored sender claims cannot coexist with audit authority: %w", ErrAuditMutationUnsupported)
	}
	return nil
}

// Restores must enforce the same provenance and cardinality as live writes.
// Keep historical versions valid after the node advances or moves to trash.
func validateMsgvaultSenderState(ctx context.Context, q metadataQuerier) error {
	var bad bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM msgvault_senders s WHERE NOT EXISTS (
 SELECT 1 FROM provenance_version_bindings b JOIN provenance p ON p.identity=b.provenance_identity
 JOIN ingests i ON i.id=p.ingest_id WHERE b.content_version_id=s.content_version_id AND i.source_kind='upload')
 UNION ALL SELECT 1 FROM msgvault_senders GROUP BY content_version_id HAVING count(*)>$1)`, document.MaxPersonEdgesPerVersion).Scan(&bad)
	if err != nil {
		return err
	}
	if bad {
		return ErrInvalidPerson
	}
	return nil
}
