package peoplestore_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func checkDocumentEventCoverageReportUsesOnlyFreshCurrentFileHeads(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)

	empty, err := s.DocumentEventCoverageReport(t.Context())
	require.NoError(t, err)
	assert.Zero(t, empty.Selected)
	assert.Zero(t, documentEventStateCount(t, s), "an empty report must remain read-only")

	node := storetest.MustFile(t, s, s.RootID(), "current.txt", storetest.FakeHash("a11"), 1, "text/plain")
	oldVersionID := node.CurrentVersionID
	oldTarget := storetest.RequireDocumentEventTarget(t, s, oldVersionID)
	oldRecord := coverageDocumentEventRecord(t, s.VaultID(), oldVersionID, "a12", "created", false)
	_, err = s.PublishDocumentEvents(t.Context(), oldTarget, querystore.DocumentEventsDeriverFingerprint,
		storetest.RequireDocumentEventInputsSHA256(t, s, oldTarget), storetest.MustMarshalDocumentEvents(t, oldRecord))
	require.NoError(t, err)

	node, current := storetest.MustReplace(t, s, node.ID, node.Revision,
		storetest.FakeHash("b21"), 1, "text/plain")
	require.Equal(t, current.ID, node.CurrentVersionID)

	coverage, err := s.DocumentEventCoverageReport(t.Context())
	require.NoError(t, err)
	assert.Equal(t, int64(1), coverage.Selected)
	assert.Zero(t, coverage.Indexed, "an indexed retained version must not cover its replacement")
	assert.Equal(t, int64(1), coverage.Pending)
	assert.Equal(t, int64(1), coverage.MissingMetadata)
	assert.Equal(t, int64(1), coverage.UnboundProvenance)

	currentTarget := storetest.RequireDocumentEventTarget(t, s, current.ID)
	currentRecord := coverageDocumentEventRecord(t, s.VaultID(), current.ID,
		"b22", "vault_recorded", true)
	currentRecord.Diagnostics = append(currentRecord.Diagnostics, document.DocumentEventDiagnosticV1{
		Code: "calendar_dates_omitted", Detail: "Some dates were omitted.", SourceKey: "metadata/safe/calendar",
	})
	currentDigest := storetest.RequireDocumentEventInputsSHA256(t, s, currentTarget)
	_, err = s.PublishDocumentEvents(t.Context(), currentTarget, querystore.DocumentEventsDeriverFingerprint,
		currentDigest, storetest.MustMarshalDocumentEvents(t, currentRecord))
	require.NoError(t, err)

	coverage, err = s.DocumentEventCoverageReport(t.Context())
	require.NoError(t, err)
	assert.Equal(t, int64(1), coverage.Indexed)
	assert.Zero(t, coverage.Pending)
	assert.Equal(t, int64(2), coverage.InvalidDates)
	assert.Equal(t, int64(1), coverage.OperationalFallbacks)

	storetest.MustExec(t, s.DB, `INSERT INTO document_event_dirty(content_version_id,revision,reason)
		VALUES($1,1,'test')`, current.ID)
	coverage, err = s.DocumentEventCoverageReport(t.Context())
	require.NoError(t, err)
	assert.Equal(t, int64(1), coverage.Pending, "a mismatched dirty revision is pending")
	currentTarget = storetest.RequireDocumentEventTarget(t, s, current.ID)
	_, err = s.PublishDocumentEvents(t.Context(), currentTarget, querystore.DocumentEventsDeriverFingerprint,
		currentDigest, storetest.MustMarshalDocumentEvents(t, currentRecord))
	require.NoError(t, err)

	storetest.MustExec(t, s.DB, `UPDATE document_event_attempts SET inputs_sha256=$1
		WHERE content_version_id=$2`, storetest.FakeHash("b23"), current.ID)
	coverage, err = s.DocumentEventCoverageReport(t.Context())
	require.NoError(t, err)
	assert.Equal(t, int64(1), coverage.Pending, "a head and attempt digest mismatch is pending")
	storetest.MustExec(t, s.DB, `UPDATE document_event_attempts SET inputs_sha256=$1
		WHERE content_version_id=$2`, currentDigest, current.ID)

	storetest.MustExec(t, s.DB, `DELETE FROM document_event_heads WHERE content_version_id=$1`, current.ID)
	coverage, err = s.DocumentEventCoverageReport(t.Context())
	require.NoError(t, err)
	assert.Zero(t, coverage.Indexed, "an attempt without its matching head is pending")
	assert.Equal(t, int64(1), coverage.Pending)
	assert.Zero(t, coverage.InvalidDates, "only fresh attempt diagnostics are counted")
	assert.Zero(t, coverage.OperationalFallbacks, "only a fresh selected primary counts")
}

