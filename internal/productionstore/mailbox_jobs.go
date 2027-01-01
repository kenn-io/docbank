package productionstore

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/emailmime"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/vaultrecord"
	"reflect"
	"slices"
	"strings"
	"unicode/utf8"
)

const MailboxSegmentMessages int64 = 100000

const (
	MailboxJobQueued          = "queued"
	mailboxJobRunning         = "running"
	mailboxJobFailed          = "failed"
	mailboxOccurrenceImported = "imported"
	mailboxOccurrencePending  = "pending"
	mailboxOccurrenceCanceled = "canceled"
)

type MailboxSettings struct {
	Recipe        string            `json:"recipe"`
	Dialect       string            `json:"dialect"`
	DestinationID int64             `json:"destination_id"`
	LabelTags     map[string]string `json:"label_tags"`
}

func normalizeMailboxSettings(s MailboxSettings) (MailboxSettings, error) {
	if s.Recipe == "" {
		s.Recipe = MailboxRecipe()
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
		if _, err := corestore.TagByIDQuery(ctx, tx, id); err != nil {
			return fmt.Errorf("mailbox label %q: %w", label, err)
		}
	}
	return nil
}

// MailboxFormatV1 is the legacy separator format retained so interrupted jobs
// created before UUCP and quoted-sender support can resume without shifting
// unpublished occurrence boundaries.
const MailboxFormatV1 = "docbank-mailbox/v1:"

// mailboxFormat names how a mailbox is split into messages. A job's position in
// its source only makes sense in the format it started with.
const mailboxFormat = "docbank-mailbox/v2:"

func MailboxRecipe() string {
	fingerprint, _ := document.EmailRecipeFingerprint(emailmime.Recipe())
	return mailboxFormat + fingerprint
}

// ValidateContinuation checks a job that already exists. It may finish with a
// newer decoder: starting over would import its messages twice, and each email
// records the decoder that read it.
func (s MailboxSettings) ValidateContinuation() error {
	if !strings.HasPrefix(s.Recipe, mailboxFormat) && !strings.HasPrefix(s.Recipe, MailboxFormatV1) {
		return corestore.ErrMailboxConflict
	}
	return nil
}

