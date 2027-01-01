package processing

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"math"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	docsqlite "go.kenn.io/docbank/sqlite"
	"go.kenn.io/kit/embedclient"
)

func addMatchingPhotos(t *testing.T, x *faceEmbeddingFixture, box document.FaceBox) []string {
	t.Helper()
	var versions []string
	for i, name := range []string{"second.jpg", "third.jpg"} {
		version := x.f.addPhoto(t, name, 720+i)
		_, _, err := x.f.catalog.CreatePhotoFace(t.Context(), version, uuid.New().String(), box, "")
		require.NoError(t, err)
		versions = append(versions, version)
	}
	return versions
}

func TestFaceSuggestionsRecoverAfterQueueSpaceReturns(t *testing.T) {
	t.Parallel()
	x := newFaceEmbeddingFixture(t, false)
	x.matchAll = true
	ctx := t.Context()
	addMatchingPhotos(t, x, document.FaceBox{Width: .2, Height: .2})
	x.enable(t)
	_, err := x.worker.ScanOnce(ctx)
	require.NoError(t, err)
	db, err := corestore.DefaultSQLiteDriver().Open(x.f.databasePath, docsqlite.OpenOptions{Access: docsqlite.ReadWriteExisting, TransactionMode: docsqlite.Immediate})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	evidence, err := json.Marshal([]photostore.PersonCandidateOccurrence{{ContentVersionID: x.f.node.CurrentVersionID, Role: "author", EvidenceKind: "source_metadata", EvidenceID: "capacity"}})
	require.NoError(t, err)
	candidate, retained, err := x.f.catalog.OpenPersonCandidate(ctx, tx, photostore.PersonMatchCandidate{ActorKey: "name_alias:capacity", DisplayName: "Capacity", Reason: "name_only", Evidence: evidence})
	require.NoError(t, err)
	require.True(t, retained)
	const queueLimit = 16
	x.f.catalog.SetMaxOpenPersonCandidatesForTest(queueLimit)
	// Fill the queue with the same valid evidence as the candidate above.
	_, err = tx.ExecContext(ctx, `WITH RECURSIVE seq(n) AS (
		SELECT 1 UNION ALL SELECT n+1 FROM seq WHERE n < 15
	) INSERT INTO person_match_candidates(
		candidate_id,actor_key,display_name,suggested_person_id,reason,evidence_json,evidence_sha256,
		occurrence_count,revision,state,decided_person_id,created_at,decided_at
	) SELECT printf('00000000-0000-4000-8000-%012d',n),printf('name_alias:person-%05d',n),printf('person-%05d',n),NULL,
		reason,evidence_json,evidence_sha256,occurrence_count,revision,state,NULL,created_at,NULL
		FROM seq CROSS JOIN person_match_candidates WHERE candidate_id=?`, candidate.CandidateID)
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
	_, full, err := x.f.catalog.OpenPersonCandidateCount(ctx)
	require.NoError(t, err)
	require.True(t, full)
	snapshot, err := x.f.catalog.FaceMatchingInputs(ctx)
	require.NoError(t, err)
	require.Len(t, snapshot.Sets, 3)
	hash := snapshot.Sets[0].Set.VectorSet.PayloadBlobHash
	source, err := x.f.blobs.OpenContext(ctx, hash)
	require.NoError(t, err)
	payload, err := io.ReadAll(source)
	require.NoError(t, err)
	require.NoError(t, source.Close())
	require.NoError(t, x.f.blobs.Remove(hash))
	require.NoError(t, x.service.rebuildFaceSuggestions(ctx, faceSuggestionComparisonBatch))
	groups, _, err := x.f.catalog.FaceCandidates(ctx, nil, 24, 0)
	require.NoError(t, err)
	require.Empty(t, groups)
	// An unrelated write must not read vectors while the queue is full.
	_, err = x.f.catalog.CreateFile(ctx, x.f.catalog.RootID(), "unrelated.txt", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", 1, "text/plain")
	require.NoError(t, err)
	require.NoError(t, x.service.rebuildFaceSuggestions(ctx, faceSuggestionComparisonBatch))
	_, err = x.f.blobs.WriteDetailedContext(ctx, bytes.NewReader(payload))
	require.NoError(t, err)
	before, err := x.f.catalog.FaceMatchingInputs(ctx)
	require.NoError(t, err)
	_, err = x.f.catalog.DecidePersonCandidate(ctx, nil, peoplestore.CandidateDecision{CandidateID: candidate.CandidateID, ExpectedRevision: candidate.Revision, Action: "reject"})
	require.NoError(t, err)
	after, err := x.f.catalog.FaceMatchingInputs(ctx)
	require.NoError(t, err)
	require.Equal(t, before.Signature, after.Signature)
	require.NoError(t, x.service.rebuildFaceSuggestions(ctx, faceSuggestionComparisonBatch))
	groups, _, err = x.f.catalog.FaceCandidates(ctx, nil, 24, 0)
	require.NoError(t, err)
	require.Len(t, groups, 1, "freeing a document-candidate slot must admit the waiting face group")
}

func TestHealthyFacesSurviveUnavailableVectorPayload(t *testing.T) {
	t.Parallel()
	checkHealthyFacesSurviveUnavailableVectorPayload(t, newFaceEmbeddingFixture)
}

func checkHealthyFacesSurviveUnavailableVectorPayload(t *testing.T, open faceEmbeddingFixtureFactory) {
	t.Helper()
	x := open(t, false)
	x.matchAll = true
	x.vectorForBox = func(box embedclient.FaceBox) []float32 {
		values := make([]float32, 512)
		if box.Y > .5 {
			values[1] = 1
		} else {
			values[0] = 1
		}
		return values
	}
	ctx := t.Context()
	healthy := addMatchingPhotos(t, x, document.FaceBox{Y: .6, Width: .2, Height: .3})
	healthy = append(healthy, x.f.addPhoto(t, "healthy.jpg", 700))
	_, _, err := x.f.catalog.CreatePhotoFace(ctx, healthy[2], uuid.New().String(), document.FaceBox{Y: .6, Width: .2, Height: .3}, "")
	require.NoError(t, err)
	x.enable(t)
	for range 2 {
		_, err := x.worker.ScanOnce(ctx)
		require.NoError(t, err)
	}
	snapshot, err := x.f.catalog.FaceMatchingInputs(ctx)
	require.NoError(t, err)
	require.Len(t, snapshot.Sets, 4)
	for _, item := range snapshot.Sets {
		if item.Set.ContentVersionID == x.f.node.CurrentVersionID {
			require.NoError(t, x.f.blobs.Remove(item.Set.VectorSet.PayloadBlobHash))
		}
	}
	require.ErrorIs(t, x.service.rebuildFaceSuggestions(ctx, faceSuggestionComparisonBatch), processingstore.ErrVectorSetUnavailable)
	groups, _, err := x.f.catalog.FaceCandidates(ctx, nil, 24, 0)
	require.NoError(t, err)
	require.Len(t, groups, 1)
	require.Len(t, groups[0].Faces, 3)
	for _, face := range groups[0].Faces {
		require.Contains(t, healthy, face.ContentVersionID)
	}
}

func TestFaceSuggestionsResumeAfterRestart(t *testing.T) {
	t.Parallel()
	x := newFaceEmbeddingFixture(t, false)
	x.matchAll = true
	ctx := t.Context()
	addMatchingPhotos(t, x, document.FaceBox{Width: .2, Height: .2})
	x.enable(t)
	_, err := x.worker.ScanOnce(ctx)
	require.NoError(t, err)
	var backup bytes.Buffer
	require.NoError(t, x.f.catalog.ExportMetadata(ctx, &backup))
	path := filepath.Join(t.TempDir(), "restart.db")
	restored, err := store.Open(ctx, path)
	require.NoError(t, err)
	require.NoError(t, restored.ImportMetadata(ctx, bytes.NewReader(backup.Bytes())))
	require.NoError(t, restored.Close())
	reopened, err := store.Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	service, err := NewService(ctx, ServiceConfig{Catalog: reopened, Blobs: x.f.blobs, Gate: newTestOperationGate(), SpoolDirectory: t.TempDir(), Lifecycle: ctx})
	require.NoError(t, err)
	t.Cleanup(service.Stop)
	require.Zero(t, reopened.WriteRevision(), "the first pass must run at a reopened store's initial revision")
	_, total, err := reopened.FaceCandidates(ctx, nil, 24, 0)
	require.NoError(t, err)
	require.Zero(t, total, "restart after saving vectors but before publishing groups")
	synctest.Test(t, func(t *testing.T) {
		laneContext, cancel := context.WithCancel(t.Context())
		finished := make(chan error, 1)
		go func() { finished <- service.FaceSuggestionBackfill(laneContext, nil) }()
		defer func() {
			cancel()
			require.ErrorIs(t, <-finished, context.Canceled)
		}()
		require.Eventually(t, func() bool {
			groups, total, err := reopened.FaceCandidates(t.Context(), nil, 24, 0)
			return err == nil && total == 1 && len(groups) == 1 && len(groups[0].Faces) == 4
		}, 5*time.Second, 10*time.Millisecond, "retained vectors must publish without another write")
	})
}

const testFaceSuggestionBudget = 16

func faceSuggestionBatchFixtureWith(t *testing.T, open faceEmbeddingFixtureFactory) (*faceEmbeddingFixture, processingstore.PhotoFace) {
	t.Helper()
	x := open(t, false)
	x.matchAll = true
	x.vectorForBox = func(box embedclient.FaceBox) []float32 {
		values := make([]float32, 512)
		values[int(math.Round(box.X*500))] = 1
		return values
	}
	ctx := t.Context()
	var omitted processingstore.PhotoFace
	versions := []string{x.f.node.CurrentVersionID, x.f.addPhoto(t, "second.jpg", 720), x.f.addPhoto(t, "third.jpg", 721)}
	for i := range 6 {
		_, _, err := x.f.catalog.CreatePhotoFace(ctx, versions[i%3], uuid.New().String(), document.FaceBox{X: float64(i+110) / 500, Width: .001, Height: .1}, "")
		require.NoError(t, err)
	}
	for i := range 12 {
		face, _, err := x.f.catalog.CreatePhotoFace(ctx, versions[i%3], fmt.Sprintf("00000000-0000-4000-8000-%012d", i+1), document.FaceBox{X: .2 + float64(i/3)/500, Width: .001, Height: .1}, "")
		require.NoError(t, err)
		if i == 0 {
			omitted = face
		}
	}
	x.enable(t)
	n, err := x.worker.ScanOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, 3, n)
	snapshot, err := x.f.catalog.FaceMatchingInputs(ctx)
	require.NoError(t, err)
	require.Len(t, snapshot.Sets, 3, "the batch scenario requires published face vectors")
	for _, set := range snapshot.Sets {
		require.GreaterOrEqual(t, set.Set.VectorSet.RowCount, 6)
	}
	return x, omitted
}

