package auditstore_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/auditstore"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/storetest"
)

func TestAuditHistoryListingErrorsIdentifyTarget(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	storetest.SeedInitialAuditAuthority(t, s, s.RootID())
	storetest.MustExec(t, s.DB, `UPDATE audit_records SET record_json='invalid' WHERE kind='event'`)

	_, err := s.AuditHistory(t.Context(), s.RootID(), 1, "")
	require.ErrorContains(t, err, fmt.Sprintf("listing audit history for node %d", s.RootID()))
	_, err = s.AuditScopeHistory(t.Context(), storetest.TestAuditScopeID, 1, "")
	require.ErrorContains(t, err, "listing audit scope "+storetest.TestAuditScopeID+" history")
}

func TestAuditHistoryPagesCanonicalNodeEvents(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	taxes := storetest.MustDir(t, s, s.RootID(), "Taxes")
	outside := storetest.MustDir(t, s, s.RootID(), "Outside")
	plan, err := s.PreviewInitialAudit(t.Context(), taxes.ID, "cli", nil)
	require.NoError(t, err)
	status, err := s.EnableInitialAudit(t.Context(), plan)
	require.NoError(t, err)
	require.Len(t, status.Scopes, 1)
	enrollment, err := s.AuditHistory(t.Context(), taxes.ID, 10, "")
	require.NoError(t, err)
	require.Len(t, enrollment.Items, 1)
	assert.Equal(t, "audit_enroll", enrollment.Items[0].Kind)

	destination := storetest.MustDir(t, s, taxes.ID, "2027")
	file := storetest.MustFile(t, s, taxes.ID, "return.txt", storetest.FakeHash("a710"), 7, "text/plain")
	moved := storetest.MustMove(t, s, file.ID, destination.ID, file.Name, file.Revision)

	first, err := s.AuditHistory(t.Context(), file.ID, 2, "")
	require.NoError(t, err)
	assert.Equal(t, file.ID, first.Node.ID)
	assert.Equal(t, "/Taxes/2027/return.txt", first.Path)
	assert.Equal(t, 4, first.Total)
	require.Len(t, first.Items, 2)
	assert.Equal(t, "node_path", first.Items[0].Kind)
	require.NotNil(t, first.Items[0].OldPath)
	require.NotNil(t, first.Items[0].NewPath)
	assert.Equal(t, "/Taxes/return.txt", first.Items[0].OldPath.Path)
	assert.Equal(t, "live", first.Items[0].OldPath.State)
	assert.Equal(t, "/Taxes/2027/return.txt", first.Items[0].NewPath.Path)
	assert.Equal(t, "live", first.Items[0].NewPath.State)
	assert.Equal(t, status.Scopes[0].ID, first.Items[0].ScopeID)
	assert.Equal(t, moved.Revision, first.Items[0].ResultingNodeRevision)
	assert.Equal(t, "node_create", first.Items[1].Kind)
	require.NotEmpty(t, first.NextCursor)
	require.NoError(t, auditstore.ValidateAuditHistoryCursor(first.NextCursor, file.ID))

	second, err := s.AuditHistory(t.Context(), file.ID, 2, first.NextCursor)
	require.NoError(t, err)
	assert.Equal(t, first.Total, second.Total)
	require.Len(t, second.Items, 2)
	assert.Equal(t, "content_create", second.Items[0].Kind)
	assert.Equal(t, "audit_inherit", second.Items[1].Kind)
	assert.Empty(t, second.NextCursor)

	all, err := s.AuditHistory(t.Context(), file.ID, 500, "")
	require.NoError(t, err)
	var paged []auditstore.AuditEvent
	cursor := ""
	for i, event := range all.Items {
		page, err := s.AuditHistory(t.Context(), file.ID, 1, cursor)
		require.NoError(t, err)
		require.Equal(t, all.Total, page.Total)
		require.Len(t, page.Items, 1)
		paged = append(paged, page.Items...)
		wantCursor := ""
		if i+1 < len(all.Items) {
			wantCursor = auditstore.EncodeAuditHistoryCursor(auditstore.AuditHistoryCursor{
				NodeID: file.ID, Sequence: event.OperationSequence, Ordinal: event.Ordinal, EventID: event.ID,
			})
		}
		require.Equal(t, wantCursor, page.NextCursor)
		cursor = page.NextCursor
	}
	require.Equal(t, all.Items, paged)

	byPath, err := s.AuditHistoryPath(
		t.Context(), "/Taxes/2027/return.txt", 10, "",
	)
	require.NoError(t, err)
	assert.Equal(t, first.Total, byPath.Total)
	assert.Equal(t, file.ID, byPath.Node.ID)

	_, err = s.AuditHistory(t.Context(), outside.ID, 10, "")
	require.ErrorIs(t, err, corestore.ErrAuditNotEnrolled)
	_, err = s.AuditHistory(t.Context(), file.ID, 10,
		auditstore.EncodeAuditHistoryCursor(auditstore.AuditHistoryCursor{
			NodeID: outside.ID, Sequence: 1, Ordinal: 0,
			EventID: storetest.FakeHash("a711"),
		}))
	require.ErrorIs(t, err, corestore.ErrInvalidAuditCursor)
	require.NoError(t, s.ValidateMetadata(t.Context()))
}

