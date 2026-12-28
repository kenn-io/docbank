package store

import (
	"bytes"
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/querystore"
)

// Setup steps shared by the photo, face, person, and custodian tests. They
// follow fixtures_test.go: each fails the test when its step fails.

func mustPhotoFace(tb testing.TB, s *Store, versionID, faceID string, box document.FaceBox, personID string) processingstore.PhotoFace {
	tb.Helper()
	face, _, err := s.CreatePhotoFace(tb.Context(), versionID, faceID, box, personID)
	require.NoError(tb, err)
	return face
}

// PhotoFacePersonNames is PhotoFacePeople without the earlier people.
func (s *Store) PhotoFacePersonNames(ctx context.Context, versionID string) ([]processingstore.PhotoFace, []photostore.PersonDocumentAssertion, []photostore.PhotoFacePerson, error) {
	faces, assertions, people, _, err := s.PhotoFacePeople(ctx, versionID)
	return faces, assertions, people, err
}

// mustFacesOf returns a version's faces and person assertions.
func mustFacesOf(tb testing.TB, s *Store, versionID string) ([]processingstore.PhotoFace, []photostore.PersonDocumentAssertion) {
	tb.Helper()
	faces, assertions, _, err := s.PhotoFacePersonNames(tb.Context(), versionID)
	require.NoError(tb, err)
	return faces, assertions
}

func mustDecideFace(tb testing.TB, s *Store, versionID string, request photostore.PhotoFaceDecisionRequest) photostore.PhotoFaceDecisionReceipt {
	tb.Helper()
	receipt, err := s.DecidePhotoFace(tb.Context(), versionID, request)
	require.NoError(tb, err)
	return receipt
}

func mustUndoFace(tb testing.TB, s *Store, receiptID string) photostore.PhotoFaceDecisionReceipt {
	tb.Helper()
	receipt, err := s.UndoPhotoFaceDecision(tb.Context(), receiptID)
	require.NoError(tb, err)
	return receipt
}

func mustPersonByID(tb testing.TB, s *Store, id string) photostore.Person {
	tb.Helper()
	person, _, err := s.PersonByID(tb.Context(), id)
	require.NoError(tb, err)
	return person
}

func mustPersonDetail(tb testing.TB, s *Store, personID string, page photostore.PersonAssertionPage) peoplestore.PersonDetail {
	tb.Helper()
	detail, err := s.PersonDetailPage(tb.Context(), personID, page)
	require.NoError(tb, err)
	return detail
}

func mustAddIdentity(tb testing.TB, s *Store, personID string, revision int64, identity peoplestore.PersonIdentity) peoplestore.PersonIdentity {
	tb.Helper()
	added, err := s.AddPersonIdentity(tb.Context(), personID, revision, identity)
	require.NoError(tb, err)
	return added
}

func mustLinkIdentity(tb testing.TB, s *Store, identity peoplestore.PersonExternalIdentity, revision int64) peoplestore.PersonExternalIdentity {
	tb.Helper()
	linked, err := s.LinkExternalIdentity(tb.Context(), identity, revision)
	require.NoError(tb, err)
	return linked
}

func mustRetirePerson(tb testing.TB, s *Store, id string, revision int64) photostore.Person {
	tb.Helper()
	person, err := s.RetirePerson(tb.Context(), id, revision)
	require.NoError(tb, err)
	return person
}

func mustMergePersons(tb testing.TB, s *Store, survivorID, absorbedID, operationID string, survivorRevision, absorbedRevision int64) peoplestore.PersonMergeReceipt {
	tb.Helper()
	receipt, err := s.MergePersons(tb.Context(), survivorID, absorbedID, operationID, survivorRevision, absorbedRevision)
	require.NoError(tb, err)
	return receipt
}

func mustSplitPerson(tb testing.TB, s *Store, request peoplestore.PersonSplitRequest) peoplestore.PersonSplitReceipt {
	tb.Helper()
	receipt, err := s.SplitPerson(tb.Context(), request)
	require.NoError(tb, err)
	return receipt
}

func mustMarkPerson(tb testing.TB, s *Store, versionID, personID, personName string) photostore.PersonDocumentAssertion {
	tb.Helper()
	assertion, err := s.MarkPersonInPhoto(tb.Context(), versionID, personID, personName)
	require.NoError(tb, err)
	return assertion
}

func mustAssertPerson(tb testing.TB, s *Store, assertion photostore.PersonDocumentAssertion) photostore.PersonDocumentAssertion {
	tb.Helper()
	stored, err := s.AssertDocumentPerson(tb.Context(), assertion)
	require.NoError(tb, err)
	return stored
}

func mustAssertions(tb testing.TB, s *Store, versionID string) []photostore.PersonDocumentAssertion {
	tb.Helper()
	assertions, err := s.DocumentPersonAssertions(tb.Context(), versionID)
	require.NoError(tb, err)
	return assertions
}