func TestFaceSuggestionBatchesPublishThenCatchUp(t *testing.T) {
	t.Parallel()
	checkFaceSuggestionBatchesPublishThenCatchUp(t, newFaceEmbeddingFixture)
}

func checkFaceSuggestionBatchesPublishThenCatchUp(t *testing.T, open faceEmbeddingFixtureFactory) {
	t.Helper()
	for _, action := range []string{"dismiss", "name"} {
		t.Run(action, func(t *testing.T) {
			t.Parallel()
			x, omitted := faceSuggestionBatchFixtureWith(t, open)
			ctx := t.Context()
			service, err := NewService(ctx, ServiceConfig{Catalog: x.f.catalog, Blobs: x.f.blobs, Gate: newTestOperationGate(), SpoolDirectory: t.TempDir(), Lifecycle: ctx})
			require.NoError(t, err)
			t.Cleanup(service.Stop)
			require.NoError(t, service.rebuildFaceSuggestions(ctx, testFaceSuggestionBudget))
			require.NotNil(t, service.faceSuggestionsPending)
			pending := service.faceSuggestionsPending
			firstFace := pending.face
			require.NoError(t, service.rebuildFaceSuggestions(ctx, testFaceSuggestionBudget))
			require.Same(t, pending, service.faceSuggestionsPending)
			require.Greater(t, pending.face, firstFace)
			page, total, err := x.f.catalog.FaceCandidates(ctx, nil, 24, 0)
			require.NoError(t, err)
			require.Empty(t, page, "partial groups must stay unpublished")
			require.Zero(t, total)
			personID := ""
			expectedTotal := int64(3)
			if action == "name" {
				person, err := x.f.catalog.CreatePerson(ctx, "Ada", "operator")
				require.NoError(t, err)
				personID, expectedTotal = person.PersonID, 4
			}
			_, err = x.f.catalog.DecidePhotoFace(ctx, omitted.ContentVersionID, photostore.PhotoFaceDecisionRequest{FaceID: omitted.FaceID, Revision: omitted.Revision, Action: action, PersonID: personID})
			require.NoError(t, err)
			for attempt := 0; attempt < 32 && service.faceSuggestionsSignature == ""; attempt++ {
				require.NoError(t, service.rebuildFaceSuggestions(ctx, testFaceSuggestionBudget))
			}
			require.NotEmpty(t, service.faceSuggestionsSignature)
			_, total, err = x.f.catalog.FaceCandidates(ctx, nil, 1, 0)
			require.NoError(t, err)
			require.Equal(t, expectedTotal, total, "only current evidence must reach publication")
			snapshot, err := x.f.catalog.FaceMatchingInputs(ctx)
			require.NoError(t, err)
			require.Equal(t, snapshot.Signature, service.faceSuggestionsSignature)
			retired, _, err := x.f.catalog.PersonCandidates(ctx, "superseded", 24, 0)
			require.NoError(t, err)
			require.Empty(t, retired, "stale groups must never be published")
			if action == "name" {
				found := false
				for offset := 0; offset < 500; offset += 250 {
					groups, _, err := x.f.catalog.FaceCandidates(ctx, nil, 250, offset)
					require.NoError(t, err)
					for _, group := range groups {
						if group.SuggestedPersonID == personID {
							require.Len(t, group.Faces, 2)
							for _, face := range group.Faces {
								require.NotEqual(t, omitted.FaceID, face.FaceID)
							}
							found = true
						}
					}
				}
				require.True(t, found, "catch-up must suggest the remaining faces for the newly named person")
			}
		})
	}
}