// ValidateExecution checks the recipe of a new job.
func (s MailboxSettings) ValidateExecution() error {
	if s.Recipe != MailboxRecipe() {
		return corestore.ErrMailboxConflict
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
	return j.State == MailboxJobQueued || j.State == mailboxJobRunning
}

func (j MailboxJob) IngestRun() photostore.IngestRun {
	return photostore.IngestRun{Record: vaultrecord.MetadataIngest{Type: vaultrecord.MetadataIngestType, ID: j.CollectionID, StartedAt: j.StartedAt, SourceKind: "mailbox", SourceDesc: j.ContainerID}}
}

type MailboxOccurrence struct {
	JobID     string                          `json:"job_id"`
	Ordinal   int64                           `json:"ordinal"`
	Outcome   string                          `json:"outcome"`
	Reason    string                          `json:"reason"`
	Location  MailboxLocation                 `json:"location"`
	Subject   string                          `json:"subject,omitempty"`
	From      string                          `json:"from,omitempty"`
	Date      string                          `json:"date,omitempty"`
	ReceiptID string                          `json:"receipt_id,omitempty"`
	Target    *document.EmailDocumentIdentity `json:"target,omitempty"`
}

func validOccurrenceSummary(o MailboxOccurrence) bool {
	return len(o.Subject) <= 512 && utf8.ValidString(o.Subject) &&
		len(o.From) <= 512 && utf8.ValidString(o.From) &&
		len(o.Date) <= 128 && utf8.ValidString(o.Date)
}

func ValidateMailboxJob(j MailboxJob) error {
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
	if err := corestore.ValidateUUIDv4(j.CollectionID); err != nil {
		return err
	}
	if err := corestore.CheckMetadataTime("mailbox job started_at", j.StartedAt); err != nil {
		return err
	}
	switch j.State {
	case MailboxJobQueued, mailboxJobRunning, "complete", "partial", mailboxJobFailed, "canceled":
	default:
		return ErrMailboxInvalid
	}
	if j.State == "complete" && (!j.ScannedTail || j.Rejected != 0 || j.Pending != 0 || j.Canceled != 0) {
		return ErrMailboxInvalid
	}
	return nil
}
func SaveMailboxJob(ctx context.Context, tx *sql.Tx, j MailboxJob, insert bool, postgres bool) error {
	if err := ValidateMailboxJob(j); err != nil {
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
		query, err := MailboxJobQueryJSON(j)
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
		_, err = tx.ExecContext(ctx, `INSERT INTO mailbox_jobs(id,owner,container_id,state,claim,job_json) VALUES($1,$2,$3,$4,$5,$6)`, corestore.StoredString(postgres, j.ID), corestore.StoredString(postgres, j.Owner), corestore.StoredString(postgres, j.ContainerID), j.State, j.Claim, b)
	} else {
		_, err = tx.ExecContext(ctx, `UPDATE mailbox_jobs SET state=$1,claim=$2,job_json=$3 WHERE id=$4`, j.State, j.Claim, b, corestore.StoredString(postgres, j.ID))
	}
	return err
}
func loadMailboxJob(ctx context.Context, q corestore.MetadataQuerier, owner, id string, postgres bool) (MailboxJob, error) {
	var b []byte
	var state, claim, container string
	err := q.QueryRowContext(ctx, `SELECT state,claim,container_id,job_json FROM mailbox_jobs WHERE id=$1 AND owner=$2`, corestore.StoredString(postgres, id), corestore.StoredString(postgres, owner)).Scan(&state, &claim, &container, &b)
	if errors.Is(err, sql.ErrNoRows) {
		return MailboxJob{}, corestore.ErrNotFound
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
	return j, ValidateMailboxJob(j)
}
func (s *Productions) MailboxJob(ctx context.Context, owner, id string) (MailboxJob, error) {
	return loadMailboxJob(ctx, s.DB, owner, id, s.PostgresSchema != "")
}
func (s *Productions) MailboxJobs(ctx context.Context, owner, after string, limit int) ([]MailboxJob, error) {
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
	if s.PostgresSchema != "" {
		startedSQL = "(query_json::jsonb ->> 'started_at') COLLATE \"C\""
	}
	rows, err := s.DB.QueryContext(ctx, `WITH page AS MATERIALIZED (
		SELECT id,`+startedSQL+` AS started FROM mailbox_jobs WHERE owner=$1
		AND ($2 OR (`+startedSQL+`, id) < ($3, $4))
		ORDER BY started DESC, id DESC LIMIT $5
	)
	SELECT j.id,j.state,j.claim,j.container_id,j.job_json
	FROM page JOIN mailbox_jobs j ON j.id=page.id`, corestore.StoredString(s.PostgresSchema != "", owner), after == "", started, corestore.StoredString(s.PostgresSchema != "", after), limit)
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
	err := tx.QueryRowContext(ctx, `SELECT count(*),COALESCE(sum(CASE WHEN owner=$1 THEN 1 ELSE 0 END),0) FROM mailbox_jobs WHERE state IN ('queued','running')`, corestore.StoredString(postgres, owner)).Scan(&all, &owned)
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
func (s *Productions) BeginMailboxJob(ctx context.Context, owner string, r MailboxJobRequest) (MailboxJob, error) {
	var j MailboxJob
	explicitRecipe := r.Settings.Recipe != ""
	settings, err := normalizeMailboxSettings(r.Settings)
	if err != nil {
		return j, err
	}
	r.Settings = settings
	err = s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		old, err := loadMailboxJob(ctx, tx, owner, r.ID, s.PostgresSchema != "")
		if err == nil {
			compare := r
			if !explicitRecipe && old.Settings.ValidateContinuation() == nil {
				compare.Settings.Recipe = old.Settings.Recipe
			}
			if !reflect.DeepEqual(old.MailboxJobRequest, compare) {
				return corestore.ErrMailboxConflict
			}
			j = old
			return nil
		}
		if !errors.Is(err, corestore.ErrNotFound) {
			return err
		}
		if err := settings.ValidateExecution(); err != nil {
			return err
		}
		c, err := loadMailboxContainer(ctx, tx, owner, r.ContainerID, s.PostgresSchema != "")
		if err != nil {
			return err
		}
		if c.State != mailboxContainerSealed || c.SHA256 != r.ContainerSHA256 {
			return corestore.ErrMailboxConflict
		}
		if _, err = corestore.LiveDirTx(ctx, tx, r.Settings.DestinationID); err != nil {
			return err
		}
		if err = validateMailboxLabelTagsTx(ctx, tx, r.Settings.LabelTags); err != nil {
			return err
		}
		if err = mailboxJobQuota(ctx, tx, owner, s.PostgresSchema != ""); err != nil {
			return err
		}
		collection, err := corestore.NewDisplayUUID("mailbox")
		if err != nil {
			return err
		}
		j = MailboxJob{MailboxJobRequest: r, Owner: owner, State: MailboxJobQueued, CollectionID: collection, StartedAt: corestore.CatalogTimestamp()}
		return SaveMailboxJob(ctx, tx, j, true, s.PostgresSchema != "")
	})
	return j, err
}

// mailboxStateError refuses an action that the job's state rules out. It is a
// mailbox conflict, worded so that nobody looks for a settings mistake.
type mailboxStateError string

func (e mailboxStateError) Error() string { return string(e) }

func (mailboxStateError) Unwrap() error { return corestore.ErrMailboxConflict }

const mailboxClaimLimit = 2

// PendingMailboxJobs reports imports awaiting an available claim slot.
func (s *Productions) PendingMailboxJobs(ctx context.Context) (bool, error) {
	var pending bool
	err := s.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM mailbox_jobs WHERE state='queued') AND (SELECT count(*) FROM mailbox_jobs WHERE state='running') < $1`, mailboxClaimLimit).Scan(&pending)
	return pending, err
}

func (s *Productions) ClaimMailboxJob(ctx context.Context) (MailboxJob, error) {
	var j MailboxJob
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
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
			return corestore.ErrNotFound
		}
		if err != nil {
			return err
		}
		j, err = loadMailboxJob(ctx, tx, owner, id, s.PostgresSchema != "")
		if err != nil {
			return err
		}
		j.Claim, err = corestore.NewUUIDv4()
		if err != nil {
			return err
		}
		j.State = mailboxJobRunning
		return SaveMailboxJob(ctx, tx, j, false, s.PostgresSchema != "")
	})
	return j, err
}
func claimedMailboxJob(ctx context.Context, tx *sql.Tx, id, claim string, postgres bool) (MailboxJob, error) {
	var owner string
	if err := tx.QueryRowContext(ctx, `SELECT owner FROM mailbox_jobs WHERE id=$1`, corestore.StoredString(postgres, id)).Scan(&owner); err != nil {
		return MailboxJob{}, err
	}
	j, err := loadMailboxJob(ctx, tx, owner, id, postgres)
	if err != nil {
		return j, err
	}
	if j.State != mailboxJobRunning || claim == "" || j.Claim != claim {
		return j, corestore.ErrMailboxConflict
	}
	return j, nil
}
func (s *Productions) CancelMailboxJob(ctx context.Context, owner, id string) error {
	return s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		j, err := loadMailboxJob(ctx, tx, owner, id, s.PostgresSchema != "")
		if err != nil {
			return err
		}
		if j.State == "complete" || j.State == "partial" || j.State == mailboxJobFailed {
			return mailboxStateError("mailbox job already finished with state " + j.State)
		}
		j.State = "canceled"
		j.Claim = ""
		if err = setMailboxPendingOutcome(ctx, tx, &j, "canceled", s.PostgresSchema != ""); err != nil {
			return err
		}
		return SaveMailboxJob(ctx, tx, j, false, s.PostgresSchema != "")
	})
}
func (s *Productions) ResumeMailboxJob(ctx context.Context, owner string, r MailboxJobRequest, continuation bool) (MailboxJob, error) {
	var j MailboxJob
	var err error
	r.Settings, err = normalizeMailboxSettings(r.Settings)
	if err != nil {
		return j, err
	}
	err = s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		var err error
		j, err = loadMailboxJob(ctx, tx, owner, r.ID, s.PostgresSchema != "")
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(j.MailboxJobRequest, r) {
			return corestore.ErrMailboxConflict
		}
		if j.ScannedTail {
			return mailboxStateError("mailbox job already finished with state " + j.State)
		}
		if r.Settings.ValidateContinuation() != nil {
			return corestore.ErrMailboxConflict
		}
		if err = validateMailboxLabelTagsTx(ctx, tx, r.Settings.LabelTags); err != nil {
			return err
		}
		if j.State == MailboxJobQueued || j.State == mailboxJobRunning {
			return nil
		}
		if j.State == "partial" && !continuation {
			return mailboxStateError("mailbox job is partial; continue it instead of resuming")
		}
		if err = mailboxJobQuota(ctx, tx, owner, s.PostgresSchema != ""); err != nil {
			return err
		}
		if continuation {
			j.SegmentStart = j.Checkpoint
		}
		j.State = MailboxJobQueued
		j.Claim = ""
		j.Reason = ""
		if err = setMailboxPendingOutcome(ctx, tx, &j, mailboxOccurrencePending, s.PostgresSchema != ""); err != nil {
			return err
		}
		return SaveMailboxJob(ctx, tx, j, false, s.PostgresSchema != "")
	})
	return j, err
}
func (s *Productions) FinishMailboxJob(ctx context.Context, id, claim, state, reason string, tail bool) error {
	return s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		j, err := claimedMailboxJob(ctx, tx, id, claim, s.PostgresSchema != "")
		if err != nil {
			return err
		}
		j.State = state
		j.Reason = reason
		j.ScannedTail = tail
		j.Claim = ""
		return SaveMailboxJob(ctx, tx, j, false, s.PostgresSchema != "")
	})
}

// VerifyMailboxJobEntries persists hashes only after the worker has verified
// every ZIP entry, before publishing any occurrence from this immutable source.
func (s *Productions) VerifyMailboxJobEntries(ctx context.Context, id, claim string, hashes []string) error {
	return s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		j, err := claimedMailboxJob(ctx, tx, id, claim, s.PostgresSchema != "")
		if err != nil {
			return err
		}
		if len(hashes) == 0 || j.Checkpoint != 0 || len(j.EntryHashes) != 0 {
			return corestore.ErrMailboxConflict
		}
		j.EntryHashes = hashes
		return SaveMailboxJob(ctx, tx, j, false, s.PostgresSchema != "")
	})
}
func (s *Productions) ResetMailboxClaims(ctx context.Context) error {
	return s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		for range 2 {
			var owner, id string
			err := tx.QueryRowContext(ctx, `SELECT owner,id FROM mailbox_jobs WHERE state='running' LIMIT 1`).Scan(&owner, &id)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			j, err := loadMailboxJob(ctx, tx, owner, id, s.PostgresSchema != "")
			if err != nil {
				return err
			}
			j.State = MailboxJobQueued
			j.Claim = ""
			if err = SaveMailboxJob(ctx, tx, j, false, s.PostgresSchema != ""); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Productions) CommitMailboxOccurrence(ctx context.Context, id, claim string, o MailboxOccurrence, p *MailboxTransferPublication) error {
	return s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		j, err := claimedMailboxJob(ctx, tx, id, claim, s.PostgresSchema != "")
		if err != nil {
			return err
		}
		if o.JobID != id || o.Ordinal != j.Checkpoint+1 || j.Checkpoint-j.SegmentStart >= MailboxSegmentMessages || o.Location.ContainerID != j.ContainerID {
			return corestore.ErrMailboxConflict
		}
		if p != nil {
			settings, err := j.Settings.Canonical()
			if err != nil {
				return err
			}
			if p.Owner != j.Owner || p.Location == nil || !reflect.DeepEqual(*p.Location, o.Location) || p.Request.ArchiveID != "mailbox:"+j.CollectionID || p.Request.Reference != fmt.Sprintf("%d:%d", o.Location.EntryIndex, o.Location.Sequence) || p.Request.Settings != settings || p.Request.DestinationID != j.Settings.DestinationID {
				return corestore.ErrMailboxConflict
			}
			p.Run = j.IngestRun()
			p.LabelTags = j.Settings.LabelTags
			r, err := s.publishMailboxTransferTx(ctx, tx, *p)
			if err != nil {
				return err
			}
			if r.Outcome != mailboxOccurrenceImported || r.Location == nil || !reflect.DeepEqual(*r.Location, o.Location) {
				return corestore.ErrMailboxConflict
			}
			o.ReceiptID = r.ID
			o.Target = &r.Target
			o.Outcome = mailboxOccurrenceImported
		}
		if !validOccurrenceSummary(o) {
			return ErrMailboxInvalid
		}
		switch o.Outcome {
		case mailboxOccurrenceImported:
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
		if _, err = tx.ExecContext(ctx, `INSERT INTO mailbox_occurrences(job_id,ordinal,receipt_id,occurrence_json) VALUES($1,$2,$3,$4) ON CONFLICT(job_id,ordinal) DO UPDATE SET receipt_id=excluded.receipt_id,occurrence_json=excluded.occurrence_json`, corestore.StoredString(s.PostgresSchema != "", id), o.Ordinal, receipt, b); err != nil {
			return err
		}
		j.Checkpoint = o.Ordinal
		j.Pending = 0
		j.Canceled = 0
		return SaveMailboxJob(ctx, tx, j, false, s.PostgresSchema != "")
	})
}
func (s *Productions) MailboxOccurrences(ctx context.Context, owner, id string, after int64, limit int) ([]MailboxOccurrence, error) {
	return s.MailboxOccurrencesWithOutcome(ctx, owner, id, after, limit, "")
}

func (s *Productions) MailboxOccurrencesWithOutcome(ctx context.Context, owner, id string, after int64, limit int, outcome string) ([]MailboxOccurrence, error) {
	if after < 0 || limit < 1 || limit > 100 {
		return nil, ErrMailboxLimit
	}
	switch outcome {
	case "", mailboxOccurrenceImported, "rejected", mailboxOccurrencePending, mailboxOccurrenceCanceled:
	default:
		return nil, ErrMailboxInvalid
	}
	job, err := s.MailboxJob(ctx, owner, id)
	if err != nil {
		return nil, err
	}
	return mailboxOccurrencesWithOutcome(ctx, s.DB, job, after, limit, outcome, s.PostgresSchema != "")
}

func mailboxOccurrences(ctx context.Context, q corestore.MetadataQuerier, id string, after int64, limit int, postgres bool) ([]MailboxOccurrence, error) {
	return readMailboxOccurrenceRows(ctx, q, `SELECT ordinal,receipt_id,occurrence_json FROM mailbox_occurrences WHERE job_id=$1 AND ordinal>$2 ORDER BY ordinal LIMIT $3`, id, corestore.StoredString(postgres, id), after, limit)
}

func mailboxOccurrencesWithOutcome(ctx context.Context, q corestore.MetadataQuerier, job MailboxJob, after int64, limit int, outcome string, postgres bool) ([]MailboxOccurrence, error) {
	storedID := corestore.StoredString(postgres, job.ID)
	switch outcome {
	case "":
		return readMailboxOccurrenceRows(ctx, q, `SELECT ordinal,receipt_id,occurrence_json FROM mailbox_occurrences WHERE job_id=$1 AND ordinal>$2 ORDER BY ordinal LIMIT $3`, job.ID, storedID, after, limit)
	case mailboxOccurrenceImported:
		items, err := readMailboxOccurrenceRows(ctx, q, `SELECT ordinal,receipt_id,occurrence_json FROM mailbox_occurrences WHERE job_id=$1 AND ordinal>$2 AND receipt_id IS NOT NULL ORDER BY ordinal LIMIT $3`, job.ID, storedID, after, limit)
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			if item.Outcome != mailboxOccurrenceImported {
				return nil, ErrMailboxInvalid
			}
		}
		return items, nil
	case "rejected":
		// Committed occurrences lie in [1, checkpoint]; receipt_id IS NULL isolates rejections
		// without reading imported rows or casting opaque occurrence_json to JSONB.
		items, err := readMailboxOccurrenceRows(ctx, q, `SELECT ordinal,receipt_id,occurrence_json FROM mailbox_occurrences WHERE job_id=$1 AND ordinal>$2 AND ordinal<=$3 AND receipt_id IS NULL ORDER BY ordinal LIMIT $4`, job.ID, storedID, after, job.Checkpoint, limit)
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			if item.Outcome != "rejected" {
				return nil, ErrMailboxInvalid
			}
		}
		return items, nil
	case mailboxOccurrencePending, mailboxOccurrenceCanceled:
		// At most one unpublished occurrence can exist, always at checkpoint + 1.
		target := job.Checkpoint + 1
		if after >= target || (outcome == mailboxOccurrencePending && job.Pending == 0) || (outcome == mailboxOccurrenceCanceled && job.Canceled == 0) {
			return []MailboxOccurrence{}, nil
		}
		items, err := readMailboxOccurrenceRows(ctx, q, `SELECT ordinal,receipt_id,occurrence_json FROM mailbox_occurrences WHERE job_id=$1 AND ordinal=$2`, job.ID, storedID, target)
		if err != nil {
			return nil, err
		}
		if len(items) == 0 {
			return []MailboxOccurrence{}, nil
		}
		if items[0].Outcome != outcome {
			return []MailboxOccurrence{}, nil
		}
		return items, nil
	default:
		return nil, ErrMailboxInvalid
	}
}

func readMailboxOccurrenceRows(ctx context.Context, q corestore.MetadataQuerier, query, id string, args ...any) ([]MailboxOccurrence, error) {
	rows, err := q.QueryContext(ctx, query, args...)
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
		if o.JobID != id || o.Ordinal != ordinal || o.ReceiptID != receipt.String || !validOccurrenceSummary(o) {
			return nil, ErrMailboxInvalid
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// MailboxJobQueryJSON: Keep paging and tag retention independent of opaque job evidence.
func MailboxJobQueryJSON(j MailboxJob) (string, error) {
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