// mustDecideCandidate decides a candidate that needs no rendition text.
func mustDecideCandidate(tb testing.TB, s *Store, decision peoplestore.CandidateDecision) photostore.PersonMatchCandidate {
	tb.Helper()
	candidate, err := s.DecidePersonCandidate(tb.Context(), nil, decision)
	require.NoError(tb, err)
	return candidate
}

func mustSetCustodian(tb testing.TB, s *Store, request peoplestore.CustodianRequest) peoplestore.CustodianAssignment {
	tb.Helper()
	assignment, err := s.SetCustodian(tb.Context(), request)
	require.NoError(tb, err)
	return assignment
}

func mustPeopleInputs(tb testing.TB, s *Store, versionID string) peoplestore.DocumentPeopleInputs {
	tb.Helper()
	inputs, err := s.PrepareDocumentPeopleInputs(tb.Context(), versionID)
	require.NoError(tb, err)
	return inputs
}

func mustPublishPeople(tb testing.TB, s *Store, publication peoplestore.DocumentPeoplePublication) peoplestore.DocumentPeopleHead {
	tb.Helper()
	head, err := s.PublishDocumentPeople(tb.Context(), publication)
	require.NoError(tb, err)
	return head
}

func mustPromote(tb testing.TB, s *Store, nodeID int64, expectedRevision *int64, role, kind string) photostore.PhotoAsset {
	tb.Helper()
	asset, err := s.PromotePhotoNode(tb.Context(), nodeID, expectedRevision, role, kind)
	require.NoError(tb, err)
	return asset
}

func mustAttach(tb testing.TB, s *Store, assetID string, revision, nodeID int64, role string, sidecar *string) photostore.PhotoAsset {
	tb.Helper()
	asset, err := s.AttachPhotoFile(tb.Context(), assetID, revision, nodeID, role, sidecar)
	require.NoError(tb, err)
	return asset
}

func mustDetach(tb testing.TB, s *Store, assetID string, revision int64, fileID string, options photostore.PhotoDetachOptions) photostore.PhotoAsset {
	tb.Helper()
	asset, err := s.DetachPhotoFile(tb.Context(), assetID, revision, fileID, options)
	require.NoError(tb, err)
	return asset
}

func mustTrashAsset(tb testing.TB, s *Store, assetID string, revision int64) photostore.PhotoAsset {
	tb.Helper()
	asset, err := s.TrashPhotoAsset(tb.Context(), assetID, revision)
	require.NoError(tb, err)
	return asset
}

// mustExclude excludes an asset from the library.
func mustExclude(tb testing.TB, s *Store, assetID string, revision int64) photostore.PhotoAsset {
	tb.Helper()
	asset, err := s.SetPhotoAssetExcluded(tb.Context(), assetID, revision, true)
	require.NoError(tb, err)
	return asset
}

func mustSetDisplay(tb testing.TB, s *Store, assetID string, revision int64, override *string) photostore.PhotoAsset {
	tb.Helper()
	asset, err := s.SetPhotoDisplay(tb.Context(), assetID, revision, override)
	require.NoError(tb, err)
	return asset
}

func mustSetPhotoSettings(tb testing.TB, s *Store, revision int64, update photostore.PhotoSettingsUpdate) photostore.PhotoSettings {
	tb.Helper()
	settings, err := s.SetPhotoSettings(tb.Context(), revision, update)
	require.NoError(tb, err)
	return settings
}

func mustPrepareAuthored(tb testing.TB, s *Store, selection photostore.PhotoSetSelection) photostore.PhotoAuthoredPreparation {
	tb.Helper()
	preparation, err := s.PreparePhotoAuthored(tb.Context(), selection)
	require.NoError(tb, err)
	return preparation
}

func mustEditBatch(tb testing.TB, s *Store, request photostore.PhotoAuthoredBatch) photostore.PhotoAuthoredReceipt {
	tb.Helper()
	receipt, err := s.EditPhotoAuthoredBatch(tb.Context(), request)
	require.NoError(tb, err)
	return receipt
}

func mustUndoAuthored(tb testing.TB, s *Store, receiptID string) photostore.PhotoAuthoredReceipt {
	tb.Helper()
	receipt, err := s.UndoPhotoAuthored(tb.Context(), receiptID)
	require.NoError(tb, err)
	return receipt
}

func mustDecideStack(tb testing.TB, s *Store, request photostore.PhotoStackDecision) photostore.PhotoAuthoredReceipt {
	tb.Helper()
	receipt, err := s.DecidePhotoStack(tb.Context(), request)
	require.NoError(tb, err)
	return receipt
}

func mustRespond(tb testing.TB, s *Store, id string, request photostore.PhotoSuggestionResponse) photostore.PhotoSuggestion {
	tb.Helper()
	suggestion, err := s.RespondPhotoSuggestion(tb.Context(), id, request)
	require.NoError(tb, err)
	return suggestion
}

