package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"go.kenn.io/docbank/document"
)

// MsgvaultOccurrence identifies one message, not a hash-wide sender or thread.
// The archive supplies an opaque message reference rather than a network ID.
type MsgvaultOccurrence struct {
	NodeID                           int64
	VersionID, ArchiveID, MessageRef string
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

var errMsgvaultSentAt = fmt.Errorf("%w: sender.sent_at must be a UTC RFC3339 time ending in Z, "+
	"without trailing zeros in the fraction", ErrInvalidPerson)

// invalidValue says which format the sender's kind requires.
func (r *metadataMsgvaultSender) invalidValue() error {
	rule := "sender.kind must be vcard_uid, email, phone, handle, or withdrawn"
	switch r.Kind {
	case "vcard_uid":
		rule = fmt.Sprintf("sender.value must be a contact UID of 1 to %d bytes, without control characters or outer spaces",
			document.MaxPersonExternalUIDBytes)
	case "email":
		rule = "sender.value must be an email address, such as name@example.com"
	case "phone":
		rule = "sender.value must be a phone number of up to 15 digits, or + and 7 to 15 digits not starting with 0"
	case "handle":
		rule = "sender.value must be service/handle, such as chat/alice"
	case "withdrawn":
		rule = "sender.value must be empty when kind is withdrawn"
	}
	return fmt.Errorf("%w: %s", ErrInvalidPerson, rule)
}

func (r *metadataMsgvaultSender) validateForWrite() error {
	if err := r.normalizeAddress(); err != nil {
		return err
	}
	_, err := r.actor()
	return err
}

func (r *metadataMsgvaultSender) normalizeAddress() error {
	if r.Kind != "email" && r.Kind != "phone" {
		return nil
	}
	identity, err := document.NormalizePersonIdentity(document.PersonIdentityKind(r.Kind), r.Value)
	if err != nil {
		return r.invalidValue()
	}
	r.Value = identity.ValueNormalized
	return nil
}

func (r *metadataMsgvaultSender) identity() (document.NormalizedIdentity, error) {
	if r.Kind == "handle" {
		return document.NormalizePersonIdentity("handle", r.Value)
	}
	// Stored addresses have already lost display syntax such as email quotes.
	return document.NormalizedIdentity{Kind: document.PersonIdentityKind(r.Kind), ValueNormalized: r.Value}, nil
}

func (r *metadataMsgvaultSender) actor() (DocumentPeopleActor, error) {
	a := DocumentPeopleActor{Role: "sender", EvidenceKind: "msgvault_sender", DisplayName: "Msgvault sender"}
	if r.SentAt != "" {
		sent, err := parseProvenanceTime(r.SentAt)
		if err != nil || sent.Year() < 1 {
			return a, errMsgvaultSentAt
		}
		key, err := document.EventInstantUTCKey(sent)
		if err != nil {
			return a, errMsgvaultSentAt
		}
		a.AxisKey = strings.TrimSuffix(key, "Z")
		a.LastAxisKey = a.AxisKey
	}
	switch r.Kind {
	case "vcard_uid":
		key, err := document.ExternalPersonActorKey("msgvault", r.ArchiveID, r.Value)
		if err != nil || strings.TrimSpace(r.Value) != r.Value {
			return a, r.invalidValue()
		}
		a.ActorKey = key
		a.Address = r.Value
	case "email", "phone", "handle":
		identity, err := r.identity()
		if err != nil {
			return a, r.invalidValue()
		}
		a.ActorKey, err = document.ActorKey(identity)
		if err != nil {
			return a, r.invalidValue()
		}
		a.Address = r.Value
	case "withdrawn":
		if r.Value != "" {
			return a, r.invalidValue()
		}
	default:
		return a, r.invalidValue()
	}
	a.EvidenceID = fmt.Sprintf("%x", sha256.Sum256([]byte(r.ArchiveID+":"+a.ActorKey)))
	a.ClaimCount = 1
	return a, nil
}

// MsgvaultSenderRevision checks a live file version. Without a sender
// this is an authenticated probe; no message identity has to cross the wire
// before the client knows the server supports this contract and owns the bytes.
func (s *Store) MsgvaultSenderRevision(ctx context.Context, o MsgvaultOccurrence, sender *MsgvaultSender) (int64, error) {
	if o.NodeID <= 0 || validateUUIDv4(o.VersionID) != nil ||
		validateCatalogSHA256(o.ArchiveID, "archive") != nil || validateCatalogSHA256(o.MessageRef, "message") != nil {
		return 0, ErrInvalidPerson
	}
	var rev int64
	run := s.withLogicalTx
	if sender == nil {
		run = s.withReadTx
	}
	err := run(ctx, func(tx *sql.Tx) error {
		if sender == nil {
			if err := requireLogicalMutationSupported(ctx, tx); err != nil {
				return err
			}
		}
		node, err := liveFileTx(ctx, tx, o.NodeID)
		if err != nil {
			return err
		}
		if node.CurrentVersionID != o.VersionID {
			return ErrStaleRevision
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
		if err := claim.validateForWrite(); err != nil {
			return err
		}
		if previous.Kind == sender.Kind && previous.Value == claim.Value && previous.SentAt == sender.SentAt {
			return nil
		}
		if sender.Revision != rev {
			return ErrStaleRevision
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
	return peopleBoundToUIDTx(ctx, tx, "msgvault", r.ArchiveID, r.Value)
}

func msgvaultSenderClaimsTx(ctx context.Context, tx *sql.Tx, versionID string) (msgvaultClaims, error) {
	claims := msgvaultClaims{uids: make(map[string]metadataMsgvaultSender)}

	rows, err := tx.QueryContext(ctx, `SELECT archive_id,sent_at,sender_kind,sender_value FROM msgvault_senders
 WHERE content_version_id=$1 AND sender_kind<>'withdrawn' ORDER BY archive_id,message_ref`, versionID)
	if err != nil {
		return claims, err
	}
	defer func() { _ = rows.Close() }()

	byEvidence := make(map[string]int)
	for rows.Next() {
		var r metadataMsgvaultSender
		if err := rows.Scan(&r.ArchiveID, &r.SentAt, &r.Kind, &r.Value); err != nil {
			return claims, err
		}
		actor, err := r.actor()
		if err != nil {
			return claims, err
		}
		if i, ok := byEvidence[actor.EvidenceID]; ok {
			previous := &claims.actors[i]
			previous.ClaimCount, previous.AxisKey, previous.LastAxisKey = FoldPeopleClaims(
				previous.ClaimCount, previous.AxisKey, previous.LastAxisKey, actor.ClaimCount, actor.AxisKey, actor.LastAxisKey)
			continue
		}
		byEvidence[actor.EvidenceID] = len(claims.actors)
		claims.actors = append(claims.actors, actor)
		if r.Kind == "vcard_uid" {
			claims.uids[actor.ActorKey] = r
		}
	}
	return claims, rows.Err()
}

// Mirrored senders can publish unresolved before an import creates their person.
func invalidateMirroredSendersTx(ctx context.Context, tx *sql.Tx, provisioned map[string]bool) error {
	var versions []string
	for key := range provisioned {
		matches, err := mirroredSenderVersionsTx(ctx, tx, key)
		if err != nil {
			return err
		}
		versions = append(versions, matches...)
	}
	return invalidateDocumentPeopleForVersionsTx(ctx, tx, versions)
}

func mirroredSenderVersionsTx(ctx context.Context, tx *sql.Tx, key string) ([]string, error) {
	kind, value, _ := strings.Cut(key, ":")
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT m.content_version_id
			FROM msgvault_senders m JOIN document_people_heads h ON h.content_version_id=m.content_version_id
			WHERE m.sender_kind=$1 AND m.sender_value=$2`, kind, value)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var versions []string
	for rows.Next() {
		var version string
		if err := rows.Scan(&version); err != nil {
			return nil, err
		}
		versions = append(versions, version)
	}
	return versions, rows.Err()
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
