package storetest

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
)

func MustPhotoFace(tb testing.TB, s *store.Store, versionID, faceID string, box document.FaceBox, personID string) processingstore.PhotoFace {
	tb.Helper()
	face, _, err := s.CreatePhotoFace(tb.Context(), versionID, faceID, box, personID)
	require.NoError(tb, err)
	return face
}

// PhotoFacePersonNames is PhotoFacePeople without the earlier people.
func PhotoFacePersonNames(ctx context.Context, s *store.Store, versionID string) ([]processingstore.PhotoFace, []photostore.PersonDocumentAssertion, []photostore.PhotoFacePerson, error) {
	faces, assertions, people, _, err := s.PhotoFacePeople(ctx, versionID)
	return faces, assertions, people, err
}

// MustFacesOf returns a version's faces and person assertions.
func MustFacesOf(tb testing.TB, s *store.Store, versionID string) ([]processingstore.PhotoFace, []photostore.PersonDocumentAssertion) {
	tb.Helper()
	faces, assertions, _, err := PhotoFacePersonNames(tb.Context(), s, versionID)
	require.NoError(tb, err)
	return faces, assertions
}

func MustDecideFace(tb testing.TB, s *store.Store, versionID string, request photostore.PhotoFaceDecisionRequest) photostore.PhotoFaceDecisionReceipt {
	tb.Helper()
	receipt, err := s.DecidePhotoFace(tb.Context(), versionID, request)
	require.NoError(tb, err)
	return receipt
}

func MustUndoFace(tb testing.TB, s *store.Store, receiptID string) photostore.PhotoFaceDecisionReceipt {
	tb.Helper()
	receipt, err := s.UndoPhotoFaceDecision(tb.Context(), receiptID)
	require.NoError(tb, err)
	return receipt
}

func MustPersonByID(tb testing.TB, s *store.Store, id string) photostore.Person {
	tb.Helper()
	person, _, err := s.PersonByID(tb.Context(), id)
	require.NoError(tb, err)
	return person
}

func MustPersonDetail(tb testing.TB, s *store.Store, personID string, page photostore.PersonAssertionPage) peoplestore.PersonDetail {
	tb.Helper()
	detail, err := s.PersonDetailPage(tb.Context(), personID, page)
	require.NoError(tb, err)
	return detail
}

func MustAddIdentity(tb testing.TB, s *store.Store, personID string, revision int64, identity peoplestore.PersonIdentity) peoplestore.PersonIdentity {
	tb.Helper()
	added, err := s.AddPersonIdentity(tb.Context(), personID, revision, identity)
	require.NoError(tb, err)
	return added
}

func MustSplitPerson(tb testing.TB, s *store.Store, request peoplestore.PersonSplitRequest) peoplestore.PersonSplitReceipt {
	tb.Helper()
	receipt, err := s.SplitPerson(tb.Context(), request)
	require.NoError(tb, err)
	return receipt
}

func MustMarkPerson(tb testing.TB, s *store.Store, versionID, personID, personName string) photostore.PersonDocumentAssertion {
	tb.Helper()
	assertion, err := s.MarkPersonInPhoto(tb.Context(), versionID, personID, personName)
	require.NoError(tb, err)
	return assertion
}

func MustAssertPerson(tb testing.TB, s *store.Store, assertion photostore.PersonDocumentAssertion) photostore.PersonDocumentAssertion {
	tb.Helper()
	stored, err := s.AssertDocumentPerson(tb.Context(), assertion)
	require.NoError(tb, err)
	return stored
}

func MustAssertions(tb testing.TB, s *store.Store, versionID string) []photostore.PersonDocumentAssertion {
	tb.Helper()
	assertions, err := s.DocumentPersonAssertions(tb.Context(), versionID)
	require.NoError(tb, err)
	return assertions
}

// MustDecideCandidate decides a candidate that needs no rendition text.
func MustDecideCandidate(tb testing.TB, s *store.Store, decision peoplestore.CandidateDecision) photostore.PersonMatchCandidate {
	tb.Helper()
	candidate, err := s.DecidePersonCandidate(tb.Context(), nil, decision)
	require.NoError(tb, err)
	return candidate
}

func MustPeopleInputs(tb testing.TB, s *store.Store, versionID string) peoplestore.DocumentPeopleInputs {
	tb.Helper()
	inputs, err := s.PrepareDocumentPeopleInputs(tb.Context(), versionID)
	require.NoError(tb, err)
	return inputs
}

