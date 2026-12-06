package api_test

import (
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/processing"
	"strings"
	"testing"
	"unicode/utf8"
)

func (f *mediaQualificationFixture) request(profile, mode string, records ...mediaQualificationRecord) api.DocumentSearchRequest {
	request := api.DocumentSearchRequest{Query: "telescope Friday", Mode: mode, Profile: profile, Limit: 10, Fence: api.DocumentSourceFence{VaultUID: f.manifest.VaultUID}, MediaSources: api.MediaSearchSources{}}
	for _, record := range records {
		request.Fence.ContentVersionIDs = append(request.Fence.ContentVersionIDs, record.ContentVersionID)
		source := api.DocumentMediaSourceSelector{SourceID: record.SourceID, SourceVersionID: record.SourceVersionID, ContentVersionID: record.ContentVersionID}
		if record.Origin == "supplied" {
			source.SuppliedInputIDs = []string{record.SuppliedInputID}
		}
		request.MediaSources = append(request.MediaSources, source)
	}
	return request
}

func TestSelectedMediaSearchRealProcessing(t *testing.T) {
	t.Parallel()
	f := newMediaQualificationFixture(t)
	client := daemonconn.New(f.server.URL, f.manifest.APIKey)
	for _, mode := range []string{"lexical", "semantic", "hybrid"} {
		for _, record := range f.manifest.Records {
			t.Run(mode+"/"+record.ID, func(t *testing.T) {
				request := f.request(record.Profile, mode, record)
				if record.ID == "c-v1" {
					request.Query = "grocery"
				}
				if record.ID == "a-v2" {
					request.Query = "Monday"
				}
				report, err := client.SearchDocuments(t.Context(), request)
				require.NoError(t, err)
				require.Equal(t, mode, report.ActualMode)
				require.Equal(t, "complete", report.Coverage.State)
				require.Len(t, report.Results, 1)
				require.NotEmpty(t, report.Results[0].Excerpt)
				require.Len(t, report.MediaSelections, 1)
				require.Equal(t, record.Origin, report.MediaSelections[0].Origin)
				foundEmbedding := false
				for _, evidence := range report.Results[0].Evidence {
					require.NotEmpty(t, evidence.BuildID)
					require.Len(t, evidence.MediaSources, 1)
					require.Equal(t, record.SourceID, evidence.MediaSources[0].SourceID)
					if evidence.Kind == "embedding" {
						foundEmbedding = true
						require.NotEmpty(t, evidence.InputID)
						require.NotEmpty(t, evidence.InputGenerationID)
						require.NotEmpty(t, evidence.EmbeddingSetID)
						require.Empty(t, evidence.SegmentID)
					}
				}
				if mode != "lexical" {
					require.True(t, foundEmbedding, "semantic lane must contribute evidence")
				}
			})
		}
	}
}

func TestSelectedMediaSearchProfileGapAndInputFence(t *testing.T) {
	t.Parallel()
	f := newMediaQualificationFixture(t)
	client := daemonconn.New(f.server.URL, f.manifest.APIKey)
	supplied, generated := f.manifest.Records[0], f.manifest.Records[2]
	for _, mode := range []string{"semantic", "hybrid"} {
		report, err := client.SearchDocuments(t.Context(), f.request(supplied.Profile, mode, supplied, generated))
		require.NoError(t, err)
		require.Equal(t, "incomplete", report.Coverage.State)
		require.Equal(t, 2, report.Coverage.ScopedDocuments)
		require.Equal(t, 1, report.Coverage.CompleteDocuments)
		foundEmbedding := false
		for _, hit := range report.Results {
			for _, evidence := range hit.Evidence {
				if evidence.Kind == "embedding" {
					foundEmbedding = true
					require.Equal(t, supplied.ContentVersionID, evidence.MediaSources[0].ContentVersionID)
				}
			}
		}
		require.True(t, foundEmbedding, "the covered build must contribute semantic evidence")
		request := f.request(supplied.Profile, mode, supplied)
		request.MediaSources[0].SuppliedInputIDs = []string{}
		f.encoder.mu.Lock()
		before := f.encoder.calls
		f.encoder.mu.Unlock()
		report, err = client.SearchDocuments(t.Context(), request)
		require.NoError(t, err)
		require.Empty(t, report.Results)
		require.Equal(t, "incomplete", report.Coverage.State)
		require.Equal(t, mode, report.RequestedMode)
		require.Equal(t, "lexical", report.ActualMode)
		require.Contains(t, report.Degradations, "semantic_unavailable")
		f.encoder.mu.Lock()
		require.Equal(t, before, f.encoder.calls, "ineligible scope must not encode query")
		f.encoder.mu.Unlock()
	}
}

