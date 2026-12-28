package store

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/vaultrecord"
)

var (
	producerA = strings.Repeat("a", 64)
	producerB = strings.Repeat("b", 64)
)

// putPhotoSuggestion publishes a description for the asset's displayed
// version as automatic work from producer A and returns what the owner sees.
func putPhotoSuggestion(t *testing.T, s *Store, asset photostore.PhotoAsset, description document.PhotoDescription) photostore.PhotoSuggestion {
	t.Helper()
	publishPhotoDescription(t, s, asset, producerA, false, description)
	values := photoSuggestionValues(t, s, asset.ID)
	require.Len(t, values, 1)
	return values[0]
}

func publishPhotoDescription(t *testing.T, s *Store, asset photostore.PhotoAsset, producer string, explicit bool, description document.PhotoDescription) {
	t.Helper()
	ctx := t.Context()
	node := mustNode(t, s, fileByID(asset.Files, *asset.DisplayFileID).NodeID)
	description, err := photostore.NormalizePhotoDescription(description)
	require.NoError(t, err)
	require.NoError(t, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		return photostore.PublishPhotoSuggestionTx(ctx, tx, node.CurrentVersionID, producer, explicit, description, time.Now().UTC())
	}))
}

func photoSuggestionValues(t *testing.T, s *Store, assetID string) []photostore.PhotoSuggestion {
	t.Helper()
	prepared := mustPrepareAuthored(t, s, photostore.PhotoSetSelection{AssetIDs: []string{assetID}})
	return prepared.Suggestions
}

func acceptPhotoSuggestion(t *testing.T, s *Store, proposal photostore.PhotoSuggestion, caption bool, tags ...string) photostore.PhotoSuggestion {
	t.Helper()
	// Refresh the revisions the accepted edit is checked against.
	prepared := mustPrepareAuthored(t, s, photostore.PhotoSetSelection{AssetIDs: []string{proposal.AssetID}})
	for _, current := range prepared.Suggestions {
		if current.ID == proposal.ID {
			proposal = current
		}
	}
	result := mustRespond(t, s, proposal.ID, photostore.PhotoSuggestionResponse{AssetID: proposal.AssetID, AssetRevision: proposal.AssetRevision, SourceRevision: proposal.SourceRevision, NodeRevision: proposal.NodeRevision, Response: "accepted", Caption: caption, Tags: tags})
	return result
}

// dismissalOf is the dismissal an inspector holding the suggestion's current
// identity and revisions would send.
func dismissalOf(ctx context.Context, t *testing.T, s *Store, suggestion photostore.PhotoSuggestion) photostore.PhotoSuggestionResponse {
	t.Helper()
	for _, hidden := range []bool{false, true} {
		if prepared, err := s.PreparePhotoAuthored(ctx, photostore.PhotoSetSelection{AssetIDs: []string{suggestion.AssetID}, Hidden: hidden}); err == nil {
			for _, current := range prepared.Suggestions {
				if current.ID == suggestion.ID {
					suggestion = current
				}
			}
		}
	}
	return photostore.PhotoSuggestionResponse{AssetID: suggestion.AssetID, AssetRevision: suggestion.AssetRevision, SourceRevision: suggestion.SourceRevision, NodeRevision: suggestion.NodeRevision, Response: "dismissed"}
}

func searchCount(t *testing.T, s *Store, text string, sort string) int {
	t.Helper()
	return len(browsePhotoPage(t, s, fmt.Sprintf(`{"syntax":"simple","text":%q,"sort":{"field":%q,"direction":"desc"}}`, text, sort)).Items)
}

func TestPhotoSearchPhraseStaysInsideOneValue(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	asset := albumAsset(t, s, "phrases.jpg")
	proposal := putPhotoSuggestion(t, s, asset, document.PhotoDescription{Caption: "harbor", Tags: []string{"red boat", "blue sky"}, VisibleText: "QUAYSIDE"})
	phrase := func(text string) int {
		return len(browsePhotoPage(t, s, fmt.Sprintf(`{"syntax":"advanced","text":%q}`, `"`+text+`"`)).Items)
	}
	require.Equal(t, 1, phrase("red boat"))
	require.Zero(t, phrase("boat blue"), "a phrase cannot span two suggested tags")
	require.Zero(t, phrase("harbor QUAYSIDE"), "a phrase cannot span caption and visible text")
	require.Zero(t, phrase("QUAYSIDE red"), "a phrase cannot span visible text and tags")
	acceptPhotoSuggestion(t, s, proposal, false, "red boat", "blue sky")
	require.Equal(t, 1, phrase("blue sky"))
	require.Zero(t, phrase("boat blue"), "a phrase cannot span two assigned tags")
	require.Equal(t, 1, phrase("QUAYSIDE"))
}

func TestHandAddedTagsMatchTextSearch(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	asset := albumAsset(t, s, "hand-tagged.jpg")
	hand := mustTag(t, s, "handtag")
	mustEditBatch(t, s, photostore.PhotoAuthoredBatch{Targets: preparedPhotoTargets(ctx, t, s, photostore.PhotoSetSelection{AssetIDs: []string{asset.ID}}), Keywords: []photostore.PhotoKeywordEdit{{TagID: hand.ID, Assign: true}}})
	for _, sort := range []string{"name", "relevance"} {
		require.Equal(t, 1, searchCount(t, s, "handtag", sort), "a tag matches however it was assigned")
	}

	assigned, err := s.TagByName(ctx, "handtag")
	require.NoError(t, err)
	_, err = s.RenameTag(ctx, assigned.ID, assigned.Revision, "shore")
	require.NoError(t, err)
	for _, sort := range []string{"name", "relevance"} {
		require.Zero(t, searchCount(t, s, "handtag", sort), "the old name no longer matches")
		require.Equal(t, 1, searchCount(t, s, "shore", sort), "a rename moves the match with the tag")
	}

	node := mustNode(t, s, asset.Files[0].NodeID)
	mustReplace(t, s, node.ID, node.Revision, fakeHash("ab"), 10, "image/jpeg")
	require.Equal(t, 1, searchCount(t, s, "shore", "name"), "replacing the content keeps assigned tags searchable")

	current, err := s.TagByName(ctx, "shore")
	require.NoError(t, err)
	_, err = s.DeleteTag(ctx, current.ID, current.Revision)
	require.NoError(t, err)
	require.Zero(t, searchCount(t, s, "shore", "name"), "deleting a tag removes its text")
}

func TestHiddenPhotoSuggestionRequiresUnlock(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	asset := albumAsset(t, s, "hidden.jpg")
	proposal := putPhotoSuggestion(t, s, asset, document.PhotoDescription{Caption: "A photo.", Tags: []string{}, VisibleText: "QUAYSIDE"})
	require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
	mustHideAsset(t, s, asset.ID, asset.Revision, true)
	require.Zero(t, searchCount(t, s, "QUAYSIDE", "relevance"), "hidden photos stay out of ordinary search")
	_, err := s.RespondPhotoSuggestion(ctx, proposal.ID, dismissalOf(ctx, t, s, proposal))
	require.ErrorIs(t, err, photostore.ErrHiddenLocked)
	unlocked := unlockedContext(ctx, t, s, "synthetic-passcode")
	page, err := s.ListPhotoAssets(unlocked, photostore.PhotoBrowseRequest{Query: snapshotTestQuery(t, `{"text":"QUAYSIDE"}`), Hidden: true}, nil)
	require.NoError(t, err)
	require.Len(t, page.Items, 1, "an unlocked hidden browse finds suggestion text")
	_, err = s.RespondPhotoSuggestion(unlocked, proposal.ID, dismissalOf(unlocked, t, s, proposal))
	require.NoError(t, err)
}

func checkPhotoSuggestionAcceptsSelectedFieldsAndDismissesTheRest(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	asset := albumAsset(t, s, "accept.jpg")
	proposal := putPhotoSuggestion(t, s, asset, document.PhotoDescription{Caption: "A harbor.", Tags: []string{"coast", "sunset"}, VisibleText: "QUAYSIDE"})

	_, err := s.RespondPhotoSuggestion(ctx, proposal.ID, photostore.PhotoSuggestionResponse{Response: "accepted"})
	require.ErrorIs(t, err, photostore.ErrInvalidPhotoSuggestionResponse, "an acceptance names its fields")
	_, err = s.RespondPhotoSuggestion(ctx, proposal.ID, photostore.PhotoSuggestionResponse{Response: "dismissed", Caption: true})
	require.ErrorIs(t, err, photostore.ErrInvalidPhotoSuggestionResponse, "a dismissal names none")
	_, err = s.RespondPhotoSuggestion(ctx, proposal.ID, photostore.PhotoSuggestionResponse{AssetID: proposal.AssetID, AssetRevision: proposal.AssetRevision, SourceRevision: proposal.SourceRevision, NodeRevision: proposal.NodeRevision, Response: "accepted", Tags: []string{"other"}})
	require.ErrorIs(t, err, photostore.ErrPhotoSuggestionConflict, "a tag that was never suggested is not pending")

	for _, revision := range []string{"asset", "source", "node", "zero source"} {
		request := photostore.PhotoSuggestionResponse{AssetID: proposal.AssetID, AssetRevision: proposal.AssetRevision, SourceRevision: proposal.SourceRevision, NodeRevision: proposal.NodeRevision, Response: "accepted", Caption: true, Tags: []string{"coast"}}
		switch revision {
		case "asset":
			request.AssetRevision++
		case "source":
			request.SourceRevision++
		case "node":
			request.NodeRevision++
		case "zero source":
			request.SourceRevision = 0
		}
		_, err = s.RespondPhotoSuggestion(ctx, proposal.ID, request)
		require.ErrorIs(t, err, photostore.ErrPhotoSuggestionConflict, revision)
	}

	accepted := mustRespond(t, s, proposal.ID, photostore.PhotoSuggestionResponse{AssetID: proposal.AssetID, AssetRevision: proposal.AssetRevision, SourceRevision: proposal.SourceRevision, NodeRevision: proposal.NodeRevision, Response: "accepted", Caption: true, Tags: []string{"coast"}})
	require.Equal(t, document.PhotoDescription{Tags: []string{"sunset"}, VisibleText: "QUAYSIDE"}, accepted.Value)
	require.NotNil(t, accepted.AuthoredReceipt)
	prepared := mustPrepareAuthored(t, s, photostore.PhotoSetSelection{AssetIDs: []string{asset.ID}})
	require.Equal(t, "A harbor.", prepared.Targets[0].Values.Caption)
	require.Len(t, prepared.Targets[0].Tags, 1)
	require.Equal(t, accepted.Value, prepared.Suggestions[0].Value, "what remains stays pending")

	_, err = s.RespondPhotoSuggestion(ctx, proposal.ID, photostore.PhotoSuggestionResponse{AssetID: accepted.AssetID, AssetRevision: accepted.AssetRevision, SourceRevision: accepted.SourceRevision, NodeRevision: accepted.NodeRevision, Response: "accepted", Caption: true})
	require.ErrorIs(t, err, photostore.ErrPhotoSuggestionConflict, "an accepted field is no longer pending")

	// The revisions the last response returned authorize the next acceptance.
	next := mustRespond(t, s, proposal.ID, photostore.PhotoSuggestionResponse{AssetID: accepted.AssetID, AssetRevision: accepted.AssetRevision, SourceRevision: accepted.SourceRevision, NodeRevision: accepted.NodeRevision, Response: "accepted", Tags: []string{"sunset"}})
	require.Equal(t, document.PhotoDescription{Tags: []string{}, VisibleText: "QUAYSIDE"}, next.Value)

	dismissed := mustRespond(t, s, proposal.ID, dismissalOf(ctx, t, s, proposal))
	require.Empty(t, dismissed.Value.VisibleText)
	require.Empty(t, photoSuggestionValues(t, s, asset.ID))
	_, err = s.RespondPhotoSuggestion(ctx, proposal.ID, dismissalOf(ctx, t, s, proposal))
	require.ErrorIs(t, err, photostore.ErrPhotoSuggestionConflict)
	checkRetentionMetadata(t, s)
}

