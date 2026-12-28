package processing

import (
	"fmt"
	"math"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/retrieval"
	"go.kenn.io/docbank/internal/store"
)

func TestProcessingSearchValidityBeforeLimit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		start string
		end   string
		asOf  string
		state document.ValidityState
	}{
		{"dated successor", "2025-01-01", "", "2025-06-01", document.ValiditySuperseded},
		{"before end", "", "2025-12-31", "2025-06-01", document.ValidityCurrent},
		{"after end", "", "2025-12-31", "2026-01-01", document.ValiditySuperseded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newMediaStateFixture(t)
			ctx := t.Context()
			old := mustFile(t, f.catalog, f.catalog.RootID(), "renewal-a", processingHash("old"), 1, "text/plain")
			next := mustFile(t, f.catalog, f.catalog.RootID(), "renewal-b", processingHash("new"), 1, "text/plain")
			request := SearchRequest{Query: "renewal", Mode: "lexical", Profile: "speech", Limit: 1, AsOf: tc.asOf, Fence: SourceFence{VaultUID: f.catalog.VaultID(), ContentVersionIDs: []string{old.CurrentVersionID, next.CurrentVersionID}}}
			var baseline SearchReport
			if tc.start != "" {
				baseline = mustSearch(t, f.service, request)
				require.Len(t, baseline.Results, 1)
				require.Equal(t, old.ID, baseline.Results[0].Document.NodeID, "precondition: old document wins before declarations")
			} else {
				change, err := f.catalog.PutEffectiveWindow(ctx, old.ID, old.Revision, "", tc.end)
				require.NoError(t, err)
				old = change.Node
			}
			_, err := f.catalog.PutSupersession(ctx, next.ID, old.ID, old.Revision, new(""))
			require.NoError(t, err)
			if tc.start != "" {
				_, err = f.catalog.PutEffectiveWindow(ctx, next.ID, next.Revision, tc.start, "")
				require.NoError(t, err)
				report := mustSearch(t, f.service, request)
				require.Len(t, report.Results, 1)
				require.Equal(t, next.ID, report.Results[0].Document.NodeID)
				require.Equal(t, document.ValidityCurrent, report.Results[0].Validity.State)
				require.Equal(t, 1, report.Results[0].Rank)
				require.True(t, report.Truncated)
				require.Equal(t, "2025-06-01", report.AsOf)
				request.AsOf = "2024-06-01"
				report = mustSearch(t, f.service, request)
				require.Equal(t, old.ID, report.Results[0].Document.NodeID)
				require.Equal(t, document.ValidityCurrent, report.Results[0].Validity.State)
			}
			request.Limit = 2
			request.AsOf = tc.asOf
			report := mustSearch(t, f.service, request)
			require.Len(t, report.Results, 2)
			index := 0
			if tc.state == document.ValiditySuperseded {
				index = 1
			}
			require.Equal(t, old.ID, report.Results[index].Document.NodeID)
			validity := report.Results[index].Validity
			require.NotNil(t, validity)
			require.Equal(t, tc.state, validity.State)
			if tc.state == document.ValidityCurrent {
				require.Empty(t, validity.SupersededBy)
			} else {
				require.Equal(t, []retrieval.ValiditySuccessor{{NodeID: next.ID, Path: "/renewal-b", EffectiveFrom: tc.start}}, validity.SupersededBy)
			}
			if tc.start == "" {
				return
			}
			require.Equal(t, next.ID, report.Results[0].Document.NodeID)
			require.Equal(t, math.Float64bits(baseline.Results[0].Score), math.Float64bits(report.Results[1].Score))
			request.Fence.ContentVersionIDs = []string{old.CurrentVersionID}
			report = mustSearch(t, f.service, request)
			require.Nil(t, report.Results[0].Validity)
			request.AsOf = ""
			before := time.Now().Format("2006-01-02")
			report = mustSearch(t, f.service, request)
			require.Contains(t, []string{before, time.Now().Format("2006-01-02")}, report.AsOf)
			request.AsOf = "2025-02-30"
			_, err = f.service.Search(ctx, request)
			require.ErrorIs(t, err, store.ErrInvalidSupersession)
		})
	}
}

func TestProcessingSearchValidityAllLiveScopeExcludesOutOfScopeSuccessor(t *testing.T) {
	t.Parallel()
	f := newMediaStateFixture(t)
	ctx := t.Context()
	scope, err := f.catalog.Mkdir(ctx, f.catalog.RootID(), "in-scope")
	require.NoError(t, err)
	old := mustFile(t, f.catalog, scope.ID, "leaseold", processingHash("scope-old"), 1, "text/plain")
	next := mustFile(t, f.catalog, f.catalog.RootID(), "leasenew", processingHash("scope-new"), 1, "text/plain")
	_, err = f.catalog.PutSupersession(ctx, next.ID, old.ID, old.Revision, new(""))
	require.NoError(t, err)
	report := mustSearch(t, f.service, SearchRequest{Query: "leaseold", Mode: "lexical", Profile: "speech", AsOf: "2025-06-01", AllLive: &querystore.SearchOptions{UnderNodeID: scope.ID}})
	require.Len(t, report.Results, 1)
	require.Equal(t, old.ID, report.Results[0].Document.NodeID)
	require.Nil(t, report.Results[0].Validity)
}