func TestSelectedMediaSearchReselectsDuringEncoding(t *testing.T) {
	t.Parallel()
	for _, action := range []string{"replace", "hide", "revoke", "coverage intersection"} {
		t.Run(action, func(t *testing.T) {
			f := newMediaQualificationFixture(t)
			record := f.manifest.Records[0]
			request := f.request(record.Profile, "semantic", record)
			mutation := action
			if action == "coverage intersection" {
				generated := f.manifest.Records[2]
				request = f.request(generated.Profile, "semantic", record, generated)
				record, mutation = generated, "revoke"
			}
			require.NoError(t, f.control(t.Context(), "arm", ""))
			type outcome struct {
				report api.DocumentSearchReport
				err    error
			}
			done := make(chan outcome, 1)
			go func() {
				report, err := daemonconn.New(f.server.URL, f.manifest.APIKey).SearchDocuments(t.Context(), request)
				done <- outcome{report, err}
			}()
			select {
			case <-f.encoder.entered:
			case early := <-done:
				require.NoError(t, early.err)
				t.Fatal("query finished before entering the encoder barrier")
			}
			require.NoError(t, f.control(t.Context(), mutation, record.ID))
			require.NoError(t, f.control(t.Context(), "release", ""))
			result := <-done
			require.Empty(t, result.report.Results)
			if action == "coverage intersection" {
				require.NoError(t, result.err)
				require.Equal(t, 2, result.report.Coverage.ScopedDocuments)
				require.Zero(t, result.report.Coverage.CompleteDocuments, "the surviving transcript and the embedded build belong to different sources")
				require.Equal(t, "incomplete", result.report.Coverage.State)
			} else {
				require.ErrorContains(t, result.err, "stale_index")
			}
		})
	}
}

func TestSelectedMediaSearchBoundsAuthenticatedMultibyteExcerpt(t *testing.T) {
	t.Parallel()
	text := "观测\x01星空\x02 " + strings.Repeat("观测星空🌌 ", 300)
	f := newMediaQualificationFixture(t, mediaQualificationOptions{TranscriptA: text, ChunkTokens: 8192})
	record := f.manifest.Records[0]
	client := daemonconn.New(f.server.URL, f.manifest.APIKey)
	for _, mode := range []string{"semantic", "hybrid"} {
		report, err := client.SearchDocuments(t.Context(), f.request(record.Profile, mode, record))
		require.NoError(t, err)
		require.Len(t, report.Results, 1)
		excerpt := report.Results[0].Excerpt
		require.NotEmpty(t, excerpt)
		require.True(t, utf8.ValidString(excerpt))
		require.Equal(t, 512, utf8.RuneCountInString(excerpt))
		require.LessOrEqual(t, len(excerpt), 2048)
		require.True(t, strings.HasPrefix(document.StripUnsafeControlCharacters(text), excerpt))
		require.Equal(t, "embedding", report.Results[0].Evidence[0].Kind)
		require.NotEmpty(t, report.Results[0].Evidence[0].BuildID)
		require.Nil(t, report.Results[0].Evidence[0].TimeSpan, "untimed source stays untimed")
	}
	transcript, err := f.service.MediaTranscript(t.Context(), processing.MediaTranscriptRequest{SourceID: record.SourceID, SourceVersionID: record.SourceVersionID, ContentVersionID: record.ContentVersionID})
	require.NoError(t, err)
	require.Equal(t, text, transcript.Transcript.Units[0].Text, "display bound must not truncate retained evidence")
}

