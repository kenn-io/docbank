package store

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/emailmime"
	"go.kenn.io/docbank/internal/vaultrecord"
	"reflect"
	"slices"
	"strings"
)

const MailboxSegmentMessages int64 = 100000

const (
	mailboxJobQueued         = "queued"
	mailboxJobRunning        = "running"
	mailboxJobFailed         = "failed"
	mailboxOccurrencePending = "pending"
)

type MailboxSettings struct {
	Recipe        string            `json:"recipe"`
	Dialect       string            `json:"dialect"`
	DestinationID int64             `json:"destination_id"`
	LabelTags     map[string]string `json:"label_tags"`
}

func normalizeMailboxSettings(s MailboxSettings) (MailboxSettings, error) {
	if s.Recipe == "" {
		s.Recipe = mailboxRecipe()
	}
	if !mailboxText(s.Recipe, 256) {
		return s, ErrMailboxInvalid
	}
	if s.Dialect == "" {
		s.Dialect = "mboxrd"
	}
	if s.LabelTags == nil {
		s.LabelTags = map[string]string{}
	}
	if (s.Dialect != "mboxrd" && s.Dialect != "mboxo") || s.DestinationID < 1 || len(s.LabelTags) > 100 {
		return s, ErrMailboxInvalid
	}
	for k, v := range s.LabelTags {
		if !mailboxText(k, 256) || !mailboxText(v, 128) {
			return s, ErrMailboxInvalid
		}
	}
	return s, nil
}

func validateMailboxLabelTagsTx(ctx context.Context, tx *sql.Tx, tags map[string]string) error {
	for label, id := range tags {
		if _, err := tagByIDQuery(ctx, tx, id); err != nil {
			return fmt.Errorf("mailbox label %q: %w", label, err)
		}
	}
	return nil
}

// mailboxFormat names how a mailbox is split into messages. A job's position in
// its source only makes sense in the format it started with.
const mailboxFormat = "docbank-mailbox/v1:"

func mailboxRecipe() string {
	fingerprint, _ := document.EmailRecipeFingerprint(emailmime.Recipe())
	return mailboxFormat + fingerprint
}

// ValidateContinuation checks a job that already exists. It may finish with a
// newer decoder: starting over would import its messages twice, and each email
// records the decoder that read it.
func (s MailboxSettings) ValidateContinuation() error {
	if !strings.HasPrefix(s.Recipe, mailboxFormat) {
		return ErrMailboxConflict
	}
	return nil
}

// ValidateExecution checks the recipe of a new job.
func (s MailboxSettings) ValidateExecution() error {
	if s.Recipe != mailboxRecipe() {
		return ErrMailboxConflict
	}
	return nil
}
func (s MailboxSettings) Canonical() (string, error) {
	v, err := normalizeMailboxSettings(s)
	if err != nil {
		return "", err
	}
	b, err := json.Marshal(v, json.Deterministic(true))
	return string(b), err
}

type MailboxJobRequest struct {
	ID              string          `json:"id"`
	ContainerID     string          `json:"container_id"`
	ContainerSHA256 string          `json:"container_sha256"`
	Settings        MailboxSettings `json:"settings"`
}
type MailboxJob struct {
	MailboxJobRequest

	Owner        string   `json:"owner"`
	State        string   `json:"state"`
	Claim        string   `json:"-"`
	CollectionID string   `json:"collection_id"`
	StartedAt    string   `json:"started_at"`
	Checkpoint   int64    `json:"checkpoint"`
	SegmentStart int64    `json:"segment_start"`
	Imported     int64    `json:"imported"`
	Rejected     int64    `json:"rejected"`
	EntryHashes  []string `json:"entry_hashes,omitempty"`
	Pending      int64    `json:"pending"`
	Canceled     int64    `json:"canceled"`
	ScannedTail  bool     `json:"scanned_tail"`
	Reason       string   `json:"reason"`
}

// Live reports whether the job is still queued or running.
func (j MailboxJob) Live() bool {
	return j.State == mailboxJobQueued || j.State == mailboxJobRunning
}

func (j MailboxJob) IngestRun() IngestRun {
	return IngestRun{record: vaultrecord.MetadataIngest{Type: vaultrecord.MetadataIngestType, ID: j.CollectionID, StartedAt: j.StartedAt, SourceKind: "mailbox", SourceDesc: j.ContainerID}}
}