func mustCheckout(tb testing.TB, s *Store, selection photostore.PhotoCheckoutSelection, destination, identity string, byteLimit int64) photostore.PhotoCheckout {
	tb.Helper()
	checkout, _, _, err := s.CreatePhotoCheckout(tb.Context(), selection, destination, identity, byteLimit)
	require.NoError(tb, err)
	return checkout
}

func mustCheckoutEntries(tb testing.TB, s *Store, id string) []photostore.PhotoCheckoutEntry {
	tb.Helper()
	entries, err := s.PhotoCheckoutEntries(tb.Context(), id)
	require.NoError(tb, err)
	return entries
}

func mustCreatePhotoSet(tb testing.TB, s *Store, name string) photostore.PhotoSet {
	tb.Helper()
	set, err := s.CreatePhotoSet(tb.Context(), name)
	require.NoError(tb, err)
	return set
}

func mustChangeMembers(tb testing.TB, s *Store, id string, revision int64, add bool, selection photostore.PhotoSetSelection) photostore.PhotoSet {
	tb.Helper()
	set, err := s.ChangePhotoSetMembers(tb.Context(), id, revision, add, selection)
	require.NoError(tb, err)
	return set
}

func mustPhotoSet(tb testing.TB, s *Store, id, recipe string) photostore.PhotoSetSummary {
	tb.Helper()
	summary, err := s.PhotoSet(tb.Context(), id, recipe)
	require.NoError(tb, err)
	return summary
}

// unlockedContext unlocks Hidden photos and returns ctx carrying the token.
func unlockedContext(ctx context.Context, tb testing.TB, s *Store, passcode string) context.Context {
	tb.Helper()
	token, _, err := s.UnlockPhotoHidden(ctx, passcode)
	require.NoError(tb, err)
	return photostore.WithPhotoHiddenToken(ctx, token)
}

// restoredFromExport imports a store's metadata export into a new store.
func restoredFromExport(tb testing.TB, s *Store) *Store {
	tb.Helper()
	var backup bytes.Buffer
	require.NoError(tb, s.ExportMetadata(tb.Context(), &backup))
	restored := newTestStore(tb)
	require.NoError(tb, restored.ImportMetadata(tb.Context(), bytes.NewReader(backup.Bytes())))
	return restored
}

// mustSavedQuery saves a query without a description.
func mustSavedQuery(tb testing.TB, s *Store, name string, payload []byte) querystore.SavedQuery {
	tb.Helper()
	saved, err := s.CreateSavedQuery(tb.Context(), name, "", querystore.SavedQueryKindQuery, payload)
	require.NoError(tb, err)
	return saved
}

func mustEditAuthored(tb testing.TB, s *Store, targets []photostore.PhotoAuthoredTarget) photostore.PhotoAuthoredReceipt {
	tb.Helper()
	receipt, err := editPhotoAuthored(tb.Context(), s, targets)
	require.NoError(tb, err)
	return receipt
}

func mustPhotoFile(tb testing.TB, s *Store, id string) photostore.PhotoFile {
	tb.Helper()
	file, err := photostore.PhotoFileByIDQuery(tb.Context(), s.DB, id)
	require.NoError(tb, err)
	return file
}

func mustPublishMetadata(tb testing.TB, s *Store, sourceSHA256, extractorFingerprint string, canonical []byte) photostore.SourceMetadataGeneration {
	tb.Helper()
	generation, err := s.PublishSourceMetadata(tb.Context(), sourceSHA256, extractorFingerprint, canonical)
	require.NoError(tb, err)
	return generation
}

// mustPrune prunes for real, not as a preview.
func mustPrune(tb testing.TB, s *Store, nodeID, revision int64, selector VersionPruneSelector) VersionPruneResult {
	tb.Helper()
	result, err := s.PruneContentVersions(tb.Context(), nodeID, revision, selector, true)
	require.NoError(tb, err)
	return result
}

func mustIngestGroup(tb testing.TB, s *Store, run photostore.IngestRun, group photostore.PhotoImportGroup) photostore.PhotoImportResult {
	tb.Helper()
	result, err := s.IngestPhotoGroup(tb.Context(), run, group)
	require.NoError(tb, err)
	return result
}

func mustIngestExact(tb testing.TB, s *Store, run photostore.IngestRun, parentID int64, name, blobHash string, size int64, mimeType, originalPath, originalMtime string) corestore.Node {
	tb.Helper()
	node, err := s.IngestFileExact(tb.Context(), run, parentID, name, blobHash, size, mimeType, originalPath, originalMtime)
	require.NoError(tb, err)
	return node
}

// metadataExport returns a store's metadata export, to show that a refused
// change left the catalog as it was.
func metadataExport(tb testing.TB, s *Store) string {
	tb.Helper()
	var export bytes.Buffer
	require.NoError(tb, s.ExportMetadata(tb.Context(), &export))
	return export.String()
}
