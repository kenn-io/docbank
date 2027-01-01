package productionstore_test

import (
	"bytes"
	"encoding/json/v2"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/productionstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func TestPendingMailboxJobs(t *testing.T) {
	t.Parallel()
	for _, backend := range []struct {
		name string
		open func(*testing.T) *store.Store
	}{{"sqlite", storetest.New[*testing.T]}, {"postgres", storetest.NewPostgresQueryStore}} {
		t.Run(backend.name, func(t *testing.T) {
			s := backend.open(t)
			ctx := t.Context()
			check := func(want bool) {
				t.Helper()
				pending, err := s.PendingMailboxJobs(ctx)
				require.NoError(t, err)
				require.Equal(t, want, pending)
			}
			check(false)
			for i := range 3 {
				owner := fmt.Sprintf("owner-%d", i)
				req := productionstore.MailboxContainerRequest{ID: fmt.Sprintf("source-%d", i), Owner: owner, SHA256: storetest.FakeHash("aa"), Size: 3, Format: "mbox"}
				_, err := s.BeginMailboxContainer(ctx, req)
				require.NoError(t, err)
				require.NoError(t, s.RecordRenditionBlob(ctx, req.SHA256, 3, corestore.BlobPhysical{Encoding: "raw", StoredBytes: 3, PackEligible: true, Created: true}))
				require.NoError(t, s.PutMailboxChunk(ctx, owner, req.ID, productionstore.MailboxChunk{Index: 0, SHA256: req.SHA256, Size: 3}))
				_, err = s.SealMailboxContainer(ctx, owner, req.ID, req.SHA256, 3)
				require.NoError(t, err)
				_, err = s.BeginMailboxJob(ctx, owner, productionstore.MailboxJobRequest{ID: fmt.Sprintf("job-%d", i), ContainerID: req.ID, ContainerSHA256: req.SHA256, Settings: productionstore.MailboxSettings{DestinationID: s.RootID()}})
				require.NoError(t, err)
				check(i < 2)
				if i < 2 {
					_, err = s.ClaimMailboxJob(ctx)
					require.NoError(t, err)
					check(false)
				}
			}
			require.NoError(t, s.ResetMailboxClaims(ctx))
			check(true)
		})
	}
}

func TestMailboxJobClaimCheckpointCancellationAndContinuation(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	req := productionstore.MailboxContainerRequest{ID: "source", Owner: "one", SHA256: storetest.FakeHash("aa"), Size: 3, Format: "mbox"}
	_, err := s.BeginMailboxContainer(ctx, req)
	require.NoError(t, err)
	require.NoError(t, s.RecordRenditionBlob(ctx, req.SHA256, 3, corestore.BlobPhysical{Encoding: "raw", StoredBytes: 3, PackEligible: true, Created: true}))
	require.NoError(t, s.PutMailboxChunk(ctx, "one", "source", productionstore.MailboxChunk{Index: 0, SHA256: req.SHA256, Size: 3}))
	_, err = s.SealMailboxContainer(ctx, "one", "source", req.SHA256, 3)
	require.NoError(t, err)
	request := productionstore.MailboxJobRequest{ID: "job", ContainerID: "source", ContainerSHA256: req.SHA256, Settings: productionstore.MailboxSettings{Dialect: "mboxrd", DestinationID: s.RootID()}}
	job, err := s.BeginMailboxJob(ctx, "one", request)
	require.NoError(t, err)
	claimed, err := s.ClaimMailboxJob(ctx)
	require.NoError(t, err)
	require.Equal(t, job.ID, claimed.ID)
	occurrence := productionstore.MailboxOccurrence{JobID: job.ID, Ordinal: 1, Outcome: "rejected", Reason: "synthetic malformed message", Location: productionstore.MailboxLocation{ContainerID: "source", Entry: "source.mbox", EntrySHA256: req.SHA256, Sequence: 1, Start: 0, End: 3, Separator: "From synthetic", RawSHA256: req.SHA256, Labels: []string{}}}
	require.NoError(t, s.CommitMailboxOccurrence(ctx, claimed.ID, claimed.Claim, occurrence, nil))
	pending := occurrence
	pending.Ordinal = 2
	pending.Outcome = "pending"
	pending.Reason = ""
	require.NoError(t, s.StartMailboxOccurrence(ctx, claimed.ID, claimed.Claim, pending))
	got, err := s.MailboxJob(ctx, "one", job.ID)
	require.NoError(t, err)
	require.Equal(t, int64(1), got.Checkpoint)
	require.Equal(t, int64(1), got.Rejected)
	require.NoError(t, s.CancelMailboxJob(ctx, "one", job.ID))
	canceled, err := s.MailboxJob(ctx, "one", job.ID)
	require.NoError(t, err)
	require.Equal(t, int64(1), canceled.Canceled)
	occurrence.Ordinal = 2
	require.Error(t, s.CommitMailboxOccurrence(ctx, claimed.ID, claimed.Claim, occurrence, nil))
	request.Settings.Dialect = "mboxo"
	_, err = s.ResumeMailboxJob(ctx, "one", request, false)
	require.Error(t, err)
	request.Settings.Dialect = "mboxrd"
	_, err = s.ResumeMailboxJob(ctx, "one", request, false)
	require.NoError(t, err)
	require.NoError(t, s.ResetMailboxClaims(ctx))
	newClaim, err := s.ClaimMailboxJob(ctx)
	require.NoError(t, err)
	require.NotEqual(t, claimed.Claim, newClaim.Claim)
	require.Error(t, s.CommitMailboxOccurrence(ctx, claimed.ID, claimed.Claim, occurrence, nil))
	require.NoError(t, s.FinishMailboxJob(ctx, newClaim.ID, newClaim.Claim, "partial", "segment limit", false))
	_, err = s.ResumeMailboxJob(ctx, "one", request, false)
	require.Error(t, err)
	next, err := s.ResumeMailboxJob(ctx, "one", request, true)
	require.NoError(t, err)
	require.Equal(t, int64(1), next.SegmentStart)
	require.Equal(t, job.CollectionID, next.CollectionID)

	lastClaim, err := s.ClaimMailboxJob(ctx)
	require.NoError(t, err)
	require.NoError(t, s.FinishMailboxJob(ctx, lastClaim.ID, lastClaim.Claim, "partial", "rejected messages", true))
	_, resumeErr := s.ResumeMailboxJob(ctx, "one", request, false)
	for _, err := range []error{resumeErr, s.CancelMailboxJob(ctx, "one", job.ID)} {
		require.ErrorIs(t, err, corestore.ErrMailboxConflict)
		require.ErrorContains(t, err, "already finished")
	}
}

func TestMailboxCheckpointFailureRollsBackMessageAndReceipt(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	f := storetest.NewEmailFixture(t, s, "seed.eml")
	source, err := photostore.EmailVersion(ctx, s.DB, f.Publication.ContentVersionID)
	require.NoError(t, err)
	c := productionstore.MailboxContainerRequest{ID: "source", Owner: "one", SHA256: source.BlobHash, Size: source.Size, Format: "mbox"}
	_, err = s.BeginMailboxContainer(ctx, c)
	require.NoError(t, err)
	require.NoError(t, s.PutMailboxChunk(ctx, c.Owner, c.ID, productionstore.MailboxChunk{Index: 0, SHA256: c.SHA256, Size: c.Size}))
	_, err = s.SealMailboxContainer(ctx, c.Owner, c.ID, c.SHA256, c.Size)
	require.NoError(t, err)
	_, err = s.BeginMailboxJob(ctx, c.Owner, productionstore.MailboxJobRequest{ID: "job", ContainerID: c.ID, ContainerSHA256: c.SHA256, Settings: productionstore.MailboxSettings{DestinationID: s.RootID()}})
	require.NoError(t, err)
	j, err := s.ClaimMailboxJob(ctx)
	require.NoError(t, err)
	require.NoError(t, s.RegisterMailboxArchive(ctx, productionstore.MailboxArchive{ID: "mailbox:" + j.CollectionID, Owner: c.Owner, Description: "Synthetic"}))
	settings, err := j.Settings.Canonical()
	require.NoError(t, err)
	location := productionstore.MailboxLocation{ContainerID: c.ID, Entry: "source.mbox", EntrySHA256: c.SHA256, Sequence: 1, End: c.Size, RawSHA256: c.SHA256, EMLSHA256: c.SHA256, EMLSize: c.Size, Separator: "From synthetic", Labels: []string{}}
	o := productionstore.MailboxOccurrence{JobID: j.ID, Ordinal: 1, Location: location}
	require.NoError(t, s.StartMailboxOccurrence(ctx, j.ID, j.Claim, o))
	p := productionstore.MailboxTransferPublication{Owner: c.Owner, Request: productionstore.MailboxTransferRequest{ArchiveID: "mailbox:" + j.CollectionID, Reference: "0:1", SHA256: c.SHA256, Size: c.Size, Settings: settings, DestinationID: s.RootID(), Name: "message.eml"}, Email: f.Publication, Location: &location}
	var before int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM nodes`).Scan(&before))
	storetest.MustExec(t, s.DB, `CREATE TRIGGER fail_mailbox_checkpoint BEFORE UPDATE ON mailbox_jobs BEGIN SELECT RAISE(ABORT,'synthetic checkpoint rollback'); END`)
	require.Error(t, s.CommitMailboxOccurrence(ctx, j.ID, j.Claim, o, &p))
	var after, receipts int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM nodes`).Scan(&after))
	require.Equal(t, before, after)
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM mailbox_transfer_receipts`).Scan(&receipts))
	require.Zero(t, receipts)
	unchanged, err := s.MailboxJob(ctx, c.Owner, j.ID)
	require.NoError(t, err)
	require.Zero(t, unchanged.Checkpoint)
	require.Equal(t, int64(1), unchanged.Pending)
	storetest.MustExec(t, s.DB, `DROP TRIGGER fail_mailbox_checkpoint`)
	require.NoError(t, s.CommitMailboxOccurrence(ctx, j.ID, j.Claim, o, &p))
	require.NoError(t, s.ValidateMetadata(ctx))
	var original []byte
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT occurrence_json FROM mailbox_occurrences WHERE job_id=?`, j.ID).Scan(&original))
	var changed productionstore.MailboxOccurrence
	require.NoError(t, json.Unmarshal(original, &changed))
	changed.Location.RawSHA256 = storetest.FakeHash("ab")
	raw, err := json.Marshal(changed)
	require.NoError(t, err)
	storetest.MustExec(t, s.DB, `UPDATE mailbox_occurrences SET occurrence_json=? WHERE job_id=?`, raw, j.ID)
	require.Error(t, s.ValidateMetadata(ctx), "occurrence and transfer location must agree exactly")
	storetest.MustExec(t, s.DB, `UPDATE mailbox_occurrences SET occurrence_json=? WHERE job_id=?`, original, j.ID)
	var originalReceipt []byte
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT receipt_json FROM mailbox_transfer_receipts`).Scan(&originalReceipt))
	for _, field := range []string{"hash", "size"} {
		t.Run("emitted_"+field, func(t *testing.T) {
			var receipt productionstore.MailboxTransferReceipt
			require.NoError(t, json.Unmarshal(originalReceipt, &receipt))
			require.NoError(t, json.Unmarshal(original, &changed))
			if field == "hash" {
				changed.Location.EMLSHA256 = storetest.FakeHash("ab")
			} else {
				changed.Location.EMLSize++
			}
			receipt.Location = &changed.Location
			rawOccurrence, marshalErr := json.Marshal(changed)
			require.NoError(t, marshalErr)
			rawReceipt, marshalErr := json.Marshal(receipt)
			require.NoError(t, marshalErr)
			_, updateErr := s.DB.ExecContext(t.Context(), `UPDATE mailbox_occurrences SET occurrence_json=? WHERE job_id=?`, rawOccurrence, j.ID)
			require.NoError(t, updateErr)
			_, updateErr = s.DB.ExecContext(t.Context(), `UPDATE mailbox_transfer_receipts SET receipt_json=?`, rawReceipt)
			require.NoError(t, updateErr)
			require.Error(t, s.ValidateMetadata(ctx), "matching locations must still identify the retained EML target")
		})
	}
	storetest.MustExec(t, s.DB, `UPDATE mailbox_occurrences SET occurrence_json=? WHERE job_id=?`, original, j.ID)
	storetest.MustExec(t, s.DB, `UPDATE mailbox_transfer_receipts SET receipt_json=?`, originalReceipt)
	require.NoError(t, s.ValidateMetadata(ctx))
}

// An upgrade can bring another email decoder. Starting over would import every
// message again, so a job that exists goes on; a new job needs the current one.
func TestMailboxJobResumesAfterDecoderChange(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	c := productionstore.MailboxContainerRequest{ID: "source", Owner: "one", SHA256: storetest.FakeHash("aa"), Size: 3, Format: "mbox"}
	_, err := s.BeginMailboxContainer(ctx, c)
	require.NoError(t, err)
	require.NoError(t, s.RecordRenditionBlob(ctx, c.SHA256, c.Size, corestore.BlobPhysical{Encoding: "raw", StoredBytes: c.Size, PackEligible: true, Created: true}))
	require.NoError(t, s.PutMailboxChunk(ctx, c.Owner, c.ID, productionstore.MailboxChunk{Index: 0, SHA256: c.SHA256, Size: c.Size}))
	_, err = s.SealMailboxContainer(ctx, c.Owner, c.ID, c.SHA256, c.Size)
	require.NoError(t, err)
	job, err := s.BeginMailboxJob(ctx, c.Owner, productionstore.MailboxJobRequest{ID: "job", ContainerID: c.ID, ContainerSHA256: c.SHA256, Settings: productionstore.MailboxSettings{DestinationID: s.RootID()}})
	require.NoError(t, err)
	require.NoError(t, s.CancelMailboxJob(ctx, c.Owner, job.ID))
	older := job.MailboxJobRequest
	recipe := func(value string) {
		storetest.MustExec(t, s.DB, `UPDATE mailbox_jobs SET job_json=replace(job_json,?,?)`, older.Settings.Recipe, value)
		older.Settings.Recipe = value
	}
	recipe("docbank-mailbox/v0:older-decoder")
	_, err = s.ResumeMailboxJob(ctx, c.Owner, older, false)
	require.ErrorIs(t, err, corestore.ErrMailboxConflict, "another mailbox format counts positions differently")

	recipe("docbank-mailbox/v1:older-decoder")
	resumed, err := s.ResumeMailboxJob(ctx, c.Owner, older, false)
	require.NoError(t, err)
	require.Equal(t, productionstore.MailboxJobQueued, resumed.State)
	// Idempotent retries of an existing v1 job succeed with either its original recipe or an omitted recipe.
	retriedExplicit, err := s.BeginMailboxJob(ctx, c.Owner, older)
	require.NoError(t, err)
	require.Equal(t, job.ID, retriedExplicit.ID)
	omitted := older
	omitted.Settings.Recipe = ""
	retriedOmitted, err := s.BeginMailboxJob(ctx, c.Owner, omitted)
	require.NoError(t, err)
	require.Equal(t, job.ID, retriedOmitted.ID)
	older.ID = "new"
	_, err = s.BeginMailboxJob(ctx, c.Owner, older)
	require.ErrorIs(t, err, corestore.ErrMailboxConflict)
}

func TestMailboxCompleteCannotHidePendingOccurrence(t *testing.T) {
	t.Parallel()
	j := productionstore.MailboxJob{ID: "job", ContainerID: "source", ContainerSHA256: storetest.FakeHash("aa"), Settings: productionstore.MailboxSettings{DestinationID: 1}, Owner: "one", State: "complete", CollectionID: "11111111-1111-4111-8111-111111111111", StartedAt: "2026-09-12T00:00:00.000000000Z", Checkpoint: 1, Imported: 1, Pending: 1, ScannedTail: true}
	require.Error(t, productionstore.ValidateMailboxJob(j))
}

func TestMailboxLabelTagsRemainAvailableWhileJobIsActive(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"ordinary", "audited"} {
		t.Run(mode, func(t *testing.T) {
			s := storetest.New(t)
			ctx := t.Context()
			if mode == "audited" {
				storetest.SeedInitialAuditAuthority(t, s, s.RootID())
			}
			c := productionstore.MailboxContainerRequest{ID: "source", Owner: "one", SHA256: storetest.FakeHash("aa"), Size: 3, Format: "mbox"}
			_, err := s.BeginMailboxContainer(ctx, c)
			require.NoError(t, err)
			require.NoError(t, s.RecordRenditionBlob(ctx, c.SHA256, c.Size, corestore.BlobPhysical{Encoding: "raw", StoredBytes: c.Size, PackEligible: true, Created: true}))
			require.NoError(t, s.PutMailboxChunk(ctx, c.Owner, c.ID, productionstore.MailboxChunk{Index: 0, SHA256: c.SHA256, Size: c.Size}))
			_, err = s.SealMailboxContainer(ctx, c.Owner, c.ID, c.SHA256, c.Size)
			require.NoError(t, err)
			request := productionstore.MailboxJobRequest{ID: "job", ContainerID: c.ID, ContainerSHA256: c.SHA256, Settings: productionstore.MailboxSettings{
				DestinationID: s.RootID(), LabelTags: map[string]string{"Project": "00000000-0000-4000-8000-000000000001"},
			}}
			_, err = s.BeginMailboxJob(ctx, c.Owner, request)
			require.ErrorIs(t, err, corestore.ErrNotFound)
			_, err = s.MailboxJob(ctx, c.Owner, request.ID)
			require.ErrorIs(t, err, corestore.ErrNotFound)

			tag := storetest.MustTag(t, s, "Project")
			request.Settings.LabelTags["Project"] = tag.ID
			_, err = s.BeginMailboxJob(ctx, c.Owner, request)
			require.NoError(t, err)
			_, err = s.DeleteTag(ctx, tag.ID, tag.Revision)
			require.ErrorIs(t, err, corestore.ErrMailboxConflict)
			job, err := s.ClaimMailboxJob(ctx)
			require.NoError(t, err)
			_, err = s.DeleteTag(ctx, tag.ID, tag.Revision)
			require.ErrorIs(t, err, corestore.ErrMailboxConflict)
			unrelated := storetest.MustTag(t, s, "Unrelated")
			_, err = s.DeleteTag(ctx, unrelated.ID, unrelated.Revision)
			require.NoError(t, err)

			require.NoError(t, s.FinishMailboxJob(ctx, job.ID, job.Claim, "partial", "segment limit", false))
			_, err = s.DeleteTag(ctx, tag.ID, tag.Revision)
			require.NoError(t, err)
			_, err = s.ResumeMailboxJob(ctx, c.Owner, request, true)
			require.ErrorIs(t, err, corestore.ErrNotFound)
			job, err = s.MailboxJob(ctx, c.Owner, request.ID)
			require.NoError(t, err)
			require.Equal(t, "partial", job.State)
		})
	}
}

func TestMailboxOccurrencesOutcomeFilteringAndSummaryBounds(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	req := productionstore.MailboxContainerRequest{ID: "source", Owner: "one", SHA256: storetest.FakeHash("aa"), Size: 3, Format: "mbox"}
	_, err := s.BeginMailboxContainer(ctx, req)
	require.NoError(t, err)
	require.NoError(t, s.RecordRenditionBlob(ctx, req.SHA256, 3, corestore.BlobPhysical{Encoding: "raw", StoredBytes: 3, PackEligible: true, Created: true}))
	require.NoError(t, s.PutMailboxChunk(ctx, "one", "source", productionstore.MailboxChunk{Index: 0, SHA256: req.SHA256, Size: 3}))
	_, err = s.SealMailboxContainer(ctx, "one", "source", req.SHA256, 3)
	require.NoError(t, err)
	jobReq := productionstore.MailboxJobRequest{ID: "job", ContainerID: "source", ContainerSHA256: req.SHA256, Settings: productionstore.MailboxSettings{Dialect: "mboxrd", DestinationID: s.RootID()}}
	_, err = s.BeginMailboxJob(ctx, "one", jobReq)
	require.NoError(t, err)
	claimed, err := s.ClaimMailboxJob(ctx)
	require.NoError(t, err)

	loc := productionstore.MailboxLocation{ContainerID: "source", Entry: "source.mbox", EntrySHA256: req.SHA256, Sequence: 1, Start: 0, End: 3, Separator: "From synthetic", RawSHA256: req.SHA256, Labels: []string{}}
	// Oversized summary fields are rejected by store validation.
	tooLong := productionstore.MailboxOccurrence{JobID: claimed.ID, Ordinal: 1, Outcome: "rejected", Reason: "too large", Subject: strings.Repeat("a", 513), Location: loc}
	require.ErrorIs(t, s.CommitMailboxOccurrence(ctx, claimed.ID, claimed.Claim, tooLong, nil), productionstore.ErrMailboxInvalid)

	for ord := int64(1); ord <= 3; ord++ {
		loc.Sequence = ord
		o := productionstore.MailboxOccurrence{JobID: claimed.ID, Ordinal: ord, Outcome: "rejected", Reason: "message is empty", Subject: "Rejected subject", From: "sender@example.test", Date: "Sat, 12 Sep 2026 10:00:00 +0000", Location: loc}
		require.NoError(t, s.CommitMailboxOccurrence(ctx, claimed.ID, claimed.Claim, o, nil))
	}
	loc.Sequence = 4
	pending := productionstore.MailboxOccurrence{JobID: claimed.ID, Ordinal: 4, Location: loc}
	require.NoError(t, s.StartMailboxOccurrence(ctx, claimed.ID, claimed.Claim, pending))

	rejected, err := s.MailboxOccurrencesWithOutcome(ctx, "one", claimed.ID, 0, 10, "rejected")
	require.NoError(t, err)
	require.Len(t, rejected, 3)
	require.Equal(t, "Rejected subject", rejected[0].Subject)

	pendingRows, err := s.MailboxOccurrencesWithOutcome(ctx, "one", claimed.ID, 0, 1, "pending")
	require.NoError(t, err)
	require.Len(t, pendingRows, 1)
	require.Equal(t, int64(4), pendingRows[0].Ordinal)
	require.Equal(t, "pending", pendingRows[0].Outcome)

	canceledRows, err := s.MailboxOccurrencesWithOutcome(ctx, "one", claimed.ID, 0, 1, "canceled")
	require.NoError(t, err)
	require.Empty(t, canceledRows)

	require.NoError(t, s.CancelMailboxJob(ctx, "one", claimed.ID))
	canceledRows, err = s.MailboxOccurrencesWithOutcome(ctx, "one", claimed.ID, 0, 1, "canceled")
	require.NoError(t, err)
	require.Len(t, canceledRows, 1)
	require.Equal(t, int64(4), canceledRows[0].Ordinal)
	require.Equal(t, "canceled", canceledRows[0].Outcome)

	pendingRows, err = s.MailboxOccurrencesWithOutcome(ctx, "one", claimed.ID, 0, 1, "pending")
	require.NoError(t, err)
	require.Empty(t, pendingRows)

	// Export and restore preserves rejected summaries.
	var backup bytes.Buffer
	require.NoError(t, s.ExportMetadata(ctx, &backup))
	restored := storetest.New(t)
	require.NoError(t, restored.ImportMetadata(ctx, &backup))
	restoredRejected, err := restored.MailboxOccurrencesWithOutcome(ctx, "one", claimed.ID, 0, 10, "rejected")
	require.NoError(t, err)
	require.Equal(t, rejected, restoredRejected)
}