func TestFaceSuggestionsRetryRepairedPayload(t *testing.T) {
	t.Parallel()
	x := newFaceEmbeddingFixture(t, false)
	x.matchAll = true
	ctx := t.Context()
	addMatchingPhotos(t, x, document.FaceBox{Width: .2, Height: .2})
	x.enable(t)
	_, err := x.worker.ScanOnce(ctx)
	require.NoError(t, err)
	snapshot, err := x.f.catalog.FaceMatchingInputs(ctx)
	require.NoError(t, err)
	require.Len(t, snapshot.Sets, 3)
	hash := snapshot.Sets[0].Set.VectorSet.PayloadBlobHash
	source, err := x.f.blobs.OpenContext(ctx, hash)
	require.NoError(t, err)
	data, err := io.ReadAll(source)
	require.NoError(t, err)
	require.NoError(t, source.Close())
	require.NoError(t, x.f.blobs.Remove(hash))
	synctest.Test(t, func(t *testing.T) {
		laneContext, cancel := context.WithCancel(t.Context())
		finished := make(chan error, 1)
		go func() { finished <- x.service.FaceSuggestionBackfill(laneContext, nil) }()
		defer func() { cancel(); require.ErrorIs(t, <-finished, context.Canceled) }()
		time.Sleep(3 * time.Second)
		_, total, err := x.f.catalog.FaceCandidates(t.Context(), nil, 24, 0)
		require.NoError(t, err)
		require.Zero(t, total)
		before := x.f.catalog.WriteRevision()
		_, err = x.f.blobs.WriteDetailedContext(t.Context(), bytes.NewReader(data))
		require.NoError(t, err)
		require.Equal(t, before, x.f.catalog.WriteRevision())
		time.Sleep(30 * time.Second)
		_, total, err = x.f.catalog.FaceCandidates(t.Context(), nil, 24, 0)
		require.NoError(t, err)
		require.EqualValues(t, 1, total, "restored payload must become a suggestion without a catalog write")
	})
}