type MailboxOccurrence struct {
	JobID     string                          `json:"job_id"`
	Ordinal   int64                           `json:"ordinal"`
	Outcome   string                          `json:"outcome"`
	Reason    string                          `json:"reason"`
	Location  MailboxLocation                 `json:"location"`
	ReceiptID string                          `json:"receipt_id,omitempty"`
	Target    *document.EmailDocumentIdentity `json:"target,omitempty"`
}

func validateMailboxJob(j MailboxJob) error {
	if j.Pending < 0 || j.Pending > 1 || j.Canceled < 0 || j.Canceled > 1 || j.Pending+j.Canceled > 1 {
		return ErrMailboxInvalid
	}
	if !mailboxText(j.ID, 128) || !mailboxText(j.Owner, 256) ||
		!mailboxText(j.ContainerID, 128) || !mailboxHash(j.ContainerSHA256) ||
		j.Checkpoint < 0 || j.SegmentStart < 0 || j.SegmentStart > j.Checkpoint ||
		j.Imported < 0 || j.Rejected < 0 || j.Checkpoint != j.Imported+j.Rejected ||
		len(j.Reason) > 4096 {
		return ErrMailboxInvalid
	}
	if len(j.EntryHashes) > 1000 {
		return ErrMailboxLimit
	}
	for _, hash := range j.EntryHashes {
		if !mailboxHash(hash) {
			return ErrMailboxInvalid
		}
	}
	if _, err := normalizeMailboxSettings(j.Settings); err != nil {
		return err
	}
	if err := validateUUIDv4(j.CollectionID); err != nil {
		return err
	}
	if err := validateMetadataTime("mailbox job started_at", j.StartedAt); err != nil {
		return err
	}
	switch j.State {
	case mailboxJobQueued, mailboxJobRunning, "complete", "partial", mailboxJobFailed, "canceled":
	default:
		return ErrMailboxInvalid
	}
	if j.State == "complete" && (!j.ScannedTail || j.Rejected != 0 || j.Pending != 0 || j.Canceled != 0) {
		return ErrMailboxInvalid
	}
	return nil
}
func saveMailboxJob(ctx context.Context, tx *sql.Tx, j MailboxJob, insert bool, postgres bool) error {
	if err := validateMailboxJob(j); err != nil {
		return err
	}
	b, err := json.Marshal(j)
	if err != nil {
		return err
	}
	if len(b) > 128<<10 {
		return ErrMailboxLimit
	}
	if postgres {
		query, err := mailboxJobQueryJSON(j)
		if err != nil {
			return err
		}
		if insert {
			_, err = tx.ExecContext(ctx, `INSERT INTO mailbox_jobs(id,owner,container_id,state,claim,job_json,query_json) VALUES($1,$2,$3,$4,$5,$6,$7)`, []byte(j.ID), []byte(j.Owner), []byte(j.ContainerID), j.State, j.Claim, b, query)
		} else {
			_, err = tx.ExecContext(ctx, `UPDATE mailbox_jobs SET state=$1,claim=$2,job_json=$3,query_json=$4 WHERE id=$5`, j.State, j.Claim, b, query, []byte(j.ID))
		}
		return err
	}
	if insert {
		_, err = tx.ExecContext(ctx, `INSERT INTO mailbox_jobs(id,owner,container_id,state,claim,job_json) VALUES($1,$2,$3,$4,$5,$6)`, storedString(postgres, j.ID), storedString(postgres, j.Owner), storedString(postgres, j.ContainerID), j.State, j.Claim, b)
	} else {
		_, err = tx.ExecContext(ctx, `UPDATE mailbox_jobs SET state=$1,claim=$2,job_json=$3 WHERE id=$4`, j.State, j.Claim, b, storedString(postgres, j.ID))
	}
	return err
}
func loadMailboxJob(ctx context.Context, q metadataQuerier, owner, id string, postgres bool) (MailboxJob, error) {
	var b []byte
	var state, claim, container string
	err := q.QueryRowContext(ctx, `SELECT state,claim,container_id,job_json FROM mailbox_jobs WHERE id=$1 AND owner=$2`, storedString(postgres, id), storedString(postgres, owner)).Scan(&state, &claim, &container, &b)
	if errors.Is(err, sql.ErrNoRows) {
		return MailboxJob{}, ErrNotFound
	}
	if err != nil {
		return MailboxJob{}, err
	}
	return decodeMailboxJob(id, owner, state, claim, container, b)
}
func decodeMailboxJob(id, owner, state, claim, container string, b []byte) (MailboxJob, error) {
	var j MailboxJob
	if len(b) > 128<<10 {
		return j, ErrMailboxLimit
	}
	if err := json.Unmarshal(b, &j, json.RejectUnknownMembers(true)); err != nil {
		return j, err
	}
	if j.ID != id || j.Owner != owner || j.State != state || j.ContainerID != container {
		return j, ErrMailboxInvalid
	}
	j.Claim = claim
	return j, validateMailboxJob(j)
}
func (s *Store) MailboxJob(ctx context.Context, owner, id string) (MailboxJob, error) {
	return loadMailboxJob(ctx, s.db, owner, id, s.postgresSchema != "")
}
func (s *Store) MailboxJobs(ctx context.Context, owner, after string, limit int) ([]MailboxJob, error) {
	if limit < 1 || limit > 100 {
		return nil, ErrMailboxLimit
	}
	var started string
	if after != "" {
		cursor, err := s.MailboxJob(ctx, owner, after)
		if err != nil {
			return nil, err
		}
		started = cursor.StartedAt
	}
	// Sort only page keys before loading potentially large retained job records.
	startedSQL := "json_extract(job_json, '$.started_at')"
	if s.postgresSchema != "" {
		startedSQL = "(query_json::jsonb ->> 'started_at') COLLATE \"C\""
	}
	rows, err := s.db.QueryContext(ctx, `WITH page AS MATERIALIZED (
		SELECT id,`+startedSQL+` AS started FROM mailbox_jobs WHERE owner=$1
		AND ($2 OR (`+startedSQL+`, id) < ($3, $4))
		ORDER BY started DESC, id DESC LIMIT $5
	)
	SELECT j.id,j.state,j.claim,j.container_id,j.job_json
	FROM page JOIN mailbox_jobs j ON j.id=page.id`, storedString(s.postgresSchema != "", owner), after == "", started, storedString(s.postgresSchema != "", after), limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []MailboxJob{}
	for rows.Next() {
		var id, state, claim, container string
		var b []byte
		if err := rows.Scan(&id, &state, &claim, &container, &b); err != nil {
			return nil, err
		}
		j, err := decodeMailboxJob(id, owner, state, claim, container, b)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	// Order the bounded page here so SQLite need not sort full JSON records.
	slices.SortFunc(out, func(a, b MailboxJob) int {
		return cmp.Or(cmp.Compare(b.StartedAt, a.StartedAt), cmp.Compare(b.ID, a.ID))
	})
	return out, nil
}

type mailboxQuotaError string

func (e mailboxQuotaError) Error() string { return string(e) }
func (mailboxQuotaError) Unwrap() error   { return ErrMailboxLimit }

func mailboxJobQuota(ctx context.Context, tx *sql.Tx, owner string, postgres bool) error {
	var all, owned int
	err := tx.QueryRowContext(ctx, `SELECT count(*),COALESCE(sum(CASE WHEN owner=$1 THEN 1 ELSE 0 END),0) FROM mailbox_jobs WHERE state IN ('queued','running')`, storedString(postgres, owner)).Scan(&all, &owned)
	if err != nil {
		return err
	}
	if owned >= 2 {
		return mailboxQuotaError("2 mailbox imports are already queued or running; try again when one finishes")
	}
	if all >= 8 {
		return ErrMailboxLimit
	}
	return nil
}
func (s *Store) BeginMailboxJob(ctx context.Context, owner string, r MailboxJobRequest) (MailboxJob, error) {
	var j MailboxJob
	settings, err := normalizeMailboxSettings(r.Settings)
	if err != nil {
		return j, err
	}
	r.Settings = settings
	if err := settings.ValidateExecution(); err != nil {
		return j, err
	}
	err = s.withStorageTx(ctx, func(tx *sql.Tx) error {
		old, err := loadMailboxJob(ctx, tx, owner, r.ID, s.postgresSchema != "")
		if err == nil {
			if !reflect.DeepEqual(old.MailboxJobRequest, r) {
				return ErrMailboxConflict
			}
			j = old
			return nil
		}
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		c, err := loadMailboxContainer(ctx, tx, owner, r.ContainerID, s.postgresSchema != "")
		if err != nil {
			return err
		}
		if c.State != mailboxContainerSealed || c.SHA256 != r.ContainerSHA256 {
			return ErrMailboxConflict
		}
		if _, err = liveDirTx(ctx, tx, r.Settings.DestinationID); err != nil {
			return err
		}
		if err = validateMailboxLabelTagsTx(ctx, tx, r.Settings.LabelTags); err != nil {
			return err
		}
		if err = mailboxJobQuota(ctx, tx, owner, s.postgresSchema != ""); err != nil {
			return err
		}
		collection, err := newDisplayUUID("mailbox")
		if err != nil {
			return err
		}
		j = MailboxJob{MailboxJobRequest: r, Owner: owner, State: mailboxJobQueued, CollectionID: collection, StartedAt: catalogTimestamp()}
		return saveMailboxJob(ctx, tx, j, true, s.postgresSchema != "")
	})
	return j, err
}

// mailboxStateError refuses an action that the job's state rules out. It is a
// mailbox conflict, worded so that nobody looks for a settings mistake.
type mailboxStateError string

func (e mailboxStateError) Error() string { return string(e) }

func (mailboxStateError) Unwrap() error { return ErrMailboxConflict }

const mailboxClaimLimit = 2

// PendingMailboxJobs reports imports awaiting an available claim slot.
func (s *Store) PendingMailboxJobs(ctx context.Context) (bool, error) {
	var pending bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM mailbox_jobs WHERE state='queued') AND (SELECT count(*) FROM mailbox_jobs WHERE state='running') < $1`, mailboxClaimLimit).Scan(&pending)
	return pending, err
}

func (s *Store) ClaimMailboxJob(ctx context.Context) (MailboxJob, error) {
	var j MailboxJob
	err := s.withStorageTx(ctx, func(tx *sql.Tx) error {
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM mailbox_jobs WHERE state='running'`).Scan(&count); err != nil {
			return err
		}
		if count >= mailboxClaimLimit {
			return ErrMailboxLimit
		}
		var owner, id string
		err := tx.QueryRowContext(ctx, `SELECT owner,id FROM mailbox_jobs WHERE state='queued' ORDER BY id LIMIT 1`).Scan(&owner, &id)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		j, err = loadMailboxJob(ctx, tx, owner, id, s.postgresSchema != "")
		if err != nil {
			return err
		}
		j.Claim, err = newUUIDv4()
		if err != nil {
			return err
		}
		j.State = mailboxJobRunning
		return saveMailboxJob(ctx, tx, j, false, s.postgresSchema != "")
	})
	return j, err
}
func claimedMailboxJob(ctx context.Context, tx *sql.Tx, id, claim string, postgres bool) (MailboxJob, error) {
	var owner string
	if err := tx.QueryRowContext(ctx, `SELECT owner FROM mailbox_jobs WHERE id=$1`, storedString(postgres, id)).Scan(&owner); err != nil {
		return MailboxJob{}, err
	}
	j, err := loadMailboxJob(ctx, tx, owner, id, postgres)
	if err != nil {
		return j, err
	}
	if j.State != mailboxJobRunning || claim == "" || j.Claim != claim {
		return j, ErrMailboxConflict
	}
	return j, nil
}
func (s *Store) CancelMailboxJob(ctx context.Context, owner, id string) error {
	return s.withStorageTx(ctx, func(tx *sql.Tx) error {
		j, err := loadMailboxJob(ctx, tx, owner, id, s.postgresSchema != "")
		if err != nil {
			return err
		}
		if j.State == "complete" || j.State == "partial" || j.State == mailboxJobFailed {
			return mailboxStateError("mailbox job already finished with state " + j.State)
		}
		j.State = "canceled"
		j.Claim = ""
		if err = setMailboxPendingOutcome(ctx, tx, &j, "canceled", s.postgresSchema != ""); err != nil {
			return err
		}
		return saveMailboxJob(ctx, tx, j, false, s.postgresSchema != "")
	})
}
func (s *Store) ResumeMailboxJob(ctx context.Context, owner string, r MailboxJobRequest, continuation bool) (MailboxJob, error) {
	var j MailboxJob
	var err error
	r.Settings, err = normalizeMailboxSettings(r.Settings)
	if err != nil {
		return j, err
	}
	err = s.withStorageTx(ctx, func(tx *sql.Tx) error {
		var err error
		j, err = loadMailboxJob(ctx, tx, owner, r.ID, s.postgresSchema != "")
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(j.MailboxJobRequest, r) {
			return ErrMailboxConflict
		}
		if j.ScannedTail {
			return mailboxStateError("mailbox job already finished with state " + j.State)
		}
		if r.Settings.ValidateContinuation() != nil {
			return ErrMailboxConflict
		}
		if err = validateMailboxLabelTagsTx(ctx, tx, r.Settings.LabelTags); err != nil {
			return err
		}
		if j.State == mailboxJobQueued || j.State == mailboxJobRunning {
			return nil
		}
		if j.State == "partial" && !continuation {
			return mailboxStateError("mailbox job is partial; continue it instead of resuming")
		}
		if err = mailboxJobQuota(ctx, tx, owner, s.postgresSchema != ""); err != nil {
			return err
		}
		if continuation {
			j.SegmentStart = j.Checkpoint
		}
		j.State = mailboxJobQueued
		j.Claim = ""
		j.Reason = ""
		if err = setMailboxPendingOutcome(ctx, tx, &j, mailboxOccurrencePending, s.postgresSchema != ""); err != nil {
			return err
		}
		return saveMailboxJob(ctx, tx, j, false, s.postgresSchema != "")
	})
	return j, err
}
func (s *Store) FinishMailboxJob(ctx context.Context, id, claim, state, reason string, tail bool) error {
	return s.withStorageTx(ctx, func(tx *sql.Tx) error {
		j, err := claimedMailboxJob(ctx, tx, id, claim, s.postgresSchema != "")
		if err != nil {
			return err
		}
		j.State = state
		j.Reason = reason
		j.ScannedTail = tail
		j.Claim = ""
		return saveMailboxJob(ctx, tx, j, false, s.postgresSchema != "")
	})
}