func TestMediaSearchValidityBeforeLimitAndSelectedScope(t *testing.T) {
	t.Parallel()
	f := newMediaStateFixture(t)
	ctx := t.Context()
	var sources []retrieval.MediaSourceSelector
	var ids []string
	for i := range 2 {
		version := f.version
		if i == 1 {
			raw := mediatest.WAV()
			raw[len(raw)-1] = 1
			var selector Selector
			version, selector = f.addWAV(t, "replacement.wav", raw)
			plan := mustPlan(t, f.service, selector)
			mustServiceConsent(t, f.service, ConsentGrantRequest{Selector: selector, PlanFingerprint: plan.Fingerprint})
		}
		retained := mustSubmitSuppliedMedia(t, f.service, SuppliedMediaRequest{OperationID: uuid.New().String(), Filename: "source.wav", MediaType: "audio/wav", SHA256: version.BlobHash, ByteLength: version.Size, ExistingContentVersionID: version.ID, Occurrence: MediaOccurrenceInput{Ref: fmt.Sprintf("message-%d", i), Revision: "1"}, Processing: &MediaProcessingRequest{Profile: "speech"}})
		require.NoError(t, f.run(t, retained.JobID))
		ids = append(ids, version.ID)
		sources = append(sources, retrieval.MediaSourceSelector{SourceID: retained.SourceID, SourceVersionID: retained.SourceVersionID, ContentVersionID: version.ID})
	}
	request := SearchRequest{Query: "Synthetic worker output", Mode: "lexical", Profile: "speech", Limit: 1, AsOf: "2025-01-01", Fence: SourceFence{VaultUID: f.catalog.VaultID(), ContentVersionIDs: ids}, MediaSources: sources}
	baseline := mustSearch(t, f.service, request)
	require.Len(t, baseline.Results, 1)
	old := mustNode(t, f.catalog, baseline.Results[0].Document.NodeID)
	other := ids[0]
	if other == old.CurrentVersionID {
		other = ids[1]
	}
	next := mustVersion(t, f.catalog, other)
	_, err := f.catalog.PutSupersession(ctx, next.NodeID, old.ID, old.Revision, new(""))
	require.NoError(t, err)
	report := mustSearch(t, f.service, request)
	require.Len(t, report.Results, 1)
	require.Equal(t, next.NodeID, report.Results[0].Document.NodeID)
	require.Nil(t, report.Results[0].Validity)
	require.Equal(t, 1, report.Results[0].Rank)
	require.True(t, report.Truncated)
	for _, source := range sources {
		if source.ContentVersionID == old.CurrentVersionID {
			request.MediaSources = []retrieval.MediaSourceSelector{source}
			break
		}
	}
	report = mustSearch(t, f.service, request)
	require.Len(t, report.Results, 1)
	require.Equal(t, old.ID, report.Results[0].Document.NodeID)
	require.Nil(t, report.Results[0].Validity, "the fenced replacement was not selected")
}

func TestApplyValidityDropsCandidatesThatLeftScope(t *testing.T) {
	t.Parallel()
	f := newMediaStateFixture(t)
	ctx := t.Context()
	kept := mustFile(t, f.catalog, f.catalog.RootID(), "kept", processingHash("kept"), 1, "text/plain")
	gone := mustFile(t, f.catalog, f.catalog.RootID(), "gone", processingHash("gone"), 1, "text/plain")
	mustTrash(t, f.catalog, gone.ID, gone.Revision)
	report := retrieval.Report{Results: []retrieval.Result{
		{Document: retrieval.DocumentIdentity{NodeID: gone.ID}, Rank: 1},
		{Document: retrieval.DocumentIdentity{NodeID: kept.ID}, Rank: 2},
	}}
	require.NoError(t, f.service.applyValidity(ctx, &report, querystore.SearchOptions{}, "2025-06-01"))
	require.Len(t, report.Results, 1)
	require.Equal(t, kept.ID, report.Results[0].Document.NodeID)
	require.Equal(t, 1, report.Results[0].Rank)
	require.True(t, report.Truncated)
}

func TestApplyValidityNotYetEffectiveOmitsSupersededBy(t *testing.T) {
	t.Parallel()
	f := newMediaStateFixture(t)
	ctx := t.Context()
	future := mustFile(t, f.catalog, f.catalog.RootID(), "future.txt", processingHash("future"), 1, "text/plain")
	next := mustFile(t, f.catalog, f.catalog.RootID(), "next.txt", processingHash("next"), 1, "text/plain")
	_, err := f.catalog.PutEffectiveWindow(ctx, future.ID, future.Revision, "2026-01-01", "")
	require.NoError(t, err)
	future = mustNode(t, f.catalog, future.ID)
	_, err = f.catalog.PutEffectiveWindow(ctx, next.ID, next.Revision, "2025-01-01", "")
	require.NoError(t, err)
	_, err = f.catalog.PutSupersession(ctx, next.ID, future.ID, future.Revision, new(""))
	require.NoError(t, err)
	report := retrieval.Report{Results: []retrieval.Result{
		{Document: retrieval.DocumentIdentity{NodeID: future.ID}, Rank: 1},
	}}
	require.NoError(t, f.service.applyValidity(ctx, &report, querystore.SearchOptions{}, "2025-06-01"))
	require.Len(t, report.Results, 1)
	require.NotNil(t, report.Results[0].Validity)
	require.Equal(t, document.ValidityNotYetEffective, report.Results[0].Validity.State)
	require.Empty(t, report.Results[0].Validity.SupersededBy)
}