func TestFaceSuggestionLaneCatchesUpAfterMidPassWrite(t *testing.T) {
	t.Parallel()
	checkFaceSuggestionLaneCatchesUpAfterMidPassWrite(t, newFaceEmbeddingFixture)
}

func checkFaceSuggestionLaneCatchesUpAfterMidPassWrite(t *testing.T, open faceEmbeddingFixtureFactory) {
	t.Helper()
	x, _ := faceSuggestionBatchFixtureWith(t, open)
	ctx := t.Context()
	face := x.inputs[0]
	person, err := x.f.catalog.CreatePerson(ctx, "Ada", "operator")
	require.NoError(t, err)
	_, err = x.f.catalog.DecidePhotoFace(ctx, face.ContentVersionID, photostore.PhotoFaceDecisionRequest{FaceID: face.FaceID, Revision: face.Revision, Action: "name", PersonID: person.PersonID})
	require.NoError(t, err)
	for attempts := 0; x.service.faceSuggestionsSignature == "" && attempts < 32; attempts++ {
		require.NoError(t, x.service.rebuildFaceSuggestions(ctx, testFaceSuggestionBudget))
	}
	require.NotEmpty(t, x.service.faceSuggestionsSignature)
	for i, name := range []string{"Beth", "Cora"} {
		person, err = x.f.catalog.UpdatePerson(ctx, person.PersonID, person.Revision, name)
		require.NoError(t, err)
		if i == 0 {
			require.NoError(t, x.service.rebuildFaceSuggestions(ctx, testFaceSuggestionBudget))
			require.NotNil(t, x.service.faceSuggestionsPending, "the next rename must happen during an unfinished pass")
		}
	}
	require.NotNil(t, x.service.faceSuggestionsPending, "the lane starts with the earlier snapshot still pending")
	current, err := x.f.catalog.FaceMatchingInputs(ctx)
	require.NoError(t, err)
	// Discarding the stale pass makes no write that could wake the lane.
	// The lane must still catch up to the second rename.
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		finished := make(chan error, 1)
		go func() { finished <- x.service.FaceSuggestionBackfill(ctx, nil) }()
		defer func() { cancel(); require.ErrorIs(t, <-finished, context.Canceled) }()
		time.Sleep(5 * time.Second)
		synctest.Wait()
		require.Equal(t, current.Signature, x.service.faceSuggestionsSignature, "the lane must publish the final input snapshot without another write")
	})
}