func checkDocumentEventCoverageReportsFreshTerminalStates(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	failed := storetest.MustFile(t, s, s.RootID(), "failed.txt", storetest.FakeHash("e51"), 1, "text/plain")
	unavailable := storetest.MustFile(t, s, s.RootID(), "unavailable.txt", storetest.FakeHash("e52"), 1, "text/plain")
	_, err := s.StartDocumentEventRebuild(t.Context(),
		"90000000-0000-4000-8000-000000000009", storetest.FakeHash("e53"))
	require.NoError(t, err)
	failedTarget := storetest.RequireDocumentEventTarget(t, s, failed.CurrentVersionID)
	unavailableTarget := storetest.RequireDocumentEventTarget(t, s, unavailable.CurrentVersionID)
	require.NoError(t, s.RecordDocumentEventAttempt(t.Context(), failedTarget,
		storetest.RequireDocumentEventInputsSHA256(t, s, failedTarget), "failed", []byte(`[]`)))
	require.NoError(t, s.RecordDocumentEventAttempt(t.Context(), unavailableTarget,
		storetest.RequireDocumentEventInputsSHA256(t, s, unavailableTarget), "unavailable", []byte(`[]`)))

	coverage, err := s.DocumentEventCoverageReport(t.Context())
	require.NoError(t, err)
	assert.Equal(t, int64(2), coverage.Selected)
	assert.Equal(t, int64(1), coverage.Failed)
	assert.Equal(t, int64(1), coverage.Unavailable)
	assert.Zero(t, coverage.Pending)

	_, err = s.BumpDocumentEventInputEpoch(t.Context(), querystore.DocumentEventsDeriverFingerprint)
	require.NoError(t, err)
	coverage, err = s.DocumentEventCoverageReport(t.Context())
	require.NoError(t, err)
	assert.Zero(t, coverage.Failed)
	assert.Zero(t, coverage.Unavailable)
	assert.Equal(t, int64(2), coverage.Pending, "terminal attempts from an older epoch are pending")
}

func checkOlderCompleteReceiptCanCoexistWithNewerPendingCurrentCoverage(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	node := storetest.MustFile(t, s, s.RootID(), "epoch-relative.txt", storetest.FakeHash("c31"), 1, "text/plain")
	older, err := s.StartDocumentEventRebuild(t.Context(),
		"60000000-0000-4000-8000-000000000006", storetest.FakeHash("c32"))
	require.NoError(t, err)
	require.Equal(t, int64(2), older.TargetEpoch)
	target := storetest.RequireDocumentEventTarget(t, s, node.CurrentVersionID)
	record := coverageDocumentEventRecord(t, s.VaultID(), node.CurrentVersionID,
		"c33", "created", false)
	_, err = s.PublishDocumentEvents(t.Context(), target, querystore.DocumentEventsDeriverFingerprint,
		storetest.RequireDocumentEventInputsSHA256(t, s, target), storetest.MustMarshalDocumentEvents(t, record))
	require.NoError(t, err)

	newer, err := s.StartDocumentEventRebuild(t.Context(),
		"70000000-0000-4000-8000-000000000007", storetest.FakeHash("c34"))
	require.NoError(t, err)
	require.Equal(t, int64(3), newer.TargetEpoch)
	require.NoError(t, s.RefreshDocumentEventBuilds(t.Context()))

	older, err = s.DocumentEventBuild(t.Context(), older.OperationID)
	require.NoError(t, err)
	assert.Equal(t, "completed", older.State,
		"a matching attempt at the receipt target epoch completes that receipt")
	newer, err = s.DocumentEventBuild(t.Context(), newer.OperationID)
	require.NoError(t, err)
	assert.Equal(t, "running", newer.State)
	coverage, err := s.DocumentEventCoverageReport(t.Context())
	require.NoError(t, err)
	assert.Equal(t, int64(3), coverage.InputEpoch)
	assert.Equal(t, int64(1), coverage.Pending,
		"current coverage remains pending until the newest epoch is published")
	assert.Zero(t, coverage.Indexed)
}

func TestDocumentEventCoverageRequiresF10MetadataContract(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	node := storetest.MustFile(t, s, s.RootID(), "metadata-contract.txt", storetest.FakeHash("d41"), 1, "text/plain")
	storetest.MustExec(t, s.DB, `INSERT INTO source_metadata_generations(
		generation_id,source_sha256,contract_version,extractor_fingerprint,
		canonical_json,checksum,created_at) VALUES(?,?,?,?,?,?,?)`,
		"80000000-0000-4000-8000-000000000008", node.BlobHash, "not-f10",
		storetest.FakeHash("d42"), []byte(`{}`), storetest.FakeHash("d43"), corestore.NowRFC3339())
	storetest.MustExec(t, s.DB, `INSERT INTO source_metadata_heads(source_sha256,generation_id,published_at)
		VALUES(?,?,?)`, node.BlobHash, "80000000-0000-4000-8000-000000000008", corestore.NowRFC3339())

	coverage, err := s.DocumentEventCoverageReport(t.Context())
	require.NoError(t, err)
	assert.Equal(t, int64(1), coverage.MissingMetadata,
		"a head for another contract is not an active F10 generation")
}

func coverageDocumentEventRecord(
	t *testing.T, vaultID, versionID, digestSeed string, dateKind document.DateKind, invalid bool,
) document.DocumentEventsV1 {
	t.Helper()
	record := storetest.DocumentEventRecord(t, vaultID, versionID, digestSeed)
	event := &record.Events[0]
	event.DateKind = dateKind
	event.EventID = document.DocumentEventID(vaultID, versionID, event.SourceKey, event.DateKind,
		event.DateValue, event.Precision, event.TimezoneKind, event.EvidenceSHA256)
	record.Primaries = []document.DocumentEventPrimaryV1{
		{EventID: event.EventID, Reason: "synthetic", RuleID: "primary-rule/v1", ScopeClass: "vault", Disclosure: "full"},
		{EventID: event.EventID, Reason: "synthetic", RuleID: "primary-rule/v1", ScopeClass: "vault", Disclosure: "safe"},
	}
	if invalid {
		record.Diagnostics = []document.DocumentEventDiagnosticV1{{
			Code: "date_unparseable", Detail: "safe synthetic diagnostic", SourceKey: "metadata/safe/created",
		}}
	}
	return record
}