// VerifyMailboxJobEntries persists hashes only after the worker has verified
// every ZIP entry, before publishing any occurrence from this immutable source.
func (s *Store) VerifyMailboxJobEntries(ctx context.Context, id, claim string, hashes []string) error {
	return s.withStorageTx(ctx, func(tx *sql.Tx) error {
		j, err := claimedMailboxJob(ctx, tx, id, claim, s.postgresSchema != "")
		if err != nil {
			return err
		}
		if len(hashes) == 0 || j.Checkpoint != 0 || len(j.EntryHashes) != 0 {
			return ErrMailboxConflict
		}
		j.EntryHashes = hashes
		return saveMailboxJob(ctx, tx, j, false, s.postgresSchema != "")
	})
}
func (s *Store) ResetMailboxClaims(ctx context.Context) error {
	return s.withStorageTx(ctx, func(tx *sql.Tx) error {
		for range 2 {
			var owner, id string
			err := tx.QueryRowContext(ctx, `SELECT owner,id FROM mailbox_jobs WHERE state='running' LIMIT 1`).Scan(&owner, &id)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			j, err := loadMailboxJob(ctx, tx, owner, id, s.postgresSchema != "")
			if err != nil {
				return err
			}
			j.State = mailboxJobQueued
			j.Claim = ""
			if err = saveMailboxJob(ctx, tx, j, false, s.postgresSchema != ""); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) CommitMailboxOccurrence(ctx context.Context, id, claim string, o MailboxOccurrence, p *MailboxTransferPublication) error {
	return s.withStorageTx(ctx, func(tx *sql.Tx) error {
		j, err := claimedMailboxJob(ctx, tx, id, claim, s.postgresSchema != "")
		if err != nil {
			return err
		}
		if o.JobID != id || o.Ordinal != j.Checkpoint+1 || j.Checkpoint-j.SegmentStart >= MailboxSegmentMessages || o.Location.ContainerID != j.ContainerID {
			return ErrMailboxConflict
		}
		if p != nil {
			settings, err := j.Settings.Canonical()
			if err != nil {
				return err
			}
			if p.Owner != j.Owner || p.Location == nil || !reflect.DeepEqual(*p.Location, o.Location) || p.Request.ArchiveID != "mailbox:"+j.CollectionID || p.Request.Reference != fmt.Sprintf("%d:%d", o.Location.EntryIndex, o.Location.Sequence) || p.Request.Settings != settings || p.Request.DestinationID != j.Settings.DestinationID {
				return ErrMailboxConflict
			}
			p.Run = j.IngestRun()
			p.LabelTags = j.Settings.LabelTags
			r, err := s.publishMailboxTransferTx(ctx, tx, *p)
			if err != nil {
				return err
			}
			if r.Outcome != "imported" || r.Location == nil || !reflect.DeepEqual(*r.Location, o.Location) {
				return ErrMailboxConflict
			}
			o.ReceiptID = r.ID
			o.Target = &r.Target
			o.Outcome = "imported"
		}
		switch o.Outcome {
		case "imported":
			if o.ReceiptID == "" {
				return ErrMailboxInvalid
			}
			j.Imported++
		case "rejected":
			if !mailboxText(o.Reason, 4096) {
				return ErrMailboxInvalid
			}
			j.Rejected++
		default:
			return ErrMailboxInvalid
		}
		b, err := json.Marshal(o)
		if err != nil {
			return err
		}
		if len(b) > 64<<10 {
			return ErrMailboxLimit
		}
		var receipt any
		if o.ReceiptID != "" {
			receipt = o.ReceiptID
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO mailbox_occurrences(job_id,ordinal,receipt_id,occurrence_json) VALUES($1,$2,$3,$4) ON CONFLICT(job_id,ordinal) DO UPDATE SET receipt_id=excluded.receipt_id,occurrence_json=excluded.occurrence_json`, storedString(s.postgresSchema != "", id), o.Ordinal, receipt, b); err != nil {
			return err
		}
		j.Checkpoint = o.Ordinal
		j.Pending = 0
		j.Canceled = 0
		return saveMailboxJob(ctx, tx, j, false, s.postgresSchema != "")
	})
}
func (s *Store) MailboxOccurrences(ctx context.Context, owner, id string, after int64, limit int) ([]MailboxOccurrence, error) {
	if after < 0 || limit < 1 || limit > 100 {
		return nil, ErrMailboxLimit
	}
	if _, err := s.MailboxJob(ctx, owner, id); err != nil {
		return nil, err
	}
	return mailboxOccurrences(ctx, s.db, id, after, limit, s.postgresSchema != "")
}
func mailboxOccurrences(ctx context.Context, q metadataQuerier, id string, after int64, limit int, postgres bool) ([]MailboxOccurrence, error) {
	rows, err := q.QueryContext(ctx, `SELECT ordinal,receipt_id,occurrence_json FROM mailbox_occurrences WHERE job_id=$1 AND ordinal>$2 ORDER BY ordinal LIMIT $3`, storedString(postgres, id), after, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []MailboxOccurrence{}
	for rows.Next() {
		var ordinal int64
		var receipt sql.NullString
		var b []byte
		if err = rows.Scan(&ordinal, &receipt, &b); err != nil {
			return nil, err
		}
		if len(b) > 64<<10 {
			return nil, ErrMailboxLimit
		}
		var o MailboxOccurrence
		if err = json.Unmarshal(b, &o, json.RejectUnknownMembers(true)); err != nil {
			return nil, err
		}
		if o.JobID != id || o.Ordinal != ordinal || o.ReceiptID != receipt.String {
			return nil, ErrMailboxInvalid
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// Keep paging and tag retention independent of opaque job evidence.
func mailboxJobQueryJSON(j MailboxJob) (string, error) {
	ids := make([]string, 0, len(j.Settings.LabelTags))
	for _, id := range j.Settings.LabelTags {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	raw, err := json.Marshal(struct {
		StartedAt    string   `json:"started_at"`
		CollectionID string   `json:"collection_id"`
		TagIDs       []string `json:"tag_ids"`
	}{j.StartedAt, j.CollectionID, ids})
	return string(raw), err
}