func checkPhotoSuggestionResponseChecksTheAssetItWasReviewedUnder(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	response := func(proposal photostore.PhotoSuggestion, kind string) photostore.PhotoSuggestionResponse {
		request := photostore.PhotoSuggestionResponse{AssetID: proposal.AssetID, AssetRevision: proposal.AssetRevision, SourceRevision: proposal.SourceRevision, NodeRevision: proposal.NodeRevision, Response: kind}
		if kind == "accepted" {
			request.Caption, request.Tags = true, []string{"coast"}
		}
		return request
	}
	dismissal := func(proposal photostore.PhotoSuggestion) photostore.PhotoSuggestionResponse {
		return response(proposal, "dismissed")
	}
	dismissed := func(s *Store, proposal photostore.PhotoSuggestion) bool {
		var value bool
		require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT dismissed FROM photo_suggestions WHERE suggestion_id=$1`, proposal.ID).Scan(&value))
		return value
	}
	for _, kind := range []string{"accepted", "dismissed"} {
		t.Run("file moved to another photo, "+kind, func(t *testing.T) {
			t.Parallel()
			s := newStore(t)
			ctx := t.Context()
			source := albumAsset(t, s, "moved-from.jpg")
			target := albumAsset(t, s, "moved-to.jpg")
			proposal := putPhotoSuggestion(t, s, source, document.PhotoDescription{Caption: "A harbor.", Tags: []string{"coast"}})
			file := source.Files[0]
			mustDetach(t, s, source.ID, source.Revision, file.ID, photostore.PhotoDetachOptions{})
			mustAttach(t, s, target.ID, target.Revision, file.NodeID, "", nil)

			prepared := mustPrepareAuthored(t, s, photostore.PhotoSetSelection{AssetIDs: []string{target.ID}})
			index := slices.IndexFunc(prepared.Targets, func(target photostore.PhotoPreparedTarget) bool { return target.NodeID == file.NodeID })
			require.NotEqual(t, -1, index)
			current := prepared.Targets[index]
			request := response(proposal, kind)
			request.AssetRevision, request.SourceRevision, request.NodeRevision = current.AssetRevision, current.Revision, current.NodeRevision
			require.Equal(t, target.ID, current.AssetID)
			require.NotEqual(t, current.AssetID, request.AssetID)
			require.Equal(t, current.AssetRevision, request.AssetRevision)
			require.Equal(t, current.Revision, request.SourceRevision)
			require.Equal(t, current.NodeRevision, request.NodeRevision)
			_, err := s.RespondPhotoSuggestion(ctx, proposal.ID, request)
			require.ErrorIs(t, err, photostore.ErrPhotoSuggestionConflict, "the owner reviewed the file under another photo")
			require.False(t, dismissed(s, proposal), "the pending text stays")
			prepared = mustPrepareAuthored(t, s, photostore.PhotoSetSelection{AssetIDs: []string{target.ID}})
			for _, moved := range prepared.Targets {
				require.Empty(t, moved.Values.Caption, "the photo that now holds the file gained nothing")
				require.Empty(t, moved.Tags)
			}
		})
	}
	t.Run("revisions moved on", func(t *testing.T) {
		t.Parallel()
		s := newStore(t)
		ctx := t.Context()
		asset := albumAsset(t, s, "dismiss-stale.jpg")
		proposal := putPhotoSuggestion(t, s, asset, document.PhotoDescription{Caption: "A harbor."})
		mustEditBatch(t, s, photostore.PhotoAuthoredBatch{Targets: preparedPhotoTargets(ctx, t, s, photostore.PhotoSetSelection{AssetIDs: []string{asset.ID}}), Patch: vaultrecord.PhotoAuthoredPatch{Rating: new(3)}})

		_, err := s.RespondPhotoSuggestion(ctx, proposal.ID, dismissal(proposal))
		require.ErrorIs(t, err, photostore.ErrPhotoSuggestionConflict, "the photo changed since the owner looked")
		require.False(t, dismissed(s, proposal))
		prepared := mustPrepareAuthored(t, s, photostore.PhotoSetSelection{AssetIDs: []string{asset.ID}})
		require.Len(t, prepared.Suggestions, 1)
		_, err = s.RespondPhotoSuggestion(ctx, proposal.ID, dismissal(prepared.Suggestions[0]))
		require.NoError(t, err, "a current suggestion can be dismissed")
		require.True(t, dismissed(s, proposal))
	})
}

func TestPhotoSuggestionRanksBelowAuthoredTextAndMarksItself(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	authored := albumAsset(t, s, "authored.jpg")
	machine := albumAsset(t, s, "machine.jpg")
	mustEditBatch(t, s, photostore.PhotoAuthoredBatch{Targets: preparedPhotoTargets(ctx, t, s, photostore.PhotoSetSelection{AssetIDs: []string{authored.ID}}), Patch: vaultrecord.PhotoAuthoredPatch{Caption: new("harbor")}})
	putPhotoSuggestion(t, s, machine, document.PhotoDescription{Caption: "harbor"})
	// Each needs only part of the AND query from its suggestion, or none of it.
	split := albumAsset(t, s, "split.jpg")
	owned := albumAsset(t, s, "owned-both.jpg")
	mustEditBatch(t, s, photostore.PhotoAuthoredBatch{Targets: preparedPhotoTargets(ctx, t, s, photostore.PhotoSetSelection{AssetIDs: []string{split.ID}}), Patch: vaultrecord.PhotoAuthoredPatch{Caption: new("quay")}})
	putPhotoSuggestion(t, s, split, document.PhotoDescription{Tags: []string{"boat"}})
	mustEditBatch(t, s, photostore.PhotoAuthoredBatch{Targets: preparedPhotoTargets(ctx, t, s, photostore.PhotoSetSelection{AssetIDs: []string{owned.ID}}), Patch: vaultrecord.PhotoAuthoredPatch{Caption: new("We tied the little boat up beside the old stone quay before the storm came in")}})
	putPhotoSuggestion(t, s, owned, document.PhotoDescription{VisibleText: "boat"})

	page := browsePhotoPage(t, s, `{"syntax":"simple","text":"harbor","sort":{"field":"relevance","direction":"desc"}}`)
	require.Len(t, page.Items, 2)
	require.Equal(t, authored.ID, page.Items[0].AssetID, "authored text ranks first")
	require.False(t, page.Items[0].MatchedAISuggestion)
	require.Equal(t, machine.ID, page.Items[1].AssetID)
	require.True(t, page.Items[1].MatchedAISuggestion)

	for _, tc := range []struct{ form, marked string }{
		{`{"syntax":"simple","text":"harbor","sort":{"field":"name","direction":"asc"}}`, machine.ID},
		{`{"syntax":"simple","text":"harbor","sort":{"field":"capture_time","direction":"desc"}}`, machine.ID},
		{`{"syntax":"advanced","text":"\"harbor\" OR name:zzz","sort":{"field":"name","direction":"asc"}}`, machine.ID},
		{`{"syntax":"advanced","text":"\"harbor\" OR name:zzz","sort":{"field":"relevance","direction":"desc"}}`, machine.ID},
		// Only the photo that needs its suggestion to match the whole query carries the mark.
		{`{"syntax":"advanced","text":"quay AND boat","sort":{"field":"relevance","direction":"desc"}}`, split.ID},
		{`{"syntax":"advanced","text":"quay AND boat","sort":{"field":"name","direction":"desc"}}`, split.ID},
		{`{"syntax":"advanced","text":"quay AND boat","sort":{"field":"capture_time","direction":"desc"}}`, split.ID},
	} {
		page = browsePhotoPage(t, s, tc.form)
		require.Len(t, page.Items, 2, tc.form)
		for _, item := range page.Items {
			require.Equal(t, item.AssetID == tc.marked, item.MatchedAISuggestion, "only the suggestion-only match carries the mark: %s", tc.form)
		}
	}

	// The short caption scores higher on "quay" alone than the natural sentence does on both words,
	// so only the suggestion-aware tier keeps the fully authored match first.
	raw := `{"syntax":"advanced","text":"quay AND boat","sort":{"field":"relevance","direction":"desc"}}`
	page = browsePhotoPage(t, s, raw)
	require.Len(t, page.Items, 2)
	require.Equal(t, owned.ID, page.Items[0].AssetID, "a fully authored match ranks above one that needs suggestion text")
	require.Equal(t, split.ID, page.Items[1].AssetID)

	service := querystore.NewQuerySnapshotService(s.Query)
	t.Cleanup(func() { require.NoError(t, service.Close()) })
	snapshot, err := service.Create(ctx, "owner", querystore.SnapshotRequest{Photos: true, Query: snapshotTestQuery(t, raw)})
	require.NoError(t, err)
	require.Len(t, snapshot.Rows, 2)
	require.Equal(t, owned.ID, snapshot.Rows[0].AssetID, "a frozen snapshot keeps the same order")
}

func TestPhotoSuggestionCollapsedSharedRAW(t *testing.T) {
	t.Parallel()
	for _, dc := range walkTestDrivers() {
		t.Run(dc.name, func(t *testing.T) {
			s := newTestStoreWithDriver(t, dc.driver)
			s.PhotoSearchTest = &corestore.PhotoSearchTestHooks{}

			mustSetPhotoSettings(t, s, 1, photostore.PhotoSettingsUpdate{Preference: new("image")})
			suggested := albumAsset(t, s, "suggested.jpg")
			plain := albumAsset(t, s, "plain.jpg")
			hash := browseHash("shared-raw-suggestion")
			suggestedRAW := browsePhotoNode(t, s, "harbor-suggested.cr2", hash, "application/octet-stream")
			plainRAW := browsePhotoNode(t, s, "harbor-plain.cr2", hash, "application/octet-stream")
			suggested = mustAttach(t, s, suggested.ID, suggested.Revision, suggestedRAW.ID, photostore.PhotoRoleRAW, nil)
			mustAttach(t, s, plain.ID, plain.Revision, plainRAW.ID, photostore.PhotoRoleRAW, nil)
			mustExec(t, s.DB, `UPDATE nodes SET modified_at='2020-01-01T00:00:00.000000000Z' WHERE id=$1`, plainRAW.ID)
			putPhotoSuggestion(t, s, suggested, document.PhotoDescription{Caption: "harbor"})
			value := snapshotTestQuery(t, `{"text":"harbor","filters":{"collapse_duplicates":true},"sort":{"field":"relevance","direction":"desc"}}`)
			request := photostore.PhotoBrowseRequest{Query: value}
			check := func(t *testing.T) {
				t.Helper()
				page := mustBrowse(t, s, request, nil)
				require.Len(t, page.Items, 2)
				for _, item := range page.Items {
					require.Equal(t, item.AssetID == suggested.ID, item.MatchedAISuggestion)
				}
			}
			t.Run("first relevance", check)
			searches := 0
			recordPhotoFTSSearches(t, s, &searches)
			t.Run("cached relevance", check)
			require.Zero(t, searches)
			zero := 0
			s.PhotoSearchTest.Budget = &zero
			t.Run("uncached relevance", check)
		})
	}
}

func TestPhotoSuggestionCollapsedPositive(t *testing.T) {
	t.Parallel()
	for _, dc := range walkTestDrivers() {
		t.Run(dc.name, func(t *testing.T) {
			s := newTestStoreWithDriver(t, dc.driver)
			s.PhotoSearchTest = &corestore.PhotoSearchTestHooks{}

			hash := browseHash("suggestion-collapsed-positive")
			first := browsePhotoNode(t, s, "alpha.jpg", hash, "image/jpeg")
			browsePhotoNode(t, s, "bravo-harbor.jpg", hash, "image/jpeg")
			mustExec(t, s.DB, `UPDATE nodes SET modified_at='2020-01-01T00:00:00.000000000Z' WHERE id=$1`, first.ID)
			asset := mustAssetOf(t, s, first.ID)
			putPhotoSuggestion(t, s, asset, document.PhotoDescription{Caption: "harbor"})
			for _, text := range []string{"harbor", "harbor AND NOT name:other"} {
				t.Run(text, func(t *testing.T) {
					value := snapshotTestQuery(t, fmt.Sprintf(`{"syntax":"advanced","text":%q,"filters":{"collapse_duplicates":true},"sort":{"field":"relevance","direction":"desc"}}`, text))
					request := photostore.PhotoBrowseRequest{Query: value}
					check := func(t *testing.T) {
						t.Helper()
						page := mustBrowse(t, s, request, nil)
						require.Len(t, page.Items, 1)
						require.Equal(t, first.ID, page.Items[0].NodeID)
						require.True(t, page.Items[0].MatchedAISuggestion)
					}
					t.Run("first relevance", check)
					t.Run("cached relevance", check)
					request.Query.Sort.Field = "name"
					t.Run("stored-key sort", check)
					request.Query.Sort.Field = "relevance"
					zero := 0
					s.PhotoSearchTest.Budget = &zero
					t.Run("uncached relevance", check)
					s.PhotoSearchTest.Budget = nil
				})
			}
			hash = browseHash("suggestion-collapsed-positive-authored")
			authored := browsePhotoNode(t, s, "authored-a-harbor.jpg", hash, "image/jpeg")
			browsePhotoNode(t, s, "authored-b-harbor.jpg", hash, "image/jpeg")
			mustExec(t, s.DB, `UPDATE nodes SET modified_at='2020-01-01T00:00:00.000000000Z' WHERE id=$1`, authored.ID)
			authoredAsset := mustAssetOf(t, s, authored.ID)
			putPhotoSuggestion(t, s, authoredAsset, document.PhotoDescription{Caption: "harbor"})
			value := snapshotTestQuery(t, `{"syntax":"advanced","text":"name:authored AND harbor","filters":{"collapse_duplicates":true},"sort":{"field":"relevance","direction":"desc"}}`)
			request := photostore.PhotoBrowseRequest{Query: value}
			check := func(t *testing.T) {
				t.Helper()
				page := mustBrowse(t, s, request, nil)
				require.Len(t, page.Items, 1)
				require.Equal(t, authored.ID, page.Items[0].NodeID)
				require.False(t, page.Items[0].MatchedAISuggestion)
			}
			t.Run("authored first relevance", check)
			t.Run("authored cached relevance", check)
			request.Query.Sort.Field = "name"
			t.Run("authored stored-key sort", check)
			request.Query.Sort.Field = "relevance"
			zero := 0
			s.PhotoSearchTest.Budget = &zero
			t.Run("authored uncached relevance", check)
		})
	}
}

func TestPhotoSuggestionCollapsedNegation(t *testing.T) {
	t.Parallel()
	for _, dc := range walkTestDrivers() {
		t.Run(dc.name, func(t *testing.T) {
			s := newTestStoreWithDriver(t, dc.driver)
			s.PhotoSearchTest = &corestore.PhotoSearchTestHooks{}

			hash := browseHash("suggestion-collapsed-negation")
			first := browsePhotoNode(t, s, "alpha-harbor.jpg", hash, "image/jpeg")
			second := browsePhotoNode(t, s, "bravo-harbor.jpg", hash, "image/jpeg")
			mustExec(t, s.DB, `UPDATE nodes SET modified_at='2020-01-01T00:00:00.000000000Z' WHERE id=$1`, first.ID)
			asset := mustAssetOf(t, s, first.ID)
			putPhotoSuggestion(t, s, asset, document.PhotoDescription{Caption: "coast"})
			mustSavedQuery(t, s, "Coast", []byte(`{"text":"coast"}`))
			mustSavedQuery(t, s, "Harbor without coast", []byte(`{"syntax":"advanced","text":"harbor AND NOT coast"}`))
			searches := 0
			recordPhotoFTSSearches(t, s, &searches)
			for _, text := range []string{"harbor AND NOT coast", "harbor AND NOT saved:Coast", `saved:"Harbor without coast"`} {
				t.Run(text, func(t *testing.T) {
					value := snapshotTestQuery(t, fmt.Sprintf(`{"syntax":"advanced","text":%q,"filters":{"collapse_duplicates":true},"sort":{"field":"relevance","direction":"desc"}}`, text))
					request := photostore.PhotoBrowseRequest{Query: value}
					check := func(t *testing.T) {
						t.Helper()
						page := mustBrowse(t, s, request, nil)
						require.Len(t, page.Items, 1)
						require.Equal(t, second.ID, page.Items[0].NodeID)
						require.True(t, page.Items[0].MatchedAISuggestion)
					}
					t.Run("first relevance", check)
					searches = 0
					t.Run("cached relevance", check)
					require.Zero(t, searches)
					request.Query.Sort.Field = "name"
					t.Run("stored-key sort", check)
					request.Query.Sort.Field = "relevance"
					zero := 0
					s.PhotoSearchTest.Budget = &zero
					t.Run("uncached relevance", check)
					s.PhotoSearchTest.Budget = nil
				})
			}
		})
	}
	t.Run("saved search with collapse", func(t *testing.T) {
		s := newTestStore(t)

		hash := browseHash("saved-suggestion-duplicates")
		first := browsePhotoNode(t, s, "alpha.jpg", hash, "image/jpeg")
		second := browsePhotoNode(t, s, "bravo-harbor.jpg", hash, "image/jpeg")
		plain := browsePhotoNode(t, s, "bravo-plain.jpg", browseHash("saved-suggestion-plain"), "image/jpeg")
		mustExec(t, s.DB, `UPDATE nodes SET modified_at='2020-01-01T00:00:00.000000000Z' WHERE id=$1`, first.ID)
		asset := mustAssetOf(t, s, first.ID)
		putPhotoSuggestion(t, s, asset, document.PhotoDescription{Caption: "harbor"})
		mustSavedQuery(t, s, "Choice", []byte(`{"text":"harbor","filters":{"collapse_duplicates":true}}`))
		for _, tc := range []struct{ name, sort string }{{"first relevance", "relevance"}, {"cached relevance", "relevance"}, {"name", "name"}} {
			t.Run(tc.name, func(t *testing.T) {
				page := browsePhotoPage(t, s, fmt.Sprintf(`{"syntax":"advanced","text":"bravo AND NOT saved:Choice","sort":{"field":%q,"direction":"desc"}}`, tc.sort))
				require.Len(t, page.Items, 2)
				if tc.sort == "relevance" {
					require.Equal(t, plain.ID, page.Items[0].NodeID)
					require.Equal(t, second.ID, page.Items[1].NodeID)
				}
				for _, item := range page.Items {
					require.Equal(t, item.NodeID == second.ID, item.MatchedAISuggestion)
				}
			})
		}
		zero := 0
		s.PhotoSearchTest = &corestore.PhotoSearchTestHooks{Budget: &zero}
		page := browsePhotoPage(t, s, `{"syntax":"advanced","text":"bravo AND NOT saved:Choice","sort":{"field":"relevance","direction":"desc"}}`)
		require.Len(t, page.Items, 2)
		require.Equal(t, plain.ID, page.Items[0].NodeID)
		require.Equal(t, second.ID, page.Items[1].NodeID)
		require.True(t, page.Items[1].MatchedAISuggestion)
	})
}

func TestPhotoSuggestionPlainMatchCanComeFromAnotherFile(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	pair := albumAsset(t, s, "harbor.jpg")
	raw := browsePhotoNode(t, s, "harbor.cr2", browseHash("paired-harbor-raw"), "application/octet-stream")
	pair = mustAttach(t, s, pair.ID, pair.Revision, raw.ID, photostore.PhotoRoleRAW, nil)
	putPhotoSuggestion(t, s, pair, document.PhotoDescription{Tags: []string{"coast"}})
	authored := albumAsset(t, s, "other.jpg")
	mustEditBatch(t, s, photostore.PhotoAuthoredBatch{Targets: preparedPhotoTargets(ctx, t, s, photostore.PhotoSetSelection{AssetIDs: []string{authored.ID}}), Patch: vaultrecord.PhotoAuthoredPatch{Caption: new("lighthouse")}})

	// With suggestions the RAW matches; without them the JPEG matches instead.
	// The photo still has a filename match, which ranks above an authored caption.
	const text = `(extension:cr2 AND name:harbor AND coast) OR (extension:jpg AND NOT coast) OR lighthouse`
	for _, sort := range []string{"name", "relevance"} {
		t.Run(sort+" badge", func(t *testing.T) {
			page := browsePhotoPage(t, s, fmt.Sprintf(`{"syntax":"advanced","text":%q,"sort":{"field":%q,"direction":"desc"}}`, text, sort))
			require.Len(t, page.Items, 2)
			index := slices.IndexFunc(page.Items, func(row photostore.PhotoBrowseRow) bool { return row.AssetID == pair.ID })
			require.NotEqual(t, -1, index)
			require.False(t, page.Items[index].MatchedAISuggestion, "another file in the photo matches without the suggestion")
		})
	}
	query := fmt.Sprintf(`{"syntax":"advanced","text":%q,"sort":{"field":"relevance","direction":"desc"}}`, text)
	t.Run("relevance order", func(t *testing.T) {
		page := browsePhotoPage(t, s, query)
		require.Len(t, page.Items, 2)
		require.Equal(t, pair.ID, page.Items[0].AssetID, "the filename match keeps its rank")
		require.Equal(t, authored.ID, page.Items[1].AssetID)
	})
	t.Run("snapshot order", func(t *testing.T) {
		service := querystore.NewQuerySnapshotService(s.Query)
		t.Cleanup(func() { require.NoError(t, service.Close()) })
		snapshot, err := service.Create(ctx, "owner", querystore.SnapshotRequest{Photos: true, Query: snapshotTestQuery(t, query)})
		require.NoError(t, err)
		require.Len(t, snapshot.Rows, 2)
		require.Equal(t, pair.ID, snapshot.Rows[0].AssetID, "a frozen snapshot keeps the filename match first")
		require.Equal(t, authored.ID, snapshot.Rows[1].AssetID)
	})
}

func TestPhotoSearchDismissalRestoresUnsuggestedRankingAndMarks(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	asset := albumAsset(t, s, "harbor.jpg")
	albumAsset(t, s, "harbor-pier.jpg")
	before := map[string][]photostore.PhotoBrowseRow{}
	for _, sort := range []string{"relevance", "name"} {
		before[sort] = browsePhotoPage(t, s, fmt.Sprintf(`{"text":"harbor","sort":{"field":%q,"direction":"desc"}}`, sort)).Items
	}
	proposal := putPhotoSuggestion(t, s, asset, document.PhotoDescription{Caption: "harbor"})
	mustRespond(t, s, proposal.ID, dismissalOf(ctx, t, s, proposal))

	for _, sort := range []string{"relevance", "name"} {
		page := browsePhotoPage(t, s, fmt.Sprintf(`{"text":"harbor","sort":{"field":%q,"direction":"desc"}}`, sort))
		require.Equal(t, before[sort], page.Items, "decided suggestions preserve authored ranking and suggestion marks")
	}
}

func TestPhotoSnapshotSearchKeepsItsRowsWhenASuggestionIsDecidedBetweenPages(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	// A full first page of authored matches, then the one photo that matches through its suggestion.
	authored := make(map[string]bool)
	for i := range 50 {
		asset := albumAsset(t, s, fmt.Sprintf("authored-%02d.jpg", i))
		mustEditBatch(t, s, photostore.PhotoAuthoredBatch{Targets: preparedPhotoTargets(ctx, t, s, photostore.PhotoSetSelection{AssetIDs: []string{asset.ID}}), Patch: vaultrecord.PhotoAuthoredPatch{Caption: new("harbor")}})
		authored[asset.ID] = true
	}
	machine := albumAsset(t, s, "machine.jpg")
	proposal := putPhotoSuggestion(t, s, machine, document.PhotoDescription{Caption: "harbor"})

	service := querystore.NewQuerySnapshotService(s.Query)
	t.Cleanup(func() { require.NoError(t, service.Close()) })
	first, err := service.Create(ctx, "owner", querystore.SnapshotRequest{Photos: true, PageSize: 50, Query: snapshotTestQuery(t, `{"syntax":"simple","text":"harbor","sort":{"field":"relevance","direction":"desc"}}`)})
	require.NoError(t, err)
	require.Len(t, first.Rows, 50)
	for _, row := range first.Rows {
		require.True(t, authored[row.AssetID], "authored text ranks first")
	}
	require.NotEmpty(t, first.NextCursor)

	// The owner dismisses the suggestion after the first page.
	mustRespond(t, s, proposal.ID, dismissalOf(ctx, t, s, proposal))
	next, err := service.Page(ctx, "owner", first.SnapshotID, first.NextCursor)
	require.NoError(t, err)
	require.Len(t, next.Rows, 1, "the frozen second page still lists the photo that matched through its suggestion")
	require.Equal(t, machine.ID, next.Rows[0].AssetID)
	back, err := service.Page(ctx, "owner", first.SnapshotID, next.PrevCursor)
	require.NoError(t, err)
	require.Equal(t, first.Rows, back.Rows)
}

func checkPhotoSuggestionOffersNothingTheOwnerAlreadyHas(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	for _, tc := range []struct {
		owned, suggested string
		tags, offered    []string
	}{
		{"Coast", "Coast", []string{"Coast", "sunset"}, []string{"sunset"}},
		{"US", "us", []string{"us"}, []string{"us"}},
		{"CAFÉ", "café", []string{"café"}, []string{"café"}},
	} {
		t.Run(tc.owned, func(t *testing.T) {
			t.Parallel()
			s := newStore(t)
			ctx := t.Context()
			asset := albumAsset(t, s, "owned.jpg")
			proposal := putPhotoSuggestion(t, s, asset, document.PhotoDescription{Caption: "A harbor.", Tags: tc.tags})

			tag := mustTag(t, s, tc.owned)
			mustAssignTag(t, s, tag.ID, asset.Files[0].NodeID, corestore.UnconditionalRev)
			offered := photoSuggestionValues(t, s, asset.ID)
			require.Len(t, offered, 1)
			require.Equal(t, document.PhotoDescription{Caption: "A harbor.", Tags: tc.offered}, offered[0].Value)

			if tc.owned != tc.suggested {
				accepted := acceptPhotoSuggestion(t, s, proposal, false, tc.suggested)
				require.NotNil(t, accepted.AuthoredReceipt)
				_, total, err := s.Tags(ctx, 10, 0)
				require.NoError(t, err)
				require.Equal(t, 2, total, "the case variant is its own tag")
				assigned := mustPrepareAuthored(t, s, photostore.PhotoSetSelection{AssetIDs: []string{asset.ID}})
				require.Len(t, assigned.Targets[0].Tags, 2)
				require.Contains(t, assigned.Targets[0].Tags, tag.ID)
				return
			}

			mustEditBatch(t, s, photostore.PhotoAuthoredBatch{Targets: preparedPhotoTargets(ctx, t, s, photostore.PhotoSetSelection{AssetIDs: []string{asset.ID}}), Patch: vaultrecord.PhotoAuthoredPatch{Caption: new("A harbor.")}})
			offered = photoSuggestionValues(t, s, asset.ID)
			require.Len(t, offered, 1)
			require.Equal(t, document.PhotoDescription{Tags: []string{"sunset"}}, offered[0].Value, "a caption typed identically is no longer offered")

			acceptPhotoSuggestion(t, s, proposal, false, "sunset")
			require.Empty(t, photoSuggestionValues(t, s, asset.ID), "nothing left to offer")

			// The same holds when the owner authored the values before the description arrived.
			early := albumAsset(t, s, "authored-first.jpg")
			mustEditBatch(t, s, photostore.PhotoAuthoredBatch{Targets: preparedPhotoTargets(ctx, t, s, photostore.PhotoSetSelection{AssetIDs: []string{early.ID}}), Patch: vaultrecord.PhotoAuthoredPatch{Caption: new("A harbor.")}, Keywords: []photostore.PhotoKeywordEdit{{TagID: tag.ID, Assign: true}}})
			publishPhotoDescription(t, s, early, producerA, false, document.PhotoDescription{Caption: "A harbor.", Tags: []string{"Coast", "sunset"}})
			// Reading filters owned values again, so check what publication stored.
			var caption, tags string
			require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT caption,tags_json FROM photo_suggestions WHERE content_version_id=(SELECT current_version_id FROM nodes WHERE id=$1)`, early.Files[0].NodeID).Scan(&caption, &tags))
			require.Empty(t, caption, "publication leaves out the authored caption")
			require.JSONEq(t, `["sunset"]`, tags, "publication leaves out the assigned tag")
		})
	}
}