func TestFaceSuggestionsPublishDuringImports(t *testing.T) {
	t.Parallel()
	checkFaceSuggestionsPublishDuringImports(t, newFaceEmbeddingFixture)
}

func checkFaceSuggestionsPublishDuringImports(t *testing.T, open faceEmbeddingFixtureFactory) {
	t.Helper()
	x, _ := faceSuggestionBatchFixtureWith(t, open)
	ctx := t.Context()
	require.Nil(t, x.service.faceSuggestionsPending)
	require.NoError(t, x.service.rebuildFaceSuggestions(ctx, testFaceSuggestionBudget))
	require.NotNil(t, x.service.faceSuggestionsPending)
	version := x.f.addPhoto(t, "import.jpg", 700)
	for _, left := range []float64{.2, .201} {
		_, _, err := x.f.catalog.CreatePhotoFace(ctx, version, uuid.New().String(), document.FaceBox{X: left, Y: .2, Width: .001, Height: .1}, "")
		require.NoError(t, err)
	}
	x.worker.reconcileAt = time.Time{}
	n, err := x.worker.ScanOnce(ctx)
	require.NoError(t, err)
	require.Positive(t, n)
	for attempt := 0; attempt < 32 && x.service.faceSuggestionsPending != nil; attempt++ {
		require.NoError(t, x.service.rebuildFaceSuggestions(ctx, testFaceSuggestionBudget))
	}
	require.Nil(t, x.service.faceSuggestionsPending)
	_, total, err := x.f.catalog.FaceCandidates(ctx, nil, 24, 0)
	require.NoError(t, err)
	require.Positive(t, total, "unchanged groups must publish while imports continue")
	current, err := x.f.catalog.FaceMatchingInputs(ctx)
	require.NoError(t, err)
	for attempt := 0; attempt < 32 && x.service.faceSuggestionsSignature != current.Signature; attempt++ {
		require.NoError(t, x.service.rebuildFaceSuggestions(ctx, testFaceSuggestionBudget))
	}
	require.Equal(t, current.Signature, x.service.faceSuggestionsSignature)
	seen := map[string]bool{}
	for offset := 0; offset < 750; offset += 250 {
		groups, _, err := x.f.catalog.FaceCandidates(ctx, nil, 250, offset)
		require.NoError(t, err)
		for _, group := range groups {
			for _, face := range group.Faces {
				seen[face.ContentVersionID] = true
			}
		}
	}
	require.True(t, seen[version], "catch-up must include the imported source")
}