func TestSelectedMediaSearchFallbacks(t *testing.T) {
	t.Parallel()
	for _, test := range []string{"consent", "unavailable rows", "unpersisted donor", "no binding"} {
		t.Run(test, func(t *testing.T) {
			f := newMediaQualificationFixture(t, mediaQualificationOptions{UnprocessedDonor: test == "unpersisted donor"})
			client := daemonconn.New(f.server.URL, f.manifest.APIKey)
			supplied, generated := f.manifest.Records[0], f.manifest.Records[2]
			if test == "consent" {
				_, err := f.service.RevokeConsent(t.Context())
				require.NoError(t, err)
				f.encoder.mu.Lock()
				before := f.encoder.calls
				f.encoder.mu.Unlock()
				_, err = client.SearchDocuments(t.Context(), f.request(supplied.Profile, "semantic", supplied))
				require.ErrorContains(t, err, "consent")
				f.encoder.mu.Lock()
				require.Equal(t, before, f.encoder.calls, "denied query must not reach encoder")
				f.encoder.mu.Unlock()
				return
			}
			for _, mode := range []string{"semantic", "hybrid"} {
				profile, record, encoder := supplied.Profile, generated, f.encoder
				switch test {
				case "unpersisted donor":
					profile, record, encoder = f.unprocessedProfile, supplied, f.unprocessedEncoder
				case "no binding":
					profile, record = "qualification-unbound", supplied
				}
				encoder.mu.Lock()
				before := encoder.calls
				encoder.mu.Unlock()
				report, err := client.SearchDocuments(t.Context(), f.request(profile, mode, record))
				require.NoError(t, err)
				require.Equal(t, mode, report.RequestedMode)
				require.Equal(t, "lexical", report.ActualMode)
				require.Contains(t, report.Degradations, "semantic_unavailable")
				require.Equal(t, "incomplete", report.Coverage.State)
				require.Zero(t, report.Coverage.CompleteDocuments)
				require.Equal(t, 1, report.Coverage.ScopedDocuments)
				require.Len(t, report.Results, 1)
				require.Equal(t, "rendition_segment", report.Results[0].Evidence[0].Kind)
				require.Len(t, report.MediaSelections, 1)
				encoder.mu.Lock()
				require.Equal(t, before, encoder.calls, "fallback must not encode the query")
				encoder.mu.Unlock()
			}
			if test == "unavailable rows" {
				// A scope that cannot retrieve need not acquire query egress.
				_, err := f.service.RevokeConsent(t.Context())
				require.NoError(t, err)
				request := f.request(supplied.Profile, "semantic", supplied)
				request.MediaSources[0].SuppliedInputIDs = []string{}
				report, err := client.SearchDocuments(t.Context(), request)
				require.NoError(t, err)
				require.Equal(t, "lexical", report.ActualMode)
				require.Contains(t, report.Degradations, "semantic_unavailable")
			}
			if test == "unpersisted donor" {
				_, err := f.service.RevokeConsent(t.Context())
				require.NoError(t, err)
				report, err := client.SearchDocuments(t.Context(), f.request(f.unprocessedProfile, "semantic", supplied))
				require.NoError(t, err)
				require.Equal(t, "lexical", report.ActualMode)
				require.Contains(t, report.Degradations, "semantic_unavailable")
				require.Len(t, report.Results, 1)
			}
		})
	}
}

func TestSelectedMediaSearchFencesDistractorsBeforeLaneLimit(t *testing.T) {
	t.Parallel()
	f := newMediaQualificationFixture(t, mediaQualificationOptions{LaneLimit: 1, Distractors: 2})
	client := daemonconn.New(f.server.URL, f.manifest.APIKey)
	target := f.manifest.Records[1] // Monday vector is orthogonal; three supplied Friday distractors outrank it.
	for _, mode := range []string{"semantic", "hybrid"} {
		wide := f.request(target.Profile, mode, f.manifest.Records...)
		wide.Limit = 1
		control, err := client.SearchDocuments(t.Context(), wide)
		require.NoError(t, err)
		require.Len(t, control.Results, 1)
		require.NotEqual(t, target.ContentVersionID, control.Results[0].ContentVersionID)
		require.True(t, control.Truncated)
		request := f.request(target.Profile, mode, target)
		request.Limit = 1
		request.Fence = wide.Fence
		report, err := client.SearchDocuments(t.Context(), request)
		require.NoError(t, err)
		require.Len(t, report.Results, 1)
		require.Equal(t, mode, report.ActualMode)
		require.Equal(t, target.ContentVersionID, report.Results[0].ContentVersionID)
		require.Equal(t, "complete", report.Coverage.State)
		require.Equal(t, 1, report.Coverage.ScopedDocuments)
		require.False(t, report.Truncated)
		for _, evidence := range report.Results[0].Evidence {
			require.NotEmpty(t, evidence.BuildID)
			require.Len(t, evidence.MediaSources, 1)
			require.Equal(t, target.SourceID, evidence.MediaSources[0].SourceID)
		}
	}
	t.Run("hybrid retains distinct lane matches", func(t *testing.T) {
		monday, grocery := f.manifest.Records[1], f.manifest.Records[3]
		request := f.request(monday.Profile, "lexical", monday, grocery)
		request.Query = "Monday"
		request.Limit = 2
		lexical, err := client.SearchDocuments(t.Context(), request)
		require.NoError(t, err)
		require.Len(t, lexical.Results, 1)
		require.Equal(t, monday.ContentVersionID, lexical.Results[0].ContentVersionID)
		request.Mode = "semantic"
		semantic, err := client.SearchDocuments(t.Context(), request)
		require.NoError(t, err)
		require.Len(t, semantic.Results, 1)
		require.Equal(t, grocery.ContentVersionID, semantic.Results[0].ContentVersionID)
		request.Mode = "hybrid"
		hybrid, err := client.SearchDocuments(t.Context(), request)
		require.NoError(t, err)
		require.Len(t, hybrid.Results, 2)
		require.ElementsMatch(t, []string{monday.ContentVersionID, grocery.ContentVersionID},
			[]string{hybrid.Results[0].ContentVersionID, hybrid.Results[1].ContentVersionID})
	})
}