func TestAuditHistoryCursorRemainsStableWhenNewEventsArrive(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	taxes := storetest.MustDir(t, s, s.RootID(), "Taxes")
	plan, err := s.PreviewInitialAudit(t.Context(), taxes.ID, "cli", nil)
	require.NoError(t, err)
	_, err = s.EnableInitialAudit(t.Context(), plan)
	require.NoError(t, err)
	file := storetest.MustFile(t, s, taxes.ID, "return.txt", storetest.FakeHash("a712"), 6, "text/plain")

	first, err := s.AuditHistory(t.Context(), file.ID, 1, "")
	require.NoError(t, err)
	require.Len(t, first.Items, 1)
	require.NotEmpty(t, first.NextCursor)
	firstID := first.Items[0].ID
	storetest.MustMove(t, s, file.ID, taxes.ID, "renamed.txt", file.Revision)

	second, err := s.AuditHistory(t.Context(), file.ID, 10, first.NextCursor)
	require.NoError(t, err)
	require.NotEmpty(t, second.Items)
	for _, event := range second.Items {
		assert.NotEqual(t, firstID, event.ID)
		assert.LessOrEqual(t, event.OperationSequence, first.Items[0].OperationSequence)
	}
}

func TestAuditScopeHistoryPagesEveryMemberEvent(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	taxes := storetest.MustDir(t, s, s.RootID(), "Taxes")
	plan, err := s.PreviewInitialAudit(t.Context(), taxes.ID, "cli", nil)
	require.NoError(t, err)
	status, err := s.EnableInitialAudit(t.Context(), plan)
	require.NoError(t, err)
	require.Len(t, status.Scopes, 1)
	scopeID := status.Scopes[0].ID
	destination := storetest.MustDir(t, s, taxes.ID, "2027")
	file := storetest.MustFile(t, s, taxes.ID, "return.txt", storetest.FakeHash("a719"), 13, "text/plain")
	storetest.MustMove(t, s, file.ID, destination.ID, file.Name, file.Revision)

	first, err := s.AuditScopeHistory(t.Context(), scopeID, 5, "")
	require.NoError(t, err)
	assert.Equal(t, scopeID, first.Scope.ID)
	assert.Equal(t, taxes.ID, first.Scope.TargetNodeID)
	assert.Equal(t, "/Taxes", first.Scope.TargetPath)
	assert.Greater(t, first.Total, len(first.Items))
	require.Len(t, first.Items, 5)
	require.NotEmpty(t, first.NextCursor)
	require.NoError(t, auditstore.ValidateAuditScopeHistoryCursor(first.NextCursor, scopeID))
	for _, event := range first.Items {
		assert.Equal(t, scopeID, event.ScopeID)
	}
	nodeIDs := map[int64]bool{}
	for _, event := range first.Items {
		nodeIDs[event.NodeID] = true
	}
	assert.GreaterOrEqual(t, len(nodeIDs), 2)

	boundary := first.Items[len(first.Items)-1]
	storetest.MustMove(t, s, file.ID, destination.ID, "amended.txt", file.Revision+1)
	second, err := s.AuditScopeHistory(t.Context(), scopeID, 500, first.NextCursor)
	require.NoError(t, err)
	assert.Equal(t, first.Total+1, second.Total)
	for _, event := range second.Items {
		assert.True(t,
			event.OperationSequence < boundary.OperationSequence ||
				(event.OperationSequence == boundary.OperationSequence && event.Ordinal < boundary.Ordinal) ||
				(event.OperationSequence == boundary.OperationSequence && event.Ordinal == boundary.Ordinal &&
					event.ID < boundary.ID),
		)
	}

	all, err := s.AuditScopeHistory(t.Context(), scopeID, 500, "")
	require.NoError(t, err)
	var paged []auditstore.AuditEvent
	cursor := ""
	for i, event := range all.Items {
		page, err := s.AuditScopeHistory(t.Context(), scopeID, 1, cursor)
		require.NoError(t, err)
		require.Equal(t, all.Total, page.Total)
		require.Len(t, page.Items, 1)
		paged = append(paged, page.Items...)
		wantCursor := ""
		if i+1 < len(all.Items) {
			wantCursor = auditstore.EncodeAuditScopeHistoryCursor(auditstore.AuditScopeHistoryCursor{
				ScopeID: scopeID, Sequence: event.OperationSequence, Ordinal: event.Ordinal, EventID: event.ID,
			})
		}
		require.Equal(t, wantCursor, page.NextCursor)
		cursor = page.NextCursor
	}
	require.Equal(t, all.Items, paged)

	otherScope := "11111111-1111-4111-8111-111111111111"
	_, err = s.AuditScopeHistory(t.Context(), otherScope, 10, "")
	require.ErrorIs(t, err, corestore.ErrNotFound)
	_, err = s.AuditScopeHistory(t.Context(), otherScope, 10, first.NextCursor)
	require.ErrorIs(t, err, corestore.ErrInvalidAuditCursor)
}