func MustPublishPeople(tb testing.TB, s *store.Store, publication peoplestore.DocumentPeoplePublication) peoplestore.DocumentPeopleHead {
	tb.Helper()
	head, err := s.PublishDocumentPeople(tb.Context(), publication)
	require.NoError(tb, err)
	return head
}

func MustPromote(tb testing.TB, s *store.Store, nodeID int64, expectedRevision *int64, role, kind string) photostore.PhotoAsset {
	tb.Helper()
	asset, err := s.PromotePhotoNode(tb.Context(), nodeID, expectedRevision, role, kind)
	require.NoError(tb, err)
	return asset
}

func MustAttach(tb testing.TB, s *store.Store, assetID string, revision, nodeID int64, role string, sidecar *string) photostore.PhotoAsset {
	tb.Helper()
	asset, err := s.AttachPhotoFile(tb.Context(), assetID, revision, nodeID, role, sidecar)
	require.NoError(tb, err)
	return asset
}

func MustDetach(tb testing.TB, s *store.Store, assetID string, revision int64, fileID string, options photostore.PhotoDetachOptions) photostore.PhotoAsset {
	tb.Helper()
	asset, err := s.DetachPhotoFile(tb.Context(), assetID, revision, fileID, options)
	require.NoError(tb, err)
	return asset
}

func MustSetDisplay(tb testing.TB, s *store.Store, assetID string, revision int64, override *string) photostore.PhotoAsset {
	tb.Helper()
	asset, err := s.SetPhotoDisplay(tb.Context(), assetID, revision, override)
	require.NoError(tb, err)
	return asset
}

func MustPrepareAuthored(tb testing.TB, s *store.Store, selection photostore.PhotoSetSelection) photostore.PhotoAuthoredPreparation {
	tb.Helper()
	preparation, err := s.PreparePhotoAuthored(tb.Context(), selection)
	require.NoError(tb, err)
	return preparation
}

func MustEditBatch(tb testing.TB, s *store.Store, request photostore.PhotoAuthoredBatch) photostore.PhotoAuthoredReceipt {
	tb.Helper()
	receipt, err := s.EditPhotoAuthoredBatch(tb.Context(), request)
	require.NoError(tb, err)
	return receipt
}

func MustRespond(tb testing.TB, s *store.Store, id string, request photostore.PhotoSuggestionResponse) photostore.PhotoSuggestion {
	tb.Helper()
	suggestion, err := s.RespondPhotoSuggestion(tb.Context(), id, request)
	require.NoError(tb, err)
	return suggestion
}

// UnlockedContext unlocks Hidden photos and returns ctx carrying the token.
func UnlockedContext(ctx context.Context, tb testing.TB, s *store.Store, passcode string) context.Context {
	tb.Helper()
	token, _, err := s.UnlockPhotoHidden(ctx, passcode)
	require.NoError(tb, err)
	return photostore.WithPhotoHiddenToken(ctx, token)
}

func MustPublishMetadata(tb testing.TB, s *store.Store, sourceSHA256, extractorFingerprint string, canonical []byte) photostore.SourceMetadataGeneration {
	tb.Helper()
	generation, err := s.PublishSourceMetadata(tb.Context(), sourceSHA256, extractorFingerprint, canonical)
	require.NoError(tb, err)
	return generation
}

// MustPrune prunes for real, not as a preview.
func MustPrune(tb testing.TB, s *store.Store, nodeID, revision int64, selector store.VersionPruneSelector) store.VersionPruneResult {
	tb.Helper()
	result, err := s.PruneContentVersions(tb.Context(), nodeID, revision, selector, true)
	require.NoError(tb, err)
	return result
}

func MustIngestGroup(tb testing.TB, s *store.Store, run photostore.IngestRun, group photostore.PhotoImportGroup) photostore.PhotoImportResult {
	tb.Helper()
	result, err := s.IngestPhotoGroup(tb.Context(), run, group)
	require.NoError(tb, err)
	return result
}

func MustIngestExact(tb testing.TB, s *store.Store, run photostore.IngestRun, parentID int64, name, blobHash string, size int64, mimeType, originalPath, originalMtime string) corestore.Node {
	tb.Helper()
	node, err := s.IngestFileExact(tb.Context(), run, parentID, name, blobHash, size, mimeType, originalPath, originalMtime)
	require.NoError(tb, err)
	return node
}