func TestSelectedMediaSearchAppliesValidityAndAsOf(t *testing.T) {
	t.Parallel()
	f := newMediaQualificationFixture(t)
	client := daemonconn.New(f.server.URL, f.manifest.APIKey)
	older, newer := f.manifest.Records[0], f.manifest.Records[1]
	olderNode, err := f.catalog.NodeByID(t.Context(), older.nodeID)
	require.NoError(t, err)
	newerNode, err := f.catalog.NodeByID(t.Context(), newer.nodeID)
	require.NoError(t, err)
	_, err = f.catalog.PutEffectiveWindow(t.Context(), olderNode.ID, olderNode.Revision, "2024-01-01", "")
	require.NoError(t, err)
	updated, err := f.catalog.PutEffectiveWindow(t.Context(), newerNode.ID, newerNode.Revision, "2025-01-01", "")
	require.NoError(t, err)
	_, err = f.catalog.PutSupersession(t.Context(), updated.Node.ID, olderNode.ID, updated.Node.Revision, nil)
	require.NoError(t, err)

	// Semantic mode ranks the in-force recording ahead of the superseded one
	// and preserves AsOf and superseded_by metadata.
	req := f.request(older.Profile, "semantic", older, newer)
	req.AsOf = "2025-06-01"
	semantic, err := client.SearchDocuments(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, "semantic", semantic.ActualMode)
	require.Equal(t, "2025-06-01", semantic.AsOf)
	require.Len(t, semantic.Results, 2)
	require.Equal(t, newer.ContentVersionID, semantic.Results[0].ContentVersionID)
	require.NotNil(t, semantic.Results[0].Validity)
	require.Equal(t, "current", semantic.Results[0].Validity.State)
	require.Equal(t, older.ContentVersionID, semantic.Results[1].ContentVersionID)
	require.NotNil(t, semantic.Results[1].Validity)
	require.Equal(t, "superseded", semantic.Results[1].Validity.State)
	require.Len(t, semantic.Results[1].Validity.SupersededBy, 1)
	require.Equal(t, newer.nodeID, semantic.Results[1].Validity.SupersededBy[0].NodeID)

	// Fallback path (profile without embeddings) also preserves AsOf and validity ranking.
	fallbackReq := f.request("qualification-unbound", "semantic", older, newer)
	fallbackReq.Query = "telescope"
	fallbackReq.AsOf = "2025-06-01"
	fallback, err := client.SearchDocuments(t.Context(), fallbackReq)
	require.NoError(t, err)
	require.Equal(t, "lexical", fallback.ActualMode)
	require.Contains(t, fallback.Degradations, "semantic_unavailable")
	require.Equal(t, "2025-06-01", fallback.AsOf)
	require.Len(t, fallback.Results, 2)
	require.Equal(t, newer.ContentVersionID, fallback.Results[0].ContentVersionID)
	require.Equal(t, "superseded", fallback.Results[1].Validity.State)
}