func TestPhotoSuggestionBackupKeepsDecisions(t *testing.T) {
	t.Parallel()
	t.Run("regenerates only open fields", func(t *testing.T) {
		t.Parallel()
		s := newTestStore(t)
		ctx := t.Context()
		asset := albumAsset(t, s, "restored.jpg")
		proposal := putPhotoSuggestion(t, s, asset, document.PhotoDescription{Caption: "A harbor.", Tags: []string{"coast", "sunset", "boats"}, VisibleText: "QUAYSIDE"})
		acceptPhotoSuggestion(t, s, proposal, true, "coast")
		// The owner rewrites the accepted caption and removes the accepted tag.
		mustEditBatch(t, s, photostore.PhotoAuthoredBatch{Targets: preparedPhotoTargets(ctx, t, s, photostore.PhotoSetSelection{AssetIDs: []string{asset.ID}}), Patch: vaultrecord.PhotoAuthoredPatch{Caption: new("My caption.")}})
		coast, err := s.TagByName(ctx, "coast")
		require.NoError(t, err)
		_, err = s.UnassignTag(ctx, coast.ID, asset.Files[0].NodeID, corestore.UnconditionalRev)
		require.NoError(t, err)

		var backup bytes.Buffer
		require.NoError(t, s.ExportMetadata(ctx, &backup))
		for _, term := range []string{"sunset", "boats", "QUAYSIDE"} {
			require.NotContains(t, backup.String(), term, "pending text is not backed up")
		}
		require.Equal(t, 1, strings.Count(backup.String(), `"type":"photo_suggestion"`))

		restored := restoredFromExport(t, s)
		require.NoError(t, restored.ValidateMetadata(ctx))
		require.Empty(t, photoSuggestionValues(t, restored, asset.ID), "nothing is shown until the description is regenerated")
		publishPhotoDescription(t, restored, asset, producerA, false, document.PhotoDescription{Caption: "Regenerated.", Tags: []string{"coast", "sunset", "harbor"}, VisibleText: "NEW TEXT"})
		regenerated := photoSuggestionValues(t, restored, asset.ID)
		require.Len(t, regenerated, 1)
		require.Equal(t, document.PhotoDescription{Tags: []string{"sunset", "harbor"}, VisibleText: "NEW TEXT"}, regenerated[0].Value,
			"the resolved caption and the removed tag are not offered again")
	})
	t.Run("regenerates through another producer", func(t *testing.T) {
		t.Parallel()
		s := newTestStore(t)
		asset := albumAsset(t, s, "switched.jpg")
		proposal := putPhotoSuggestion(t, s, asset, document.PhotoDescription{Caption: "A harbor.", Tags: []string{"coast", "sunset"}})
		acceptPhotoSuggestion(t, s, proposal, true)

		restored := restoredFromExport(t, s)
		publishPhotoDescription(t, restored, asset, producerB, false, document.PhotoDescription{Caption: "Regenerated.", Tags: []string{"coast", "sunset"}})
		regenerated := photoSuggestionValues(t, restored, asset.ID)
		require.Len(t, regenerated, 1)
		require.Equal(t, document.PhotoDescription{Tags: []string{"coast", "sunset"}}, regenerated[0].Value, "the resolved caption stays resolved")
	})
	t.Run("keeps another producer's unresolved fields awaiting past a dismissed producer", func(t *testing.T) {
		t.Parallel()
		s := newTestStore(t)
		ctx := t.Context()
		asset := albumAsset(t, s, "replaced.jpg")
		freshAsset := albumAsset(t, s, "fresh.jpg")
		first := putPhotoSuggestion(t, s, asset, document.PhotoDescription{Caption: "From A."})
		mustRespond(t, s, first.ID, dismissalOf(ctx, t, s, first))
		publishPhotoDescription(t, s, asset, producerB, true, document.PhotoDescription{Caption: "From B.", Tags: []string{"coast", "sunset"}})
		second := photoSuggestionValues(t, s, asset.ID)
		require.Len(t, second, 1)
		acceptPhotoSuggestion(t, s, second[0], true, "coast")

		restored := restoredFromExport(t, s)
		// Backfill lists the restored photo for B only; the fresh photo wants A.
		version := func(asset photostore.PhotoAsset) string {
			node := mustNode(t, restored, asset.Files[0].NodeID)
			// Building the request publishes the ready grid preview that makes the photo a target.
			photoDescriptionJobRequest(t, restored, node.CurrentVersionID, producerA, false)
			return node.CurrentVersionID
		}
		restoredVersion, freshVersion := version(asset), version(freshAsset)
		targets := func(producer string, restoredOnly bool) []string {
			page, err := restored.PhotoDescriptionTargets(ctx, producer, producer, "", 10, restoredOnly, false)
			require.NoError(t, err)
			ids := []string{}
			for _, version := range page {
				ids = append(ids, version.ID)
			}
			slices.Sort(ids)
			return ids
		}
		require.Equal(t, []string{freshVersion}, targets(producerA, false), "A dismissed the restored photo, so only the fresh one wants A")
		require.Empty(t, targets(producerA, true), "nothing is re-run for the producer that was dismissed")
		require.ElementsMatch(t, []string{restoredVersion, freshVersion}, targets(producerB, false))
		require.Equal(t, []string{restoredVersion}, targets(producerB, true), "B is offered its restored photo and no fresh one")

		again := restoredFromExport(t, restored)
		publishPhotoDescription(t, again, asset, producerB, false, document.PhotoDescription{Caption: "Regenerated.", Tags: []string{"coast", "sunset", "boats"}})
		regenerated := photoSuggestionValues(t, again, asset.ID)
		require.Len(t, regenerated, 1)
		require.Equal(t, document.PhotoDescription{Tags: []string{"sunset", "boats"}}, regenerated[0].Value, "only B's unresolved fields come back")
		var dismissed int
		require.NoError(t, again.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM photo_suggestions WHERE producer_fingerprint=? AND dismissed`, producerA).Scan(&dismissed))
		require.Equal(t, 1, dismissed, "A's dismissal survives")
		require.NoError(t, again.ValidateMetadata(ctx))
	})
}

func TestPhotoSuggestionBackupKeepsCompletion(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		publish document.PhotoDescription
		respond func(*testing.T, *Store, photostore.PhotoSuggestion)
		settled bool
	}{
		{"every caption and tag accepted", document.PhotoDescription{Caption: "A harbor.", Tags: []string{"coast", "sunset"}},
			func(t *testing.T, s *Store, proposal photostore.PhotoSuggestion) {
				t.Helper()
				acceptPhotoSuggestion(t, s, proposal, true, "coast", "sunset")
			}, true},
		{"nothing to review", document.PhotoDescription{}, nil, true},
		{"partly accepted", document.PhotoDescription{Caption: "A harbor.", Tags: []string{"coast", "sunset"}},
			func(t *testing.T, s *Store, proposal photostore.PhotoSuggestion) {
				t.Helper()
				acceptPhotoSuggestion(t, s, proposal, true, "coast")
			}, false},
		{"visible text left to review", document.PhotoDescription{Caption: "A harbor.", VisibleText: "QUAYSIDE"},
			func(t *testing.T, s *Store, proposal photostore.PhotoSuggestion) {
				t.Helper()
				acceptPhotoSuggestion(t, s, proposal, true)
			}, false},
		{"pending only", document.PhotoDescription{Caption: "A harbor.", Tags: []string{"coast"}}, nil, false},
		{"dismissed", document.PhotoDescription{Caption: "A harbor."},
			func(t *testing.T, s *Store, proposal photostore.PhotoSuggestion) {
				t.Helper()
				mustRespond(t, s, proposal.ID, dismissalOf(t.Context(), t, s, proposal))
			}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newTestStore(t)
			ctx := t.Context()
			asset := albumAsset(t, s, "completion.jpg")
			publishPhotoDescription(t, s, asset, producerA, false, tc.publish)
			node := mustNode(t, s, fileByID(asset.Files, *asset.DisplayFileID).NodeID)
			if tc.respond != nil {
				values := photoSuggestionValues(t, s, asset.ID)
				require.Len(t, values, 1)
				tc.respond(t, s, values[0])
			}
			current := s
			for restore := 1; restore <= 2; restore++ {
				current = restoredFromExport(t, current)
				require.NoError(t, current.ValidateMetadata(ctx))
				settled, err := current.PhotoDescriptionSettled(ctx, node.CurrentVersionID, producerA, false)
				require.NoError(t, err)
				require.Equal(t, tc.settled, settled, "after restore %d, fresh consent backfills only a description still owed", restore)
			}
			// Fresh consent runs the automatic backfill, which publishes only when the version is owed one.
			publishPhotoDescription(t, current, asset, producerA, false, document.PhotoDescription{Caption: "Again.", Tags: []string{"harbor"}, VisibleText: "NEW"})
			regenerated := photoSuggestionValues(t, current, asset.ID)
			if tc.settled {
				require.Empty(t, regenerated)
			} else {
				require.Len(t, regenerated, 1)
				require.NotEmpty(t, regenerated[0].Value.Tags)
			}
		})
	}
}

func TestPhotoDescriptionPredicates(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	asset := albumAsset(t, s, "predicates.jpg")
	version := func() string {
		node := mustNode(t, s, fileByID(asset.Files, *asset.DisplayFileID).NodeID)
		return node.CurrentVersionID
	}()
	settled := func(explicitProducer string) bool {
		value, err := s.PhotoDescriptionSettled(ctx, version, explicitProducer, explicitProducer != "")
		require.NoError(t, err)
		return value
	}
	require.False(t, settled(""), "a version without rows wants a description")
	require.False(t, settled(producerB))

	proposal := putPhotoSuggestion(t, s, asset, document.PhotoDescription{Caption: "From A."})
	require.True(t, settled(""), "a live suggestion settles automatic work")
	require.True(t, settled(producerA), "the current producer needs no refresh")
	require.False(t, settled(producerB), "A's pending text has no confirmed rotation to settle B's explicit request")

	mustRespond(t, s, proposal.ID, dismissalOf(ctx, t, s, proposal))
	require.True(t, settled(""), "a changed default profile never re-describes a dismissal")
	require.True(t, settled(producerA), "the producer of a dismissal is not asked again")
	require.False(t, settled(producerB), "B may replace text dismissed from A")
	for _, decision := range []string{"accepted", "dismissed"} {
		t.Run(decision, func(t *testing.T) {
			s := newTestStore(t)
			ctx := t.Context()
			asset := albumAsset(t, s, "settled.jpg")
			publishPhotoDescription(t, s, asset, producerA, false, document.PhotoDescription{Caption: "A harbor.", Rotation: new(90)})
			proposals := photoSuggestionValues(t, s, asset.ID)
			require.Len(t, proposals, 2)
			if decision == "accepted" {
				acceptPhotoSuggestion(t, s, proposals[0], true)
			} else {
				mustRespond(t, s, proposals[0].ID, dismissalOf(ctx, t, s, proposals[0]))
			}
			proposals = photoSuggestionValues(t, s, asset.ID)
			require.Len(t, proposals, 1)
			rotation := proposals[0]
			mustRespond(t, s, rotation.ID, photostore.PhotoSuggestionResponse{AssetID: rotation.AssetID, AssetRevision: rotation.AssetRevision, SourceRevision: rotation.SourceRevision, NodeRevision: rotation.NodeRevision, Response: "accepted", Rotation: rotation.Rotation})
			settled, err := s.PhotoDescriptionSettled(ctx, rotation.ContentVersionID, producerB, true)
			require.NoError(t, err)
			require.Equal(t, decision == "accepted", settled, "confirmed rotation settles accepted text; another producer may replace dismissed text")
		})
	}
}

// photoDescriptionJobRequest builds the queue request a description job
// carries for the version's displayed photo.
func photoDescriptionJobRequest(t *testing.T, s *Store, versionID, producer string, explicit bool) processingstore.RenditionJobRequest {
	t.Helper()
	return photoVisionJobRequest(t, s, versionID, producer, explicit, "synthetic-rendition")
}

func photoVisionJobRequest(t *testing.T, s *Store, versionID, producer string, explicit bool, provider string) processingstore.RenditionJobRequest {
	t.Helper()
	ctx := t.Context()
	version := mustVersion(t, s, versionID)
	recipe, err := document.BuiltInVisualPreviewRecipe("grid")
	require.NoError(t, err)
	preview, err := s.PublishVisualPreviewGeneration(ctx, version.ID, readyVisualPreviewWithRecipe(t, version.BlobHash, fakeHash("c3"), 9, recipe), &corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: 9})
	require.NoError(t, err)
	profile := catalogProcessingProfileWith(t, false, func(p *document.ProcessingProfileV1) {
		p.Rendition.Descriptor.ID = provider
		p.Rendition.AdapterContract = document.VisionAdapterContract
		p.Rendition.DeploymentFingerprint = producer
		p.RetentionDisclosure.RetainSanitizedMarkdown = false
		p.RetentionDisclosure.RetainTypedArtifacts = false
	})
	request := renditionJobTestRequest(version.ID, profile)
	request.ExecutionIdentity.Authorization.ProviderID = provider
	request.ExecutionIdentity.Authorization.SourceSHA256 = version.BlobHash
	request.ExecutionIdentity.Upload.SHA256 = version.BlobHash
	request.CapturedArtifactPolicy = []byte(`{"roles":[{"max_count":1,"min_count":1,"role":"normalized_evidence"}],"version":1}`)
	request.Authorization.InputClasses = []string{"derived_upload"}
	request.Authorization.RetainedArtifactClasses = []string{"normalized_evidence"}
	request.ExecutionIdentity.Upload.InputKind = document.RenditionInputDerivedUpload
	request.ExecutionIdentity.Upload.InputBinding = processingstore.PhotoDescriptionInputBinding(version.ID, preview.Checksum)
	request.ExecutionIdentity.Authorization.InputKind = document.RenditionInputDerivedUpload
	request.ExplicitStart = explicit
	return request
}

func photoDescriptionResult(caption string) *document.RenditionResult {
	return &document.RenditionResult{Artifacts: []document.RenditionArtifact{{Role: document.EvidenceArtifactStructured, Payload: []byte(`{"caption":"` + caption + `","tags":[],"visible_text":""}`)}}}
}

// startPhotoDescription enqueues the request and begins its provider call.
func startPhotoDescription(t *testing.T, s *Store, request processingstore.RenditionJobRequest, at time.Time) (processingstore.RenditionJob, processingstore.RenditionJobWaiter, processingstore.RenditionJobClaim) {
	t.Helper()
	job, waiter := mustEnqueueRendition(t, s, request)
	claim, err := s.ClaimRenditionJob(t.Context(), job.ID, "description-worker", at, time.Hour, nil)
	require.NoError(t, err)
	_, err = s.BeginRenditionProvider(t.Context(), claim, waiter.ID, at, renditionJobTestSnapshot(request))
	require.NoError(t, err)
	return job, waiter, claim
}

func checkPhotoDescriptionJobPublishesOneSuggestionAndSettles(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	asset := albumAsset(t, s, "job.jpg")
	node := mustNode(t, s, asset.Files[0].NodeID)
	request := photoDescriptionJobRequest(t, s, node.CurrentVersionID, producerB, false)
	grantRenditionJobConsent(t, s, request)
	at := time.Now().UTC().Add(time.Minute)
	_, _, claim := startPhotoDescription(t, s, request, at)
	_, before, err := s.VaultChanges(ctx, "", 500)
	require.NoError(t, err)
	publication, err := s.PublishPhotoDescription(ctx, claim, photoDescriptionResult("A harbor."), at)
	require.NoError(t, err)
	changes, _, err := s.VaultChanges(ctx, before, 500)
	require.NoError(t, err)
	require.Len(t, changes, 1)
	require.Equal(t, "processed", changes[0].Kind)
	require.Equal(t, node.ID, changes[0].NodeID)
	require.Equal(t, 1, publication.PublishedWaiterCount)
	require.Equal(t, "A harbor.", photoSuggestionValues(t, s, asset.ID)[0].Value.Caption)
	checkRetentionMetadata(t, s)

	joined, waiter := mustEnqueueRendition(t, s, request)
	require.Equal(t, processingstore.RenditionJobCompleted, joined.State, "a settled version needs no second provider call")
	require.Equal(t, "published", waiter.State)

	_, err = s.PublishPhotoDescription(ctx, claim, nil, at)
	require.ErrorIs(t, err, photostore.ErrInvalidPhotoDescriptionResult)

	for _, caption := range []string{"", "Owned"} {
		// Empty and fully owned answers settle the version without announcing text.
		empty := albumAsset(t, s, "empty-"+caption+".jpg")
		emptyNode := mustNode(t, s, empty.Files[0].NodeID)
		emptyRequest := photoDescriptionJobRequest(t, s, emptyNode.CurrentVersionID, producerB, false)
		grantRenditionJobConsent(t, s, emptyRequest)
		_, _, claim = startPhotoDescription(t, s, emptyRequest, at)
		if caption == "Owned" {
			mustEditBatch(t, s, photostore.PhotoAuthoredBatch{Targets: preparedPhotoTargets(ctx, t, s, photostore.PhotoSetSelection{AssetIDs: []string{empty.ID}}), Patch: vaultrecord.PhotoAuthoredPatch{Caption: new(caption)}})
		}
		_, before, err = s.VaultChanges(ctx, "", 500)
		require.NoError(t, err)
		_, err = s.PublishPhotoDescription(ctx, claim, photoDescriptionResult(caption), at)
		require.NoError(t, err)
		require.Empty(t, photoSuggestionValues(t, s, empty.ID))
		changes, _, err = s.VaultChanges(ctx, before, 500)
		require.NoError(t, err)
		require.Empty(t, changes)
		settled, err := s.PhotoDescriptionSettled(ctx, emptyNode.CurrentVersionID, producerB, false)
		require.NoError(t, err)
		require.True(t, settled, "empty and fully owned answers settle the version")
	}
}

func TestPhotoDescriptionJobIsNeitherDocumentProcessingNorRebuildingCoverage(t *testing.T) {
	t.Parallel()
	checkPhotoDescriptionJobIsNeitherDocumentProcessingNorRebuildingCoverage(t, newTestStore(t))
}

func checkPhotoDescriptionJobIsNeitherDocumentProcessingNorRebuildingCoverage(t *testing.T, s *Store) {
	t.Helper()
	ctx := t.Context()
	asset := albumAsset(t, s, "described.jpg")
	node := mustNode(t, s, asset.Files[0].NodeID)
	request := photoDescriptionJobRequest(t, s, node.CurrentVersionID, producerB, false)
	grantRenditionJobConsent(t, s, request)
	mustEnqueueRendition(t, s, request)

	page, err := s.ListDocuments(ctx, querystore.DocumentCatalogQuery{}, nil, querystore.DocumentCatalogTraversalNext)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.Empty(t, page.Items[0].LatestProcessingState, "a photo description attaches no rendition, so it is no processing state")

	snapshot, err := s.ProcessingCoverage(ctx, processingstore.ProcessingCoverageScope{
		ContentVersionIDs: []string{node.CurrentVersionID}, ProcessingProfileFingerprint: request.Profile.Fingerprint,
	})
	require.NoError(t, err)
	require.Zero(t, snapshot.Renditions.Rebuilding, "a queued description is not a rendition being rebuilt")
}

func checkPhotoDescriptionTargetsReadsOnePageInOrder(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	var versions []string
	for _, name := range []string{"first.jpg", "second.jpg", "third.jpg"} {
		asset := albumAsset(t, s, name)
		node := mustNode(t, s, asset.Files[0].NodeID)
		// Building the request publishes the ready grid preview that makes the photo a target.
		photoDescriptionJobRequest(t, s, node.CurrentVersionID, producerB, false)
		versions = append(versions, node.CurrentVersionID)
	}
	slices.Sort(versions)
	ids := func(page []corestore.ContentVersion) []string {
		out := make([]string, len(page))
		for i, version := range page {
			out[i] = version.ID
		}
		return out
	}

	first, err := s.PhotoDescriptionTargets(ctx, producerB, producerB, "", 2, false, false)
	require.NoError(t, err)
	require.Equal(t, versions[:2], ids(first), "a small page holds the first targets in version order")
	rest, err := s.PhotoDescriptionTargets(ctx, producerB, producerB, versions[1], 2, false, false)
	require.NoError(t, err)
	require.Equal(t, versions[2:], ids(rest), "the cursor resumes after the last version read")
}

func checkPhotoDescriptionTargetsRespectActiveTaskScope(t *testing.T, postgres bool) {
	t.Helper()
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	asset := albumAsset(t, s, "overlap.jpg")
	publishPhotoDescription(t, s, asset, producerB, true, document.PhotoDescription{Caption: "From B.", Tags: []string{"coast"}})
	restored := restoredFromExport(t, s)
	if postgres {
		restored, _ = copyRetentionStore(t, restored)
	}
	node := mustNode(t, restored, asset.Files[0].NodeID)

	// Profile A takes the restored photo, and its provider call is still running.
	requestA := photoDescriptionJobRequest(t, restored, node.CurrentVersionID, producerA, false)
	grantRenditionJobConsent(t, restored, requestA)
	at := time.Now().UTC().Add(time.Minute)
	startPhotoDescription(t, restored, requestA, at)

	requestB := photoDescriptionJobRequest(t, restored, node.CurrentVersionID, producerB, false)
	targets, err := restored.PhotoDescriptionTargets(ctx, requestB.Profile.Fingerprint, producerB, "", 10, true, false)
	require.NoError(t, err)
	require.Empty(t, targets, "another profile does not describe a photo whose description is already running")
	targets, err = restored.PhotoDescriptionTargets(ctx, requestA.Profile.Fingerprint, producerA, "", 10, false, false)
	require.NoError(t, err)
	require.Empty(t, targets, "the running profile does not list it again either")
	targets, err = restored.PhotoDescriptionTargets(ctx, "face-profile", "face-detector", "", 10, false, true)
	require.NoError(t, err)
	require.Len(t, targets, 1, "description work leaves face detection eligible")
}

func checkPhotoDescriptionExpiredGrantOverlappedByRenewalPublishesNothing(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	asset := albumAsset(t, s, "renewed.jpg")
	node := mustNode(t, s, asset.Files[0].NodeID)
	request := photoDescriptionJobRequest(t, s, node.CurrentVersionID, producerB, false)
	expiresAt := time.Now().UTC().Add(time.Minute)
	_, err := s.GrantConsent(ctx, grantRequestForAuthorization(request.Authorization, &expiresAt))
	require.NoError(t, err)
	job, waiter, claim := startPhotoDescription(t, s, request, time.Now().UTC().Add(10*time.Second))

	grantRenditionJobConsent(t, s, request)
	joined, renewed := mustEnqueueRendition(t, s, request)
	require.Equal(t, job.ID, joined.ID)
	require.NotEqual(t, waiter.ID, renewed.ID)

	_, err = s.PublishPhotoDescription(ctx, claim, photoDescriptionResult("Late caption."), expiresAt.Add(time.Second))
	require.ErrorIs(t, err, processingstore.ErrProcessingConsentExpired)
	require.Empty(t, photoSuggestionValues(t, s, asset.ID))
	require.NoError(t, s.MarkRenditionJobFailed(ctx, claim, processingstore.RenditionFailureConsent, expiresAt.Add(time.Second)))
	requeued, _ := mustEnqueueRendition(t, s, request)
	require.Equal(t, processingstore.RenditionJobQueued, requeued.State, "the discarded answer is asked for again")
}

func TestPhotoDescriptionAnswerForPhotoHiddenAtPublishIsRefused(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	asset := albumAsset(t, s, "hide.jpg")
	node := mustNode(t, s, asset.Files[0].NodeID)
	request := photoDescriptionJobRequest(t, s, node.CurrentVersionID, producerB, false)
	grantRenditionJobConsent(t, s, request)
	at := time.Now().UTC().Add(time.Minute)
	_, _, claim := startPhotoDescription(t, s, request, at)
	require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
	unlocked := unlockedContext(ctx, t, s, "synthetic-passcode")
	_, err := s.SetPhotoAssetHidden(unlocked, asset.ID, asset.Revision, true)
	require.NoError(t, err)

	_, err = s.PublishPhotoDescription(ctx, claim, photoDescriptionResult("Hidden."), at)
	require.ErrorIs(t, err, processingstore.ErrRenditionJobStaleAuthority)
	prepared, err := s.PreparePhotoAuthored(unlocked, photostore.PhotoSetSelection{AssetIDs: []string{asset.ID}, Hidden: true})
	require.NoError(t, err)
	require.Empty(t, prepared.Suggestions)
}

func checkPhotoDescriptionWaitersKeepTheirOwnDismissalRule(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	for _, joined := range []bool{false, true} {
		t.Run(fmt.Sprintf("explicit_waiter_%t", joined), func(t *testing.T) {
			t.Parallel()
			s := newStore(t)
			ctx := t.Context()
			asset := albumAsset(t, s, "shared.jpg")
			node := mustNode(t, s, asset.Files[0].NodeID)
			automatic := photoDescriptionJobRequest(t, s, node.CurrentVersionID, producerB, false)
			grantRenditionJobConsent(t, s, automatic)
			at := time.Now().UTC().Add(time.Minute)
			job, _, claim := startPhotoDescription(t, s, automatic, at)
			// Another profile answers and is dismissed while this job runs.
			first := putPhotoSuggestion(t, s, asset, document.PhotoDescription{Caption: "From A."})
			mustRespond(t, s, first.ID, dismissalOf(ctx, t, s, first))
			if joined {
				explicit := photoDescriptionJobRequest(t, s, node.CurrentVersionID, producerB, true)
				sharedJob, _, err := s.EnqueueRenditionJob(ctx, explicit)
				require.NoError(t, err)
				require.Equal(t, job.ID, sharedJob.ID, "an explicit request joins the automatic job")
			}

			_, err := s.PublishPhotoDescription(ctx, claim, photoDescriptionResult("From B."), at)
			require.NoError(t, err)
			published := photoSuggestionValues(t, s, asset.ID)
			if joined {
				require.Len(t, published, 1, "the explicit waiter replaces the dismissal")
				require.Equal(t, "From B.", published[0].Value.Caption)
			} else {
				require.Empty(t, published, "an automatic waiter leaves the dismissal alone")
			}
		})
	}
	t.Run("enqueue", func(t *testing.T) {
		t.Parallel()
		s := newStore(t)
		ctx := t.Context()
		asset := albumAsset(t, s, "explicit.jpg")
		proposal := putPhotoSuggestion(t, s, asset, document.PhotoDescription{Caption: "From A."})
		explicit := photoDescriptionJobRequest(t, s, proposal.ContentVersionID, producerB, true)
		grantRenditionJobConsent(t, s, explicit)
		at := time.Now().UTC().Add(time.Minute)

		mustRespond(t, s, proposal.ID, dismissalOf(ctx, t, s, proposal))
		automatic := photoDescriptionJobRequest(t, s, proposal.ContentVersionID, producerB, false)
		grantRenditionJobConsent(t, s, automatic)
		_, waiter, err := s.EnqueueRenditionJob(ctx, automatic)
		require.NoError(t, err)
		require.Equal(t, "published", waiter.State, "automatic work leaves a dismissal alone")

		_, waiter, _ = startPhotoDescription(t, s, explicit, at)
		require.Equal(t, "waiting", waiter.State, "an explicit start by another profile asks again")
	})
	t.Run("explicit then automatic", func(t *testing.T) {
		t.Parallel()
		s := newStore(t)
		ctx := t.Context()
		asset := albumAsset(t, s, "joined.jpg")
		node := mustNode(t, s, asset.Files[0].NodeID)
		first := putPhotoSuggestion(t, s, asset, document.PhotoDescription{Caption: "From A."})
		mustRespond(t, s, first.ID, dismissalOf(ctx, t, s, first))

		explicit := photoDescriptionJobRequest(t, s, node.CurrentVersionID, producerB, true)
		grantRenditionJobConsent(t, s, explicit)
		job, waiter, err := s.EnqueueRenditionJob(ctx, explicit)
		require.NoError(t, err)
		// A delayed backfill admission arrives for the same photo and profile.
		automatic := photoDescriptionJobRequest(t, s, node.CurrentVersionID, producerB, false)
		joined, _, err := s.EnqueueRenditionJob(ctx, automatic)
		require.NoError(t, err)
		require.Equal(t, job.ID, joined.ID)

		at := time.Now().UTC().Add(time.Minute)
		claim, err := s.ClaimRenditionJob(ctx, job.ID, "description-worker", at, time.Hour, nil)
		require.NoError(t, err, "the explicit request is still waiting for its description")
		_, err = s.BeginRenditionProvider(ctx, claim, waiter.ID, at, renditionJobTestSnapshot(explicit))
		require.NoError(t, err)
		_, err = s.PublishPhotoDescription(ctx, claim, photoDescriptionResult("From B."), at)
		require.NoError(t, err)
		published := photoSuggestionValues(t, s, asset.ID)
		require.Len(t, published, 1, "the explicit request replaces the dismissal")
		require.Equal(t, "From B.", published[0].Value.Caption)
	})
}

func checkPhotoDescriptionLeaseExpiryRetriesInsteadOfQuarantining(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	asset := albumAsset(t, s, "lease.jpg")
	node := mustNode(t, s, asset.Files[0].NodeID)
	request := photoDescriptionJobRequest(t, s, node.CurrentVersionID, producerB, false)
	grantRenditionJobConsent(t, s, request)
	at := time.Now().UTC().Add(time.Minute)
	job, _, _ := startPhotoDescription(t, s, request, at)
	// The daemon stops mid call and the lease runs out. A description has no side effects, so the next claim just runs it again.
	_, err := s.ClaimRenditionJob(ctx, job.ID, "restarted-worker", at.Add(2*time.Hour), time.Hour, nil)
	require.NoError(t, err)
	retried, err := s.RenditionJobByID(ctx, job.ID)
	require.NoError(t, err)
	require.Equal(t, processingstore.RenditionJobRunning, retried.State)
	require.Equal(t, processingstore.RenditionPhaseQueued, retried.Phase, "the next worker restarts the provider call")
	require.Equal(t, 1, retried.ProviderAttempts, "reclaiming preserves the first attempt until the provider starts again")
}

func TestDerivativePurgeLeavesPhotoSuggestionsButVersionPurgeRemovesThem(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	asset := albumAsset(t, s, "purge.jpg")
	proposal := putPhotoSuggestion(t, s, asset, document.PhotoDescription{Caption: "A harbor."})
	_, err := s.PurgeDerivatives(ctx, processingstore.PurgeRequest{All: true})
	require.NoError(t, err)
	require.Len(t, photoSuggestionValues(t, s, asset.ID), 1, "dismissal is how a description is removed")

	mustRespond(t, s, proposal.ID, dismissalOf(ctx, t, s, proposal))
	asset = mustAsset(t, s, asset.ID)
	mustTrashAsset(t, s, asset.ID, asset.Revision)
	_, err = s.TrashEmpty(ctx, 0, true)
	require.NoError(t, err)
	require.NoError(t, s.ValidateMetadata(ctx))
	var exported bytes.Buffer
	require.NoError(t, s.ExportMetadata(ctx, &exported))
	require.NotContains(t, exported.String(), proposal.ID, "purging the photo removes its decision record")
}

func checkPhotoRotationResponses(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	for _, response := range []string{"accepted", "dismissed"} {
		t.Run(response, func(t *testing.T) {
			s := newStore(t)
			asset := albumAsset(t, s, "sideways.jpg")
			publishPhotoDescription(t, s, asset, producerA, false, document.PhotoDescription{Caption: "A harbor.", Rotation: new(90)})
			proposals := photoSuggestionValues(t, s, asset.ID)
			require.Len(t, proposals, 2)
			rotation := proposals[1]
			require.Equal(t, new(90), rotation.Rotation)
			prepared := mustPrepareAuthored(t, s, photostore.PhotoSetSelection{AssetIDs: []string{asset.ID}})
			require.Zero(t, prepared.Targets[0].Values.Rotation, "a suggestion leaves the preview unchanged")
			// Fresh evidence changes the live answer without changing authored revisions.
			publishPhotoDescription(t, s, asset, producerA, false, document.PhotoDescription{Rotation: new(270)})
			got := mustRespond(t, s, rotation.ID, photostore.PhotoSuggestionResponse{AssetID: rotation.AssetID, AssetRevision: rotation.AssetRevision, SourceRevision: rotation.SourceRevision, NodeRevision: rotation.NodeRevision, Response: response, Rotation: rotation.Rotation})
			require.NotNil(t, got.AuthoredReceipt)
			prepared = mustPrepareAuthored(t, s, photostore.PhotoSetSelection{AssetIDs: []string{asset.ID}})
			want := 0
			if response == "accepted" {
				want = 90
			}
			require.Equal(t, want, prepared.Targets[0].Values.Rotation)
			require.NotZero(t, prepared.Targets[0].Values.Confirmed&vaultrecord.PhotoConfirmedRotation)
			require.Len(t, prepared.Suggestions, 1)
			require.Equal(t, "A harbor.", prepared.Suggestions[0].Value.Caption)
			mustUndoAuthored(t, s, got.AuthoredReceipt.ReceiptID)
			prepared = mustPrepareAuthored(t, s, photostore.PhotoSetSelection{AssetIDs: []string{asset.ID}})
			require.Zero(t, prepared.Targets[0].Values.Confirmed&vaultrecord.PhotoConfirmedRotation, "undo clears the confirmed bit")
		})
	}
}

func TestPhotoRotationCurrentFaces(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	asset := albumAsset(t, s, "group.jpg")
	node := mustNode(t, s, fileByID(asset.Files, *asset.DisplayFileID).NodeID)
	require.NoError(t, s.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
		return s.PublishFaceDetectionTx(t.Context(), tx, node.CurrentVersionID, producerA, document.FaceDetection{Faces: []document.FaceObservation{
			{Box: document.FaceBox{X: .1, Y: .1, Width: .2, Height: .2}, Roll: new(1.5707963267948966)},
			{Box: document.FaceBox{X: .6, Y: .6, Width: .2, Height: .2}},
			{Box: document.FaceBox{X: .8, Y: .1, Width: .1, Height: .1}, Roll: new(3.141592653589793)},
		}}, time.Now())
	}))
	publishPhotoDescription(t, s, asset, producerA, false, document.PhotoDescription{Rotation: new(90)})
	require.Empty(t, photoSuggestionValues(t, s, asset.ID))
	detected, _, err := s.PhotoQualityFaces(t.Context(), node.CurrentVersionID)
	require.NoError(t, err)
	for _, face := range detected {
		if face.Box.X == .8 {
			decideFaceForTest(t, s, node, face.FaceID, "", "dismiss")
		}
	}
	proposals := photoSuggestionValues(t, s, asset.ID)
	require.Len(t, proposals, 1)
	require.Equal(t, new(270), proposals[0].Rotation)
	require.Equal(t, "faces", proposals[0].RotationSource, "active faces take precedence over the provider answer")
	faces, _, err := s.PhotoQualityFaces(t.Context(), node.CurrentVersionID)
	require.NoError(t, err)
	for _, face := range faces {
		if face.Roll != nil {
			decideFaceForTest(t, s, node, face.FaceID, "", "dismiss")
		}
	}
	require.Empty(t, photoSuggestionValues(t, s, asset.ID), "the remaining unmeasured face blocks provider fallback")
	faces, _, err = s.PhotoQualityFaces(t.Context(), node.CurrentVersionID)
	require.NoError(t, err)
	require.Len(t, faces, 1)
	decideFaceForTest(t, s, node, faces[0].FaceID, "", "dismiss")
	proposals = photoSuggestionValues(t, s, asset.ID)
	require.Len(t, proposals, 1)
	require.Equal(t, new(90), proposals[0].Rotation)
	require.Equal(t, "description", proposals[0].RotationSource, "dismissing the last face immediately reveals the retained fallback")
}

func checkPhotoRotationResetsOnRepublish(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	for _, tc := range []struct {
		name   string
		answer *int
	}{{"missing", nil}, {"upright", new(0)}} {
		t.Run(tc.name, func(t *testing.T) {
			s := newStore(t)
			asset := albumAsset(t, s, "harbor.jpg")
			publishPhotoDescription(t, s, asset, producerA, false, document.PhotoDescription{Rotation: new(90)})
			// Only the older dismissed answer holds rotation; publication overwrites the newest row.
			mustExec(t, s.DB, `UPDATE photo_suggestions SET rotation=NULL WHERE producer_fingerprint=$1`, producerA)
			result, err := s.DB.ExecContext(t.Context(), `INSERT INTO photo_suggestions(suggestion_id,content_version_id,producer_fingerprint,rotation,dismissed,created_at) SELECT '00000000-0000-4000-8000-000000000001',content_version_id,$1,90,1,'2000-01-01T00:00:00Z' FROM photo_suggestions WHERE producer_fingerprint=$2`, producerB, producerA)
			require.NoError(t, err)
			inserted, err := result.RowsAffected()
			require.NoError(t, err)
			require.EqualValues(t, 1, inserted)
			publishPhotoDescription(t, s, asset, producerB, false, document.PhotoDescription{Rotation: tc.answer})
			require.Empty(t, photoSuggestionValues(t, s, asset.ID))
		})
	}
}

func TestPhotoRotationRestoreKeepsAcceptedTextSettled(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		producer string
		explicit bool
		rotation *int
	}{{"automatic publish", producerA, false, new(270)}, {"explicit publish by B", producerB, true, new(270)}, {"uncertain explicit publish by B", producerB, true, nil}} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			asset := albumAsset(t, s, "landscape.jpg")
			publishPhotoDescription(t, s, asset, producerA, false, document.PhotoDescription{Caption: "A landscape.", Tags: []string{"landscape", "trees"}, Rotation: new(90)})
			proposals := photoSuggestionValues(t, s, asset.ID)
			require.Len(t, proposals, 2)
			acceptPhotoSuggestion(t, s, proposals[0], true, "landscape", "trees")
			pending := photoSuggestionValues(t, s, asset.ID)
			require.Len(t, pending, 1)
			require.Equal(t, new(90), pending[0].Rotation)

			restored := restoredFromExport(t, s)
			require.Empty(t, photoSuggestionValues(t, restored, asset.ID))
			publishPhotoDescription(t, restored, asset, tc.producer, tc.explicit, document.PhotoDescription{Caption: "A forest.", Tags: []string{"forest"}, VisibleText: "NEW TEXT", Rotation: tc.rotation})
			suggestions := photoSuggestionValues(t, restored, asset.ID)
			if tc.rotation == nil {
				require.Empty(t, suggestions, "uncertainty keeps accepted text settled")
				return
			}
			require.Len(t, suggestions, 1, "refreshing rotation keeps accepted text settled")
			require.Equal(t, tc.rotation, suggestions[0].Rotation)
			require.Empty(t, suggestions[0].Value.Caption)
			require.Empty(t, suggestions[0].Value.Tags)
			require.Empty(t, suggestions[0].Value.VisibleText)
		})
	}
}

func TestPhotoRotationBackup(t *testing.T) {
	t.Parallel()
	dismissCaption := func(t *testing.T, s *Store, proposal photostore.PhotoSuggestion) {
		t.Helper()
		mustRespond(t, s, proposal.ID, dismissalOf(t.Context(), t, s, proposal))
	}
	replaceDismissal := func(t *testing.T, s *Store, asset photostore.PhotoAsset, version string) {
		t.Helper()
		settled, err := s.PhotoDescriptionSettled(t.Context(), version, producerB, true)
		require.NoError(t, err)
		require.False(t, settled, "an explicit request may replace another provider's dismissed text")
		publishPhotoDescription(t, s, asset, producerB, true, document.PhotoDescription{Caption: "Replacement.", Rotation: new(180)})
		suggestions := photoSuggestionValues(t, s, asset.ID)
		require.Len(t, suggestions, 2)
		require.Equal(t, "Replacement.", suggestions[0].Value.Caption)
		require.Equal(t, new(180), suggestions[1].Rotation)
		settled, err = s.PhotoDescriptionSettled(t.Context(), version, producerB, false)
		require.NoError(t, err)
		require.True(t, settled, "the replacement settles automatic work")
	}
	for _, tc := range []struct {
		name         string
		decide       func(*testing.T, *Store, photostore.PhotoSuggestion)
		awaiting     string
		afterRestore func(*testing.T, *Store, photostore.PhotoAsset, string)
	}{
		{
			name: "rotation confirmed",
			decide: func(t *testing.T, s *Store, proposal photostore.PhotoSuggestion) {
				t.Helper()
				acceptPhotoSuggestion(t, s, proposal, true)
				rotation := photoSuggestionValues(t, s, proposal.AssetID)[0]
				mustRespond(t, s, rotation.ID, photostore.PhotoSuggestionResponse{AssetID: rotation.AssetID, AssetRevision: rotation.AssetRevision, SourceRevision: rotation.SourceRevision, NodeRevision: rotation.NodeRevision, Response: "dismissed", Rotation: rotation.Rotation})
			},
			awaiting: `"awaiting":false`,
		},
		{
			name: "automatic first", decide: dismissCaption, awaiting: `"awaiting":true`,
			afterRestore: func(t *testing.T, s *Store, asset photostore.PhotoAsset, version string) {
				t.Helper()
				publishPhotoDescription(t, s, asset, producerB, false, document.PhotoDescription{Caption: "A field.", Rotation: new(270)})
				settled, err := s.PhotoDescriptionSettled(t.Context(), version, producerB, false)
				require.NoError(t, err)
				require.True(t, settled, "automatic work stops after the rotation refresh")
				replaceDismissal(t, s, asset, version)
			},
		},
		{name: "explicit first", decide: dismissCaption, awaiting: `"awaiting":true`, afterRestore: replaceDismissal},
		{
			name: "face confirmation", decide: dismissCaption, awaiting: `"awaiting":true`,
			afterRestore: func(t *testing.T, s *Store, asset photostore.PhotoAsset, version string) {
				t.Helper()
				ctx := t.Context()
				require.NoError(t, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
					return s.PublishFaceDetectionTx(ctx, tx, version, producerA, document.FaceDetection{Faces: []document.FaceObservation{
						{Box: document.FaceBox{X: .1, Y: .1, Width: .2, Height: .2}, Roll: new(1.5707963267948966)},
					}}, time.Now())
				}))
				settled, err := s.PhotoDescriptionSettled(ctx, version, producerB, false)
				require.NoError(t, err)
				require.False(t, settled, "the restored rotation is still pending")
				rotation := photoSuggestionValues(t, s, asset.ID)[0]
				require.Equal(t, "faces", rotation.RotationSource)
				mustRespond(t, s, rotation.ID, photostore.PhotoSuggestionResponse{AssetID: rotation.AssetID, AssetRevision: rotation.AssetRevision, SourceRevision: rotation.SourceRevision, NodeRevision: rotation.NodeRevision, Response: "accepted", Rotation: rotation.Rotation})
				settled, err = s.PhotoDescriptionSettled(ctx, version, producerB, false)
				require.NoError(t, err)
				require.True(t, settled, "dismissed text and a confirmed rotation leave nothing to ask for")
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			asset := albumAsset(t, s, "landscape.jpg")
			publishPhotoDescription(t, s, asset, producerA, false, document.PhotoDescription{Caption: "A landscape.", Rotation: new(90)})
			proposals := photoSuggestionValues(t, s, asset.ID)
			require.Len(t, proposals, 2)
			tc.decide(t, s, proposals[0])
			var metadata bytes.Buffer
			require.NoError(t, s.ExportMetadata(t.Context(), &metadata))
			matched := 0
			for line := range strings.SplitSeq(metadata.String(), "\n") {
				if strings.Contains(line, `"type":"photo_suggestion"`) {
					matched++
					require.Contains(t, line, tc.awaiting)
				}
			}
			require.Equal(t, 1, matched, "the export must include the suggestion whose awaiting state was checked")
			restored := newTestStore(t)
			require.NoError(t, restored.ImportMetadata(t.Context(), bytes.NewReader(metadata.Bytes())))
			if tc.afterRestore != nil {
				tc.afterRestore(t, restored, asset, proposals[0].ContentVersionID)
			}
		})
	}
}

func checkPhotoRotationResponseRequiresCurrentProposal(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	asset := albumAsset(t, s, "sideways.jpg")
	node := mustNode(t, s, asset.Files[0].NodeID)
	prepared := mustPrepareAuthored(t, s, photostore.PhotoSetSelection{AssetIDs: []string{asset.ID}})
	target := prepared.Targets[0]
	_, err := s.RespondPhotoSuggestion(t.Context(), node.CurrentVersionID, photostore.PhotoSuggestionResponse{AssetID: asset.ID, AssetRevision: target.AssetRevision, SourceRevision: target.Revision, NodeRevision: target.NodeRevision, Response: "accepted", Rotation: new(90)})
	require.ErrorIs(t, err, photostore.ErrPhotoSuggestionConflict)
	got := mustPrepareAuthored(t, s, photostore.PhotoSetSelection{AssetIDs: []string{asset.ID}})
	require.Zero(t, got.Targets[0].Values.Confirmed&vaultrecord.PhotoConfirmedRotation)
}

func checkPhotoDescriptionExplicitRefreshKeepsTextDecisions(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	for _, decision := range []string{"pending", "accepted"} {
		t.Run(decision, func(t *testing.T) {
			s := newStore(t)
			ctx := t.Context()
			asset := albumAsset(t, s, "harbor.jpg")
			proposal := putPhotoSuggestion(t, s, asset, document.PhotoDescription{Caption: "A harbor.", Tags: []string{"coast"}})
			if decision == "accepted" {
				acceptPhotoSuggestion(t, s, proposal, true, "coast")
			}
			request := photoDescriptionJobRequest(t, s, proposal.ContentVersionID, producerB, true)
			grantRenditionJobConsent(t, s, request)
			at := time.Now().UTC().Add(time.Minute)
			_, _, claim := startPhotoDescription(t, s, request, at)
			result := &document.RenditionResult{Artifacts: []document.RenditionArtifact{{Role: document.EvidenceArtifactStructured, Payload: []byte(`{"caption":"Replacement.","tags":["new"],"visible_text":"NEW","rotation":90}`)}}}
			_, err := s.PublishPhotoDescription(ctx, claim, result, at)
			require.NoError(t, err)
			prepared := mustPrepareAuthored(t, s, photostore.PhotoSetSelection{AssetIDs: []string{asset.ID}})
			require.Equal(t, new(90), prepared.Suggestions[len(prepared.Suggestions)-1].Rotation)
			switch decision {
			case "pending":
				require.Equal(t, "A harbor.", prepared.Suggestions[0].Value.Caption)
				require.Equal(t, []string{"coast"}, prepared.Suggestions[0].Value.Tags)
			case "accepted":
				require.Len(t, prepared.Suggestions, 1, "accepted text stays settled during rotation refresh")
			}
		})
	}
}
