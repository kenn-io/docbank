package processingstore_test

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/canonical"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func checkMediaSourcesPageSelectsNewestVisibleOccurrences(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	require.NoError(t, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		for _, source := range []string{"a", "b", "c", "d", "e"} {
			id := strings.Repeat(source, 64)
			_, err := tx.ExecContext(ctx, `INSERT INTO media_sources VALUES($1,$2,$3,$4,$5,$6)`,
				id, "remote_recording", "url", "synthetic", id, "2024-01-01T00:00:00Z")
			if err != nil {
				return err
			}
			receipt, err := canonical.Marshal(processingstore.MediaPublicationReceipt{
				VaultUID: s.VaultID(), SourceID: id, OperationID: "operation-" + source,
				OperationState: "succeeded", CoverageState: "unprocessed", Outcome: "unsupported",
			})
			if err != nil {
				return err
			}
			err = processingstore.InsertMediaOperationTx(ctx, tx, processingstore.MetadataMediaOperation{OperationID: "operation-" + source, Principal: "operator:test", Verb: "submit_remote_recording", RequestSHA256: id, SourceID: &id, ReceiptJSON: string(receipt), CreatedAt: "2024-01-01T00:00:00Z", UpdatedAt: "2024-01-01T00:00:00Z"}, s.PostgresSchema != "")

			if err != nil {
				return err
			}
		}
		for _, occurrence := range []struct {
			id, source, principal, stamp string
			visible                      int
		}{
			{"a-other", "a", "operator:other", "2024-01-01", 1},
			{"b-zz-old", "b", "operator:test", "2024-01-01", 1},
			{"b-new-a", "b", "operator:test", "2024-01-02", 1},
			{"b-new-z", "b", "operator:test", "2024-01-02", 1},
			{"b-revoked", "b", "operator:test", "2024-01-03", 0},
			{"b-other", "b", "operator:other", "2024-01-04", 1},
			{"c-revoked", "c", "operator:test", "2024-01-01", 0},
			{"d-visible", "d", "operator:test", "2024-01-01", 1},
			{"e-visible", "e", "operator:test", "2024-01-01", 1},
		} {
			var revoked any
			if occurrence.visible == 0 {
				revoked = "2024-01-05T00:00:00Z"
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO media_occurrences VALUES($1,$2,NULL,$3,$4,'1',$5,'','','{}',$6,$7,$8)`,
				occurrence.id, strings.Repeat(occurrence.source, 64), occurrence.principal,
				occurrence.id, occurrence.id+".wav", occurrence.visible, occurrence.stamp+"T00:00:00Z", revoked)
			if err != nil {
				return err
			}
		}
		return nil
	}))
	for _, page := range []struct {
		after       string
		sources     []string
		occurrences []string
		more        bool
	}{
		{"", []string{"b", "d"}, []string{"b-new-z", "d-visible"}, true},
		{strings.Repeat("d", 64), []string{"e"}, []string{"e-visible"}, false},
		{strings.Repeat("e", 64), nil, nil, false},
	} {
		items, total, more, err := s.MediaSources(ctx, "operator:test", page.after, 2)
		require.NoError(t, err)
		require.Equal(t, 3, total)
		require.Equal(t, page.more, more)
		require.Len(t, items, len(page.sources))
		for i, item := range items {
			require.Equal(t, strings.Repeat(page.sources[i], 64), item.SourceID)
			require.Equal(t, page.occurrences[i], item.OccurrenceID)
			require.Equal(t, page.occurrences[i]+".wav", item.Filename)
			require.Empty(t, item.SourceVersionID)
			require.Empty(t, item.ContentVersionID)
			require.Equal(t, "operation-"+page.sources[i], item.Receipt.OperationID)
		}
	}
}

func checkMediaSourceVersionSelectsTheExactVisibleRevision(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	first := storetest.MustFile(t, s, s.RootID(), "first.wav", storetest.FakeHash("a1"), 11, "audio/wav")
	second := storetest.MustFile(t, s, s.RootID(), "second.wav", storetest.FakeHash("b2"), 12, "audio/wav")
	sourceID := strings.Repeat("a", 64)
	storetest.MustExec(t, s.DB, `INSERT INTO media_sources VALUES($1,$2,$3,$4,$5,$6)`, sourceID, "supplied_media", "", "", sourceID, corestore.NowRFC3339())
	require.NoError(t, declareTestOccurrence(ctx, s, processingstore.MediaOccurrenceInput{
		ID: "occurrence-a", SourceID: sourceID, Principal: "operator:test", Ref: "call-a", Revision: "1", MessageJSON: "{}",
	}))
	require.NoError(t, s.PublishMediaSourceVersion(ctx, processingstore.MediaSourceVersionInput{
		ID: "source-version-a", SourceID: sourceID, Revision: 1, ContentVersionID: first.CurrentVersionID,
		CaptureJSON: "{}", BindOccurrenceIDs: []string{"occurrence-a"},
	}))
	require.NoError(t, declareTestOccurrence(ctx, s, processingstore.MediaOccurrenceInput{
		ID: "occurrence-b", SourceID: sourceID, Principal: "operator:test", Ref: "call-b", Revision: "1", MessageJSON: "{}",
	}))
	require.NoError(t, s.PublishMediaSourceVersion(ctx, processingstore.MediaSourceVersionInput{
		ID: "source-version-b", SourceID: sourceID, Revision: 2, ContentVersionID: second.CurrentVersionID,
		CaptureJSON: "{}", ExpectedHeadRevision: 1, BindOccurrenceIDs: []string{"occurrence-b"},
	}))
	for _, receipt := range []struct {
		versionID, contentVersionID, occurrenceID, operationID, requestHash, createdAt string
	}{
		{"", first.CurrentVersionID, "occurrence-a", "operation-retention", strings.Repeat("c", 64), "2023-01-01T00:00:00Z"},
		{"source-version-a", first.CurrentVersionID, "occurrence-a", "operation-a", strings.Repeat("a", 64), "2024-01-01T00:00:00Z"},
		{"source-version-b", second.CurrentVersionID, "occurrence-b", "operation-b", strings.Repeat("b", 64), "2024-01-02T00:00:00Z"},
	} {
		publication := processingstore.MediaPublicationReceipt{VaultUID: s.VaultID(), SourceID: sourceID,
			SourceVersionID: receipt.versionID, ContentVersionID: receipt.contentVersionID,
			OccurrenceID: receipt.occurrenceID, OperationID: receipt.operationID,
			OperationState: "succeeded", CoverageState: "unprocessed"}
		raw, err := canonical.Marshal(publication)
		require.NoError(t, err)
		err = s.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
			return processingstore.InsertMediaOperationTx(t.Context(), tx, processingstore.MetadataMediaOperation{OperationID: receipt.operationID, Principal: "operator:test", Verb: "submit_supplied_media", RequestSHA256: receipt.requestHash, SourceID: &sourceID, ReceiptJSON: string(raw), CreatedAt: receipt.createdAt, UpdatedAt: receipt.createdAt}, s.PostgresSchema != "")
		})
		require.NoError(t, err)
	}

	exact, err := s.MediaSourceVersion(ctx, "operator:test", sourceID, "source-version-a")
	require.NoError(t, err)
	require.Equal(t, "source-version-a", exact.SourceVersionID)
	require.Equal(t, first.CurrentVersionID, exact.ContentVersionID)
	require.Equal(t, "source-version-a", exact.Receipt.SourceVersionID)
	keys := []processingstore.MediaSourceVersionKey{{SourceID: sourceID, SourceVersionID: "source-version-a"}, {SourceID: sourceID, SourceVersionID: "source-version-b"}, {SourceID: sourceID, SourceVersionID: "hidden-version"}}
	batch, err := s.MediaSourceVersions(ctx, "operator:test", keys)
	require.NoError(t, err)
	require.Len(t, batch, 2)
	require.Equal(t, exact, batch[keys[0]])
	secondExact, err := s.MediaSourceVersion(ctx, "operator:test", sourceID, "source-version-b")
	require.NoError(t, err)
	require.Equal(t, secondExact, batch[keys[1]])

	latest, err := s.MediaSource(ctx, "operator:test", sourceID)
	require.NoError(t, err)
	require.Equal(t, "source-version-b", latest.SourceVersionID)
	require.Equal(t, "source-version-b", latest.Receipt.SourceVersionID)
	page, total, more, err := s.MediaSources(ctx, "operator:test", "", 10)
	require.NoError(t, err)
	require.Equal(t, 1, total)
	require.False(t, more)
	require.Equal(t, []processingstore.MediaSourceProjection{latest}, page)

	for i := range 3 {
		for _, verb := range []string{"submit_supplied_media", "retry_media"} {
			operationID := fmt.Sprintf("history-%d-%s", i, verb)
			receipt := processingstore.MediaPublicationReceipt{VaultUID: s.VaultID(), SourceID: sourceID, SourceVersionID: fmt.Sprintf("historical-version-%d", i), OperationID: operationID, ProcessingProfile: "speech"}
			raw, err := canonical.Marshal(receipt)
			require.NoError(t, err)
			historical := strings.TrimSuffix(string(raw), "}") + `,"unrelated_historical_field":true}`
			err = s.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
				return processingstore.InsertMediaOperationTx(t.Context(), tx, processingstore.MetadataMediaOperation{OperationID: operationID, Principal: "operator:test", Verb: verb, RequestSHA256: storetest.FakeHash("c3"), SourceID: &sourceID, ReceiptJSON: historical, CreatedAt: "2022-01-01T00:00:00Z", UpdatedAt: "2022-01-01T00:00:00Z"}, s.PostgresSchema != "")
			})
			require.NoError(t, err)
		}
	}
	retries := map[string]string{"source-version-a": "11111111-1111-4111-8111-111111111111", "source-version-b": "22222222-2222-4222-8222-222222222222"}
	for version, operationID := range retries {
		_, err = s.QueueMediaRetry(ctx, processingstore.MediaOperation{ID: operationID, Principal: "operator:test", Verb: "retry_media", RequestSHA256: storetest.FakeHash("d4"), SourceID: sourceID}, processingstore.MediaPublicationReceipt{VaultUID: s.VaultID(), SourceID: sourceID, SourceVersionID: version, OperationID: operationID, ProcessingProfile: "speech"})
		require.NoError(t, err)
	}
	storetest.MustExec(t, s.DB, `UPDATE media_operations SET updated_at='2030-01-01T00:00:00Z' WHERE operation_id='operation-retention'`)
	latest, err = s.MediaSource(ctx, "operator:test", sourceID)
	require.NoError(t, err, "unrelated historical receipts are excluded before decoding")
	require.Equal(t, "source-version-b", latest.SourceVersionID)
	require.Equal(t, "operation-retention", latest.Receipt.OperationID, "listing keeps the single source-wide latest retention")
	require.Len(t, latest.ProcessingReceipts, 1)
	require.Equal(t, retries["source-version-b"], latest.ProcessingReceipts[0].OperationID)
	page, _, _, err = s.MediaSources(ctx, "operator:test", "", 10)
	require.NoError(t, err)
	require.Equal(t, []processingstore.MediaSourceProjection{latest}, page)
	batch, err = s.MediaSourceVersions(ctx, "operator:test", keys)
	require.NoError(t, err)
	for _, key := range keys[:2] {
		require.Equal(t, key.SourceVersionID, batch[key].Receipt.SourceVersionID, "an exact receipt precedes a newer source-wide fallback")
		require.Len(t, batch[key].ProcessingReceipts, 1)
		require.Equal(t, retries[key.SourceVersionID], batch[key].ProcessingReceipts[0].OperationID)
	}
	_, err = s.MediaSourceVersion(ctx, "operator:test", sourceID, "hidden-version")
	require.ErrorIs(t, err, corestore.ErrNotFound)
}