func TestAuditHistoryPreservesTrashAndRestoreCoordinates(t *testing.T) {
	t.Parallel()
	s := newAuditedMoveStore(t)
	work := storetest.MustNodeAt(t, s, "/Projects/Work")
	trashed := storetest.MustTrash(t, s, work.ID, work.Revision)

	page, err := s.AuditHistory(t.Context(), work.ID, 10, "")
	require.NoError(t, err)
	trashedPath := findAuditHistoryEvent(t, page.Items, "node_path")
	require.NotNil(t, trashedPath.OldPath)
	require.NotNil(t, trashedPath.NewPath)
	assert.Equal(t, auditstore.AuditPathState{Path: "/Projects/Work", State: "live"}, *trashedPath.OldPath)
	assert.Equal(t, auditstore.AuditPathState{
		Path: "@trash/known/Projects/Work", State: "trash",
	}, *trashedPath.NewPath)

	_, _, err = s.Restore(t.Context(), trashed.ID, trashed.Revision)
	require.NoError(t, err)
	page, err = s.AuditHistory(t.Context(), work.ID, 10, "")
	require.NoError(t, err)
	require.NotNil(t, page.Items[0].OldPath)
	require.NotNil(t, page.Items[0].NewPath)
	assert.Equal(t, "@trash/known/Projects/Work", page.Items[0].OldPath.Path)
	assert.Equal(t, "trash", page.Items[0].OldPath.State)
	assert.Equal(t, "/Projects/Work", page.Items[0].NewPath.Path)
	assert.Equal(t, "live", page.Items[0].NewPath.State)
}