func TestExactGroupRejectionAllowsLargerNamedGroup(t *testing.T) {
	t.Parallel()
	checkExactGroupRejectionAllowsLargerNamedGroup(t, newFaceEmbeddingFixture)
}

func checkExactGroupRejectionAllowsLargerNamedGroup(t *testing.T, open faceEmbeddingFixtureFactory) {
	t.Helper()
	x := open(t, false)
	x.matchAll = true
	ctx := t.Context()
	ada, err := x.f.catalog.CreatePerson(ctx, "Ada", "operator")
	require.NoError(t, err)
	reference := x.f.addPhoto(t, "ada-reference.jpg", 700)
	_, _, err = x.f.catalog.CreatePhotoFace(ctx, reference, uuid.New().String(), document.FaceBox{X: .2, Y: .2, Width: .2, Height: .3}, ada.PersonID)
	require.NoError(t, err)
	x.enable(t)
	for range 2 {
		_, err = x.worker.ScanOnce(ctx)
		require.NoError(t, err)
	}
	require.NoError(t, x.service.rebuildFaceSuggestions(ctx, faceSuggestionComparisonBatch))
	groups, total, err := x.f.catalog.FaceCandidates(ctx, nil, 24, 0)
	require.NoError(t, err)
	require.EqualValues(t, 1, total)
	require.Len(t, groups, 1)
	require.Equal(t, ada.PersonID, groups[0].SuggestedPersonID)
	require.Len(t, groups[0].Faces, 2)
	_, err = x.f.catalog.DecidePersonCandidate(ctx, nil, peoplestore.CandidateDecision{CandidateID: groups[0].CandidateID, ExpectedRevision: groups[0].Revision, Action: "reject", FaceOnly: true})
	require.NoError(t, err)
	imported := x.f.addPhoto(t, "new-lookalike.jpg", 730)
	_, _, err = x.f.catalog.CreatePhotoFace(ctx, imported, uuid.New().String(), document.FaceBox{X: .2, Y: .2, Width: .2, Height: .3}, "")
	require.NoError(t, err)
	x.worker.reconcileAt = time.Time{}
	_, err = x.worker.ScanOnce(ctx)
	require.NoError(t, err)
	require.NoError(t, x.service.rebuildFaceSuggestions(ctx, faceSuggestionComparisonBatch))
	groups, total, err = x.f.catalog.FaceCandidates(ctx, nil, 24, 0)
	require.NoError(t, err)
	require.EqualValues(t, 1, total)
	for _, group := range groups {
		if group.SuggestedPersonID == ada.PersonID {
			require.Len(t, group.Faces, 3, "rejecting the original exact pair must allow a distinct three-face group")
			return
		}
	}
	t.Fatal("new named group missing")
}