func TestAuditHistoryProjectsTagAndProvenanceChanges(t *testing.T) {
	t.Parallel()
	t.Run("tag assignment and rename", func(t *testing.T) {
		s, tag, report := storetest.NewAuditedTagStore(t)
		assigned := storetest.MustAssignTag(t, s, tag.ID, report.ID, report.Revision)
		_, err := s.RenameTag(t.Context(), tag.ID, assigned.Tag.Revision, "needs review")
		require.NoError(t, err)

		page, err := s.AuditHistory(t.Context(), report.ID, 10, "")
		require.NoError(t, err)
		rename := findAuditHistoryEvent(t, page.Items, "tag_rename")
		require.NotNil(t, rename.Attachment)
		assert.Equal(t, "tag_definition", rename.Attachment.Kind)
		assert.Equal(t, tag.ID, rename.Attachment.Identity.TagID)
		require.NotNil(t, rename.Attachment.Before)
		require.NotNil(t, rename.Attachment.After)
		assert.Equal(t, tag.Name, rename.Attachment.Before.TagName)
		assert.Equal(t, "needs review", rename.Attachment.After.TagName)

		assignment := findAuditHistoryEvent(t, page.Items, "tag_assign")
		require.NotNil(t, assignment.Attachment)
		assert.Equal(t, tag.ID, assignment.Attachment.Identity.TagID)
		assert.Equal(t, report.ID, assignment.Attachment.Identity.NodeID)
		assert.Nil(t, assignment.Attachment.Before)
		require.NotNil(t, assignment.Attachment.After)
		assert.Equal(t, report.ID, assignment.Attachment.After.NodeID)
	})

	t.Run("filesystem provenance", func(t *testing.T) {
		s := storetest.New(t)
		scope := storetest.AuditProjects(t, s)
		run := storetest.MustIngestRun(t, s, "cli", "/source/reports")
		file, added, err := s.IngestFile(
			t.Context(), run, scope.ID, "history.txt", storetest.FakeHash("a713"), 7,
			"text/plain", "/source/reports/history.txt", "2026-07-18T12:00:00Z",
		)
		require.NoError(t, err)
		require.True(t, added)

		page, err := s.AuditHistory(t.Context(), file.ID, 10, "")
		require.NoError(t, err)
		provenance := findAuditHistoryEvent(t, page.Items, "provenance_add")
		require.NotNil(t, provenance.Attachment)
		assert.Equal(t, "provenance", provenance.Attachment.Kind)
		require.NotEmpty(t, provenance.Attachment.Identity.ProvenanceID)
		assert.Nil(t, provenance.Attachment.Before)
		require.NotNil(t, provenance.Attachment.After)
		assert.Equal(t, provenance.Attachment.Identity.ProvenanceID,
			provenance.Attachment.After.ProvenanceID)
		assert.Equal(t, file.ID, provenance.Attachment.After.NodeID)
		assert.Equal(t, run.ID(), provenance.Attachment.After.IngestID)
		require.NotNil(t, provenance.Attachment.After.OriginalPath)
		assert.Equal(t, "/source/reports/history.txt",
			*provenance.Attachment.After.OriginalPath)
	})
}

func findAuditHistoryEvent(t *testing.T, events []auditstore.AuditEvent, kind string) auditstore.AuditEvent {
	t.Helper()
	for _, event := range events {
		if event.Kind == kind {
			return event
		}
	}
	require.FailNow(t, "audit event not found", "kind=%s", kind)
	return auditstore.AuditEvent{}
}

func TestAuditHistoryPagesUseEventOrderIndexes(t *testing.T) {
	t.Parallel()
	for _, driver := range storetest.WalkTestDrivers() {
		t.Run(driver.Name, func(t *testing.T) {
			s := storetest.NewTestStoreWithDriver(t, driver.Driver)
			for _, tc := range []struct {
				query, index string
				args         []any
			}{
				{auditstore.AuditScopeHistoryPageSQL, "audit_record_event_scope", []any{storetest.TestAuditScopeID, 11}},
				{auditstore.AuditScopeHistoryCursorPageSQL, "audit_record_event_scope", []any{storetest.TestAuditScopeID, 2, 0, storetest.FakeHash("a720"), 11}},
				{auditstore.AuditNodeHistoryPageSQL, "audit_record_event_node", []any{s.RootID(), 11}},
				{auditstore.AuditNodeHistoryCursorPageSQL, "audit_record_event_node", []any{s.RootID(), 2, 0, storetest.FakeHash("a720"), 11}},
			} {
				plan := storetest.ExplainQueryPlan(t, s, tc.query, tc.args...)
				assert.Contains(t, plan, "USING INDEX "+tc.index)
				assert.NotContains(t, plan, "TEMP B-TREE")
			}
		})
	}
}
