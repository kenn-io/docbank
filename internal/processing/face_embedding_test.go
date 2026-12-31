package processing

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"image/color"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	docsqlite "go.kenn.io/docbank/sqlite"
	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/packstore"
)

type faceEmbeddingFixture struct {
	f                  *photoDescriptionFixture
	service            *Service
	worker             *EmbeddingWorker
	calls              int
	boxes              []embedclient.FaceBox
	inputs             []processingstore.PhotoFace
	unmatched          bool
	matchAll           bool
	expectExactVectors bool
	vectorForBox       func(embedclient.FaceBox) []float32
	onRequest          func()
}

type faceEmbeddingFixtureFactory func(*testing.T, bool) *faceEmbeddingFixture

func newFaceEmbeddingFixture(t *testing.T, unmatched bool) *faceEmbeddingFixture {
	t.Helper()
	x := faceEmbeddingFixtureWithPhoto(t, unmatched, newPhotoDescriptionFixture(t))
	x.expectExactVectors = true
	return x
}

func faceEmbeddingFixtureWithPhoto(t *testing.T, unmatched bool, f *photoDescriptionFixture) *faceEmbeddingFixture {
	t.Helper()
	ctx := t.Context()
	detector := f.newVisionServiceWith(t, map[string]string{"faces": "detector"}, document.FaceDetectionProviderID)
	f.reply = detectedFaceReply
	f.enqueueFaceDetection(t, detector)
	f.runWorker(t, detector)
	_, _, err := f.catalog.CreatePhotoFace(ctx, f.node.CurrentVersionID, uuid.New().String(), document.FaceBox{X: .6, Y: .1, Width: .2, Height: .3}, "")
	require.NoError(t, err)
	x := &faceEmbeddingFixture{f: f, unmatched: unmatched}
	x.inputs, _, _, _, err = f.catalog.PhotoFacePeople(ctx, f.node.CurrentVersionID) //nolint:dogsled // The fixture needs only the face boxes.
	require.NoError(t, err)
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if x.onRequest != nil {
			x.onRequest()
		}
		assert.Equal(t, "/v1/faces", r.URL.Path)
		var request embedclient.FaceRequest
		if !assert.NoError(t, json.UnmarshalRead(r.Body, &request)) {
			return
		}
		assert.NotEmpty(t, request.Image)
		x.calls++
		x.boxes = append(x.boxes, request.Boxes...)
		reply := embedclient.FaceResponse{Model: embedclient.FaceModel, Revision: embedclient.FaceRevision, Recipe: embedclient.FaceRecipe, Data: make([]embedclient.FaceResult, len(request.Boxes))}
		for i := range reply.Data {
			reply.Data[i].Index = i
			if !x.unmatched && (i == 0 || x.matchAll) {
				reply.Data[i].Embedding = make([]float32, 512)
				reply.Data[i].Embedding[0] = 1
				if x.vectorForBox != nil {
					reply.Data[i].Embedding = x.vectorForBox(request.Boxes[i])
				}
			}
		}
		assert.NoError(t, json.MarshalWrite(w, reply, json.FormatNilSliceAsNull(true)))
	}))
	server.Start()
	profile, descriptor, err := config.LocalFaces()
	require.NoError(t, err)
	provider, err := document.NewLocalFaceProvider(descriptor, func(context.Context) (string, error) { return server.URL, nil })
	require.NoError(t, err)
	service, err := NewService(ctx, ServiceConfig{Catalog: f.catalog, Blobs: f.blobs, Gate: newTestOperationGate(), SpoolDirectory: t.TempDir(), Lifecycle: ctx, Principal: "synthetic-operator", Scope: "document-processing", Profiles: map[string]ProfileConfig{config.LocalFacesProfile: {Profile: profile, EmbeddingProviders: map[string]document.EmbeddingProvider{config.LocalFacesProfile: provider}, EmbeddingClassifiers: map[string]func(error) (EmbeddingProviderFailure, time.Duration){config.LocalFacesProfile: func(error) (EmbeddingProviderFailure, time.Duration) { return EmbeddingProviderPermanent, 0 }}}}})
	require.NoError(t, err)
	x.service = service
	x.worker, err = NewEmbeddingWorker(EmbeddingWorkerConfig{Catalog: f.catalog, Authority: f.catalog, Blobs: f.blobs, GenerationBlobs: f.blobs, Runtime: service.EmbeddingRuntimes(), Gate: newTestOperationGate(), Owner: "face-test", RetryLimit: 1, RetryBaseDelay: time.Millisecond, MaxRetryDelay: time.Second, AttemptLifetime: time.Minute, MaxRows: 100, MaxDimensions: 512, MaxVectorBlobBytes: 1 << 20, LeaseDuration: time.Minute, IdleDelay: time.Millisecond, DescriptorFingerprints: []string{descriptor.Fingerprint}})
	require.NoError(t, err)
	return x
}
func (x *faceEmbeddingFixture) enable(t *testing.T) {
	t.Helper()
	setup := FaceSetup{Service: x.service, Startup: func(context.Context, bool, int64) error { return nil }}
	plan, err := setup.Plan(t.Context())
	require.NoError(t, err)
	_, err = setup.Apply(t.Context(), plan.Fingerprint, false, 0)
	require.NoError(t, err)
}

func TestFaceEmbeddingBoxesAndNilResults(t *testing.T) {
	t.Parallel()
	checkFaceEmbeddingBoxesAndNilResults(t, newFaceEmbeddingFixture)
}

func checkFaceEmbeddingBoxesAndNilResults(t *testing.T, open faceEmbeddingFixtureFactory) {
	t.Helper()
	for _, unmatched := range []bool{false, true} {
		t.Run(map[bool]string{false: "mixed", true: "all nil"}[unmatched], func(t *testing.T) {
			t.Parallel()
			x := open(t, unmatched)
			ctx := t.Context()
			x.enable(t)
			x.worker.reconcileAt = time.Time{}
			var jobID string
			observed := &countedReconcileCatalog{Store: x.f.catalog, afterValidation: func(claim EmbeddingWorkClaim) { jobID = claim.AttemptID }}
			x.worker.catalog = observed
			n, err := x.worker.ScanOnce(ctx)
			require.NoError(t, err)
			require.Equal(t, 1, n)
			require.Equal(t, 1, x.calls)
			expected := make([]embedclient.FaceBox, len(x.inputs))
			for i, f := range x.inputs {
				expected[i] = embedclient.FaceBox(f.Box)
			}
			require.Equal(t, expected, x.boxes)
			sets, err := x.f.catalog.FaceMatchingInputs(ctx)
			require.NoError(t, err)
			if unmatched {
				job, err := x.f.catalog.EmbeddingJobByID(ctx, jobID)
				require.NoError(t, err)
				require.Equal(t, "completed", job.State, "all-unmatched attempts finish processing")
				require.Empty(t, sets.Sets)
			} else {
				require.Len(t, sets.Sets, 1)
				require.Equal(t, 1, sets.Sets[0].Set.VectorSet.RowCount)
				require.Len(t, sets.Sets[0].Set.InputGeneration.Inputs, 2)
			}
			x.worker.reconcileAt = time.Time{}
			x.worker.reconcile = embeddingReconcileState{}
			n, err = x.worker.ScanOnce(ctx)
			require.NoError(t, err)
			require.Zero(t, n)
			require.Equal(t, 1, x.calls)
		})
	}
}

func TestFaceEmbeddingCompletionStorageFailure(t *testing.T) {
	t.Parallel()
	checkFaceEmbeddingCompletionStorageError(t, newFaceEmbeddingFixture)
}

func checkFaceEmbeddingCompletionStorageError(t *testing.T, open faceEmbeddingFixtureFactory) {
	t.Helper()
	x := open(t, true)
	x.enable(t)
	x.worker.reconcileAt = time.Time{}
	x.worker.catalog = &failingFaceCompletionCatalog{Store: x.f.catalog, err: errors.New("synthetic storage outage")}
	_, err := x.worker.ScanOnce(t.Context())
	require.ErrorIs(t, err, ErrEmbeddingPersistence)
	x.worker.catalog = x.f.catalog
	processed, err := x.worker.ScanOnce(t.Context())
	require.NoError(t, err)
	require.Equal(t, 1, processed)
}

type failingFaceCompletionCatalog struct {
	*store.Store

	err error
}

func (c *failingFaceCompletionCatalog) CompleteUnmatchedFaceWork(ctx context.Context, claim processingstore.EmbeddingJobClaim, work processingstore.EmbeddingJobWork, receipt processingstore.EmbeddingAttemptReceipt, now time.Time) error {
	return c.err
}

func TestFaceMissingPreviewDoesNotBlockOtherPhotos(t *testing.T) {
	t.Parallel()
	checkFaceMissingPreviewDoesNotBlockOtherPhotos(t, newFaceEmbeddingFixture)
}

func checkFaceMissingPreviewDoesNotBlockOtherPhotos(t *testing.T, open faceEmbeddingFixtureFactory) {
	t.Helper()
	x := open(t, false)
	ctx := t.Context()
	version := x.f.addPhoto(t, "healthy.jpg", 720)
	_, _, err := x.f.catalog.CreatePhotoFace(ctx, version, uuid.New().String(), document.FaceBox{Width: .2, Height: .2}, "")
	require.NoError(t, err)
	x.enable(t)
	quality, err := document.CurrentPhotoQualityFingerprints()
	require.NoError(t, err)
	generation, err := x.f.catalog.VisualPreviewGenerationByRecipe(ctx, x.f.node.CurrentVersionID, quality.GridRecipe)
	require.NoError(t, err)
	hash := generation.Preview.Output.BlobSHA256
	source, err := x.f.blobs.OpenContext(ctx, hash)
	require.NoError(t, err)
	data, err := io.ReadAll(source)
	require.NoError(t, err)
	require.NoError(t, source.Close())
	require.NoError(t, x.f.blobs.Remove(hash))
	_, err = x.worker.ScanOnce(ctx)
	require.NoError(t, err)
	sets, err := x.f.catalog.FaceMatchingInputs(ctx)
	require.NoError(t, err)
	require.Len(t, sets.Sets, 1)
	require.Equal(t, version, sets.Sets[0].Set.ContentVersionID)
	_, err = x.f.blobs.WriteDetailedContext(ctx, bytes.NewReader(data))
	require.NoError(t, err)
	x.worker.reconcileAt = time.Time{}
	_, err = x.worker.ScanOnce(ctx)
	require.NoError(t, err)
	sets, err = x.f.catalog.FaceMatchingInputs(ctx)
	require.NoError(t, err)
	require.Len(t, sets.Sets, 2)
	require.ElementsMatch(t, []string{version, x.f.node.CurrentVersionID}, []string{sets.Sets[0].Set.ContentVersionID, sets.Sets[1].Set.ContentVersionID})
}

func TestFaceRankingUnmatchedFallbackAndUnavailableContinuation(t *testing.T) {
	t.Parallel()
	x := newFaceEmbeddingFixture(t, false)
	ctx := t.Context()
	_, err := x.f.catalog.CreatePerson(ctx, "Ada", "operator")
	require.NoError(t, err)
	x.enable(t)
	_, err = x.worker.ScanOnce(ctx)
	require.NoError(t, err)
	sets, err := x.f.catalog.FaceMatchingInputs(ctx)
	require.NoError(t, err)
	require.Len(t, sets.Sets, 1)
	// The second inference row is explicitly unmatched.
	query := x.inputs[1].FaceID
	options := peoplestore.PeopleSearchOptions{FaceID: query, FaceReader: x.f.blobs, RecentFirst: true}
	matchedOptions := options
	matchedOptions.FaceID = x.inputs[0].FaceID
	matched, _, err := x.f.catalog.PeopleByDisplayName(ctx, "", "", "", 24, false, matchedOptions)
	require.NoError(t, err)
	require.Len(t, matched, 1)
	matchedOptions.AfterRecent = matched[0].RecentRank
	require.NoError(t, x.f.blobs.Remove(sets.Sets[0].Set.VectorSet.PayloadBlobHash))
	var metadata bytes.Buffer
	require.NoError(t, x.f.catalog.ExportMetadata(ctx, &metadata))
	cold, err := store.Open(ctx, filepath.Join(t.TempDir(), "cold.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cold.Close()) })
	require.NoError(t, cold.ImportMetadata(ctx, bytes.NewReader(metadata.Bytes())))
	rows, _, err := cold.PeopleByDisplayName(ctx, "", "", "", 24, false, options)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "Ada", rows[0].DisplayName)
	_, _, err = cold.PeopleByDisplayName(ctx, "", matched[0].DisplayNameFolded, matched[0].PersonID, 24, false, matchedOptions)
	require.ErrorIs(t, err, corestore.ErrStaleRevision, "a matched face cannot continue ranking without its source payload")
}

func TestFacePeopleRankingPrecedesPagingAndKeepsNamesakes(t *testing.T) {
	t.Parallel()
	checkFacePeopleRankingPrecedesPagingAndKeepsNamesakes(t, newFaceEmbeddingFixture)
}

func checkFacePeopleRankingPrecedesPagingAndKeepsNamesakes(t *testing.T, open faceEmbeddingFixtureFactory) {
	t.Helper()
	x := open(t, false)
	x.matchAll = true
	ctx := t.Context()
	var queryFace processingstore.PhotoFace
	for _, f := range x.inputs {
		if f.DetectorFingerprint != "" {
			queryFace = f
		}
	}
	for i, name := range []string{"Ada", "Alex", "ALEX", "Zoe"} {
		p, err := x.f.catalog.CreatePerson(ctx, name, "operator")
		require.NoError(t, err)
		_, _, err = x.f.catalog.CreatePhotoFace(ctx, x.f.node.CurrentVersionID, uuid.New().String(), document.FaceBox{X: float64(i) * .2, Y: .6, Width: .1, Height: .1}, p.PersonID)
		require.NoError(t, err)
	}
	x.vectorForBox = func(box embedclient.FaceBox) []float32 {
		v := make([]float32, 512)
		if box.Y < .5 || box.X > .5 {
			v[0] = 1
		} else if box.X > .1 && box.X < .3 {
			v[1] = 1
		} else {
			v[0] = -1
		}
		return v
	}
	x.enable(t)
	_, err := x.worker.ScanOnce(ctx)
	require.NoError(t, err)
	options := peoplestore.PeopleSearchOptions{FaceID: queryFace.FaceID, FaceReader: x.f.blobs, RecentFirst: true}
	page, _, err := x.f.catalog.PeopleByDisplayName(ctx, "", "", "", 2, false, options)
	require.NoError(t, err)
	require.Len(t, page, 2)
	require.Equal(t, "Zoe", page[0].DisplayName)
	require.Equal(t, "Alex", page[1].DisplayName)
	options.AfterRecent = page[1].RecentRank
	next, _, err := x.f.catalog.PeopleByDisplayName(ctx, "", page[1].DisplayNameFolded, page[1].PersonID, 2, false, options)
	require.NoError(t, err)
	require.Len(t, next, 2)
	require.Equal(t, "ALEX", next[0].DisplayName)
	require.Equal(t, "Ada", next[1].DisplayName)
}

func TestFacePeopleRankingObeysHiddenScope(t *testing.T) {
	t.Parallel()
	checkFacePeopleRankingObeysHiddenScope(t, newFaceEmbeddingFixture)
}

func checkFacePeopleRankingObeysHiddenScope(t *testing.T, open faceEmbeddingFixtureFactory) {
	t.Helper()
	x := open(t, false)
	x.matchAll = true
	ctx := t.Context()
	ada, err := x.f.catalog.CreatePerson(ctx, "Ada", "operator")
	require.NoError(t, err)
	beth, err := x.f.catalog.CreatePerson(ctx, "Beth", "operator")
	require.NoError(t, err)
	named := x.inputs[0]
	_, err = x.f.catalog.DecidePhotoFace(ctx, named.ContentVersionID, photostore.PhotoFaceDecisionRequest{FaceID: named.FaceID, Revision: named.Revision, Action: "name", PersonID: ada.PersonID})
	require.NoError(t, err)
	version := x.f.addPhoto(t, "visible-query.jpg", 720)
	query, _, err := x.f.catalog.CreatePhotoFace(ctx, version, uuid.New().String(), document.FaceBox{Width: .2, Height: .2}, "")
	require.NoError(t, err)
	bethBox := document.FaceBox{X: .7, Y: .7, Width: .2, Height: .2}
	_, _, err = x.f.catalog.CreatePhotoFace(ctx, version, uuid.New().String(), bethBox, beth.PersonID)
	require.NoError(t, err)
	hiddenVersion := x.f.addPhoto(t, "hidden-evidence.jpg", 721)
	for _, left := range []float64{.1, .6} {
		_, _, err = x.f.catalog.CreatePhotoFace(ctx, hiddenVersion, uuid.New().String(), document.FaceBox{X: left, Y: .6, Width: .2, Height: .2}, ada.PersonID)
		require.NoError(t, err)
	}
	x.vectorForBox = func(box embedclient.FaceBox) []float32 {
		values := make([]float32, 512)
		values[0] = 1
		if box == embedclient.FaceBox(named.Box) {
			values[0] = -1
		}
		if box == embedclient.FaceBox(bethBox) {
			values[0], values[1] = 0, 1
		}
		return values
	}
	x.enable(t)
	_, err = x.worker.ScanOnce(ctx)
	require.NoError(t, err)
	require.NoError(t, x.f.catalog.SetupPhotoHidden(ctx, "synthetic-passcode"))
	source, err := x.f.catalog.ContentVersionByID(ctx, hiddenVersion)
	require.NoError(t, err)
	asset, err := x.f.catalog.PhotoAssetForNode(ctx, source.NodeID)
	require.NoError(t, err)
	_, err = x.f.catalog.SetPhotoAssetHidden(ctx, asset.ID, asset.Revision, true)
	require.NoError(t, err)
	token, _, err := x.f.catalog.UnlockPhotoHidden(ctx, "synthetic-passcode")
	require.NoError(t, err)
	options := peoplestore.PeopleSearchOptions{FaceID: query.FaceID, FaceReader: x.f.blobs, RecentFirst: true}
	unlocked := photostore.WithPhotoHiddenToken(ctx, token)
	rows, _, err := x.f.catalog.PeopleByDisplayName(unlocked, "", "", "", 24, true, options)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	require.Equal(t, ada.PersonID, rows[0].PersonID)
	rows, _, err = x.f.catalog.PeopleByDisplayName(ctx, "", "", "", 24, true, options)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	require.Equal(t, beth.PersonID, rows[0].PersonID, "both people stay visible, but Hidden evidence must stop affecting rank")
}

// Count payload opens at the real blob boundary without replacing ranking.
type facePayloadReads struct {
	processingstore.RenditionBlobReader

	opens int
}

func (r *facePayloadReads) OpenStreamContext(ctx context.Context, hash string) (packstore.VerifiedReadCloser, int64, error) {
	r.opens++
	return r.RenditionBlobReader.OpenStreamContext(ctx, hash)
}

func newNamedFacePickerFixture(t *testing.T, open faceEmbeddingFixtureFactory) (*faceEmbeddingFixture, string) {
	t.Helper()
	ctx := t.Context()
	x := open(t, false)
	x.matchAll = true
	person, err := x.f.catalog.CreatePerson(ctx, "Ada", "operator")
	require.NoError(t, err)
	personID := person.PersonID
	zoe, err := x.f.catalog.CreatePerson(ctx, "Zoe", "operator")
	require.NoError(t, err)
	for i, id := range []string{personID, personID, zoe.PersonID} {
		named := x.f.addPhoto(t, fmt.Sprintf("named-%d.jpg", i), 701+i)
		_, _, err = x.f.catalog.CreatePhotoFace(ctx, named, uuid.New().String(), document.FaceBox{X: float64(i) / 10, Width: .2, Height: .2}, id)
		require.NoError(t, err)
	}
	unrelated := x.f.addPhoto(t, "unnamed.jpg", 704)
	_, _, err = x.f.catalog.CreatePhotoFace(ctx, unrelated, uuid.New().String(), document.FaceBox{Width: .2, Height: .2}, "")
	require.NoError(t, err)
	return x, personID
}

func TestFacePickerPayloadScopeAndIndexFreshness(t *testing.T) {
	t.Parallel()
	checkFacePickerPayloadScopeAndIndexFreshness(t, newFaceEmbeddingFixture)
}

func checkFacePickerPayloadScopeAndIndexFreshness(t *testing.T, open faceEmbeddingFixtureFactory) {
	t.Helper()
	for _, scenario := range []string{"payload scope", "indexed exactness", "late named freshness", "named source in query photo"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			x, personID := newNamedFacePickerFixture(t, open)
			ctx := t.Context()
			if scenario == "named source in query photo" {
				_, err := x.f.catalog.DecidePhotoFace(ctx, x.inputs[1].ContentVersionID, photostore.PhotoFaceDecisionRequest{Action: "name", FaceID: x.inputs[1].FaceID, Revision: 1, PersonID: personID})
				require.NoError(t, err)
				x.vectorForBox = func(box embedclient.FaceBox) []float32 {
					values := make([]float32, 512)
					if box.Y > 0 {
						values[0] = 1
					} else if box.X > .15 {
						values[0], values[1] = .28, .96
					} else {
						values[1] = 1
					}
					return values
				}
			}
			x.enable(t)
			count, err := x.worker.ScanOnce(ctx)
			require.NoError(t, err)
			require.Equal(t, 5, count)
			reader := &facePayloadReads{RenditionBlobReader: x.f.blobs}
			options := peoplestore.PeopleSearchOptions{FaceID: x.inputs[0].FaceID, FaceReader: reader, RecentFirst: true}
			people, _, err := x.f.catalog.PeopleByDisplayName(ctx, "", "", "", 24, false, options)
			require.NoError(t, err)
			require.Len(t, people, 2)
			if scenario == "named source in query photo" {
				require.Equal(t, personID, people[0].PersonID, "the matching named face in the query photo ranks Ada ahead of Zoe")
				require.Contains(t, people[0].RecentRank, "#")
				return
			}
			if scenario == "payload scope" {
				require.Equal(t, 4, reader.opens)
				for _, query := range []string{"A", "Ad", "Ada"} {
					reader.opens = 0
					matches, _, err := x.f.catalog.PeopleByDisplayName(ctx, query, "", "", 24, false, options)
					require.NoError(t, err)
					require.Len(t, matches, 1)
					require.Equal(t, personID, matches[0].PersonID)
					require.Contains(t, matches[0].RecentRank, "#")
					require.Equal(t, 3, reader.opens, "read the source and both Ada photos, leaving Zoe's separate photo unopened")
				}
				for _, person := range people {
					if person.PersonID == personID {
						continuation := options
						continuation.AfterRecent = person.RecentRank
						_, _, err := x.f.catalog.PeopleByDisplayName(ctx, "Ada", person.DisplayNameFolded, person.PersonID, 24, false, continuation)
						require.ErrorIs(t, err, corestore.ErrStaleRevision, "a different result population needs its own continuation")
					}
				}
				return
			}
			index, err := NewIndexWorker(IndexWorkerConfig{
				Catalog: x.f.catalog, Mutate: newTestOperationGate().MutateContext, Owner: "face-picker-index",
				BuildLease: time.Minute, ReaderLease: time.Minute, IdleDelay: time.Millisecond,
				ReadVectorSet: func(ctx context.Context, member processingstore.VectorIndexMember) ([]byte, error) {
					return x.f.catalog.ReadVectorIndexVectorSet(ctx, x.f.blobs, member)
				},
			})
			require.NoError(t, err)
			spaces, err := x.f.catalog.ListVectorIndexSpaces(ctx)
			require.NoError(t, err)
			published, err := index.Rebuild(ctx, spaces[0])
			require.NoError(t, err)
			view, err := x.f.catalog.OpenVectorIndexView(ctx, published)
			require.NoError(t, err)
			// Derive expected exactness independently from the fixture backend
			// (SQLite holds exact float32 vectors; PostgreSQL stores halfvec,
			// so face matching reads canonical payloads there).
			require.Equal(t, x.expectExactVectors, view.ExactVectors(), "backend exact-vector capability")
			if scenario == "indexed exactness" {
				reader.opens = 0
				indexed, _, err := x.f.catalog.PeopleByDisplayName(ctx, "", "", "", 24, false, options)
				require.NoError(t, err)
				require.Equal(t, people, indexed, "the index preserves exact ordering and continuation")
				if x.expectExactVectors {
					require.Zero(t, reader.opens, "all current rows are in the built SQLite index")
				} else {
					require.Equal(t, 4, reader.opens, "PostgreSQL reads canonical vector payloads instead of half-precision index rows")
				}
				return
			}
			late := x.f.addPhoto(t, "late-named.jpg", 705)
			lateFace, _, err := x.f.catalog.CreatePhotoFace(ctx, late, uuid.New().String(), document.FaceBox{Y: .8, Width: .2, Height: .2}, "")
			require.NoError(t, err)
			x.worker.reconcileAt = time.Time{}
			_, err = x.worker.ScanOnce(ctx)
			require.NoError(t, err)
			newPerson, err := x.f.catalog.CreatePerson(ctx, "Aaron", "operator")
			require.NoError(t, err)
			_, err = x.f.catalog.DecidePhotoFace(ctx, late, photostore.PhotoFaceDecisionRequest{Action: "name", FaceID: lateFace.FaceID, Revision: 1, PersonID: newPerson.PersonID})
			require.NoError(t, err)
			reader.opens = 0
			current, _, err := x.f.catalog.PeopleByDisplayName(ctx, "", "", "", 24, false, options)
			require.NoError(t, err)
			require.Equal(t, newPerson.PersonID, current[0].PersonID, "the unindexed named face contributes immediately")
			if x.expectExactVectors {
				require.Equal(t, 1, reader.opens, "only the photo missing from the SQLite index reads its file")
			} else {
				require.Equal(t, 5, reader.opens, "PostgreSQL reads all canonical vector payloads including the newly named photo")
			}
		})
	}
}

func TestVisibleFaceSuggestionUsesVisibleNamedEvidence(t *testing.T) {
	t.Parallel()
	checkVisibleFaceSuggestionUsesVisibleNamedEvidence(t, newFaceEmbeddingFixture)
}

func checkVisibleFaceSuggestionUsesVisibleNamedEvidence(t *testing.T, open faceEmbeddingFixtureFactory) {
	t.Helper()
	for _, change := range []string{"already_hidden", "target_becomes_visible", "references_become_hidden"} {
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			x := open(t, false)
			x.matchAll = true
			x.vectorForBox = func(box embedclient.FaceBox) []float32 {
				values := make([]float32, 512)
				values[0] = 1
				if box.Y > .5 {
					values[0] = -1
				}
				return values
			}
			ctx := t.Context()
			person, err := x.f.catalog.CreatePerson(ctx, "Ada", "operator")
			require.NoError(t, err)
			_, err = x.f.catalog.DecidePhotoFace(ctx, x.inputs[0].ContentVersionID, photostore.PhotoFaceDecisionRequest{FaceID: x.inputs[0].FaceID, Revision: x.inputs[0].Revision, Action: "name", PersonID: person.PersonID})
			require.NoError(t, err)
			reference := x.f.addPhoto(t, "private-reference.jpg", 710)
			for _, left := range []float64{.1, .6} {
				_, _, err = x.f.catalog.CreatePhotoFace(ctx, reference, uuid.New().String(), document.FaceBox{X: left, Y: .6, Width: .2, Height: .2}, person.PersonID)
				require.NoError(t, err)
			}
			var hiddenQuery processingstore.PhotoFace
			if change == "already_hidden" {
				hiddenQuery, _, err = x.f.catalog.CreatePhotoFace(ctx, reference, uuid.New().String(), document.FaceBox{X: .4, Y: .6, Width: .2, Height: .2}, "")
				require.NoError(t, err)
			}
			target := x.f.addPhoto(t, "private-target.jpg", 711)
			face, _, err := x.f.catalog.CreatePhotoFace(ctx, target, uuid.New().String(), document.FaceBox{Y: .6, Width: .2, Height: .2}, "")
			require.NoError(t, err)
			x.enable(t)
			_, err = x.worker.ScanOnce(ctx)
			require.NoError(t, err)
			require.NoError(t, x.f.catalog.SetupPhotoHidden(ctx, "synthetic-passcode"))

			if change != "references_become_hidden" {
				toHide := []string{reference}
				if change == "target_becomes_visible" {
					toHide = append(toHide, target)
				}
				for _, id := range toHide {
					v, err := x.f.catalog.ContentVersionByID(ctx, id)
					require.NoError(t, err)
					asset, err := x.f.catalog.PhotoAssetForNode(ctx, v.NodeID)
					require.NoError(t, err)
					_, err = x.f.catalog.SetPhotoAssetHidden(ctx, asset.ID, asset.Revision, true)
					require.NoError(t, err)
				}
			}
			require.NoError(t, x.service.rebuildFaceSuggestions(ctx, faceSuggestionComparisonBatch))
			token, _, err := x.f.catalog.UnlockPhotoHidden(ctx, "synthetic-passcode")
			require.NoError(t, err)
			unlocked := photostore.WithPhotoHiddenToken(ctx, token)
			full, _, err := x.f.catalog.FaceCandidates(unlocked, x.f.blobs, 24, 0)
			require.NoError(t, err)
			if change == "already_hidden" {
				face = hiddenQuery
				require.Len(t, full, 2)
			}
			var candidate photostore.FaceCandidate
			for _, c := range full {
				for _, f := range c.Faces {
					if f.FaceID == face.FaceID {
						candidate = c
					}
				}
			}
			require.NotEmpty(t, candidate.CandidateID)
			require.Equal(t, person.PersonID, candidate.SuggestedPersonID)
			if change != "already_hidden" {
				changed := reference
				if change == "target_becomes_visible" {
					changed = target
				}
				v, err := x.f.catalog.ContentVersionByID(unlocked, changed)
				require.NoError(t, err)
				asset, err := x.f.catalog.PhotoAssetForNode(unlocked, v.NodeID)
				require.NoError(t, err)
				_, err = x.f.catalog.SetPhotoAssetHidden(unlocked, asset.ID, asset.Revision, change == "references_become_hidden")
				require.NoError(t, err)
				require.NoError(t, x.service.rebuildFaceSuggestions(ctx, faceSuggestionComparisonBatch))
			}
			locked, total, err := x.f.catalog.FaceCandidates(ctx, x.f.blobs, 24, 0)
			require.NoError(t, err)
			require.EqualValues(t, 1, total)
			require.Len(t, locked, 1)
			require.Equal(t, x.inputs[1].FaceID, locked[0].Faces[0].FaceID)
			decisionModes := []bool{true}
			if change != "already_hidden" {
				decisionModes = append(decisionModes, false)
			}
			for _, faceOnly := range decisionModes {
				_, err = x.f.catalog.DecidePersonCandidate(ctx, x.f.blobs, peoplestore.CandidateDecision{CandidateID: candidate.CandidateID, ExpectedRevision: candidate.Revision, FaceOnly: faceOnly, Action: "reject"})
				require.ErrorIs(t, err, corestore.ErrNotFound)
			}
			restored, _, err := x.f.catalog.FaceCandidates(unlocked, x.f.blobs, 24, 0)
			require.NoError(t, err)
			found := false
			for _, c := range restored {
				if c.CandidateID == candidate.CandidateID {
					found = true
					require.Equal(t, candidate.Revision, c.Revision)
				}
			}
			require.True(t, found)
			if change == "already_hidden" {
				require.True(t, candidate.Faces[0].Hidden)
				return
			}
			if change == "target_becomes_visible" {
				_, err = x.f.catalog.DecidePersonCandidate(ctx, x.f.blobs, peoplestore.CandidateDecision{CandidateID: locked[0].CandidateID, ExpectedRevision: locked[0].Revision, FaceOnly: true, Action: "link", PersonID: person.PersonID})
				require.NoError(t, err, "currently visible evidence must still authorize confirmation")
				return
			}
			referenceVersion, err := x.f.catalog.ContentVersionByID(unlocked, reference)
			require.NoError(t, err)
			referenceAsset, err := x.f.catalog.PhotoAssetForNode(unlocked, referenceVersion.NodeID)
			require.NoError(t, err)
			_, err = x.f.catalog.SetPhotoAssetHidden(unlocked, referenceAsset.ID, referenceAsset.Revision, false)
			require.NoError(t, err)
			spareVersion := x.f.addPhoto(t, "unrelated-private.jpg", 712)
			spare, err := x.f.catalog.ContentVersionByID(ctx, spareVersion)
			require.NoError(t, err)
			spareAsset, err := x.f.catalog.PhotoAssetForNode(ctx, spare.NodeID)
			require.NoError(t, err)
			_, err = x.f.catalog.SetPhotoAssetHidden(ctx, spareAsset.ID, spareAsset.Revision, true)
			require.NoError(t, err)
			visibleAgain, _, err := x.f.catalog.FaceCandidates(ctx, x.f.blobs, 24, 0)
			require.NoError(t, err)
			found = false
			for _, c := range visibleAgain {
				if c.CandidateID == candidate.CandidateID {
					found = true
				}
			}
			require.True(t, found, "unhiding references restores their current match")
			snapshot, err := x.f.catalog.FaceMatchingInputs(ctx)
			require.NoError(t, err)
			removed := false
			for _, item := range snapshot.Sets {
				if item.Set.ContentVersionID == reference {
					require.NoError(t, x.f.blobs.Remove(item.Set.VectorSet.PayloadBlobHash))
					removed = true
				}
			}
			require.True(t, removed)
			incomplete, total, err := x.f.catalog.FaceCandidates(ctx, x.f.blobs, 24, 0)
			require.NoError(t, err)
			require.Empty(t, incomplete)
			require.Zero(t, total, "partial visible references cannot authorize a different centroid")
		})
	}
}

func TestVisibleUnnamedGroupSurvivesHiddenMatch(t *testing.T) {
	t.Parallel()
	checkVisibleUnnamedGroupSurvivesHiddenMatch(t, newFaceEmbeddingFixture)
}

func checkVisibleUnnamedGroupSurvivesHiddenMatch(t *testing.T, open faceEmbeddingFixtureFactory) {
	t.Helper()
	x := open(t, false)
	x.matchAll = true
	ctx := t.Context()
	visible := addMatchingPhotos(t, x, document.FaceBox{Width: .2, Height: .2})
	hiddenVersion := x.f.addPhoto(t, "private-match.jpg", 730)
	_, _, err := x.f.catalog.CreatePhotoFace(ctx, hiddenVersion, uuid.New().String(), document.FaceBox{Width: .2, Height: .2}, "")
	require.NoError(t, err)
	x.enable(t)
	count, err := x.worker.ScanOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, 4, count)
	version, err := x.f.catalog.ContentVersionByID(ctx, hiddenVersion)
	require.NoError(t, err)
	asset, err := x.f.catalog.PhotoAssetForNode(ctx, version.NodeID)
	require.NoError(t, err)
	require.NoError(t, x.f.catalog.SetupPhotoHidden(ctx, "synthetic-passcode"))
	_, err = x.f.catalog.SetPhotoAssetHidden(ctx, asset.ID, asset.Revision, true)
	require.NoError(t, err)
	require.NoError(t, x.service.rebuildFaceSuggestions(ctx, faceSuggestionComparisonBatch))
	page, total, err := x.f.catalog.FaceCandidates(ctx, x.f.blobs, 24, 0)
	require.NoError(t, err)
	require.EqualValues(t, 1, total)
	require.Len(t, page, 1)
	var versions []string
	for _, face := range page[0].Faces {
		versions = append(versions, face.ContentVersionID)
	}
	require.ElementsMatch(t, append(visible, x.f.node.CurrentVersionID, x.f.node.CurrentVersionID), versions)
}

func TestFaceSetupDisclosesScopeAndRequiresCurrentConsent(t *testing.T) {
	t.Parallel()
	checkFaceSetupDisclosesScopeAndRequiresCurrentConsent(t, newFaceEmbeddingFixture)
}

func checkFaceSetupDisclosesScopeAndRequiresCurrentConsent(t *testing.T, open faceEmbeddingFixtureFactory) {
	t.Helper()
	x := open(t, false)
	starts := 0
	setup := FaceSetup{Service: x.service, Startup: func(context.Context, bool, int64) error {
		starts++
		return nil
	}}
	reviewed, err := setup.Plan(t.Context())
	require.NoError(t, err)
	require.Contains(t, reviewed.Scope, "throughout this vault")
	require.Contains(t, reviewed.Scope, "Hidden")
	n, err := x.worker.ScanOnce(t.Context())
	require.NoError(t, err)
	require.Zero(t, n)
	require.Zero(t, x.calls)
	_, err = setup.Apply(t.Context(), "stale", true, 0)
	require.ErrorIs(t, err, ErrPlanChanged)
	require.Zero(t, starts, "a stale plan must not start the runtime")
	x.worker.reconcileAt = time.Time{}
	n, err = x.worker.ScanOnce(t.Context())
	require.NoError(t, err)
	require.Zero(t, n)
	require.Zero(t, x.calls)
	_, err = setup.Apply(t.Context(), reviewed.Fingerprint, false, 0)
	require.NoError(t, err)
	require.Equal(t, 1, starts)
	x.worker.reconcileAt = time.Time{}
	n, err = x.worker.ScanOnce(t.Context())
	require.NoError(t, err)
	require.Equal(t, 1, n)
	require.Equal(t, 1, x.calls)
}

func TestCaptureVectorIndexSourceRechecksFaces(t *testing.T) {
	t.Parallel()
	checkCaptureVectorIndexSourceRechecksFaces(t, newFaceEmbeddingFixture)
}

func checkCaptureVectorIndexSourceRechecksFaces(t *testing.T, open faceEmbeddingFixtureFactory) {
	t.Helper()
	x := open(t, false)
	x.enable(t)
	require.Equal(t, 1, mustScanOnce(t, x.worker))
	ctx, s := t.Context(), x.f.catalog
	spaces, err := s.ListVectorIndexSpaces(ctx)
	require.NoError(t, err)
	require.Len(t, spaces, 1)
	source, err := s.CaptureVectorIndexSource(ctx, spaces[0])
	require.NoError(t, err)
	require.Len(t, source.Members, 1)
	checksum := func() error {
		return s.WithReadTx(ctx, func(tx *sql.Tx) error {
			_, err := s.VectorIndexSourceChecksumTx(ctx, tx, spaces[0])
			return err
		})
	}
	require.NoError(t, checksum())
	_, _, err = s.CreatePhotoFace(ctx, x.f.node.CurrentVersionID, uuid.New().String(), document.FaceBox{X: .1, Y: .6, Width: .2, Height: .2}, "")
	require.NoError(t, err)
	_, err = s.CaptureVectorIndexSource(ctx, spaces[0])
	require.ErrorIs(t, err, corestore.ErrNotFound)
	require.ErrorIs(t, checksum(), corestore.ErrNotFound)
}

func TestFaceMatchingInputsRejectTrashedPhoto(t *testing.T) {
	t.Parallel()
	checkFaceMatchingInputsRejectTrashedPhoto(t, newFaceEmbeddingFixture)
}

func checkFaceMatchingInputsRejectTrashedPhoto(t *testing.T, open faceEmbeddingFixtureFactory) {
	t.Helper()
	x := open(t, false)
	ctx := t.Context()
	x.enable(t)
	_, err := x.worker.ScanOnce(ctx)
	require.NoError(t, err)
	before, err := x.f.catalog.FaceMatchingInputs(ctx)
	require.NoError(t, err)
	require.Len(t, before.Sets, 1)
	set := before.Sets[0].Set
	head := processingstore.EmbeddingHeadRecord{
		FencingToken: 2, Key: processingstore.EmbeddingHeadKey{ContentVersionID: set.ContentVersionID, BindingID: set.BindingID, InputKind: set.InputKind},
		SetID: set.ID, VectorSpaceID: set.VectorSpace.ID, ProcessingProfileFingerprint: set.ProcessingProfileFingerprint, PublishedAt: set.CreatedAt,
	}
	require.NoError(t, x.f.catalog.PublishEmbeddingHead(ctx, head))
	_, _, err = x.f.catalog.Trash(ctx, x.f.node.ID, corestore.UnconditionalRev)
	require.NoError(t, err)
	after, err := x.f.catalog.FaceMatchingInputs(ctx)
	require.NoError(t, err)
	require.Empty(t, after.Sets, "trashed faces must stop contributing to suggestions")
	require.ErrorIs(t, x.f.catalog.ReplaceFaceSuggestions(ctx, before, nil), corestore.ErrStaleRevision)
	require.ErrorIs(t, x.f.catalog.PublishEmbeddingHead(ctx, head), processingstore.ErrEmbeddingAuthorityStale)
}

func TestFaceMatchingInputsFenceRepairedPhoto(t *testing.T) {
	t.Parallel()
	checkFaceMatchingInputsFenceRepairedPhoto(t, newFaceEmbeddingFixture)
}

func checkFaceMatchingInputsFenceRepairedPhoto(t *testing.T, open faceEmbeddingFixtureFactory) {
	t.Helper()
	x := open(t, false)
	ctx := t.Context()
	x.enable(t)
	_, err := x.worker.ScanOnce(ctx)
	require.NoError(t, err)
	s := x.f.catalog
	before, err := s.FaceMatchingInputs(ctx)
	require.NoError(t, err)
	require.Len(t, before.Sets, 1)
	raw, err := s.CreateFile(ctx, s.RootID(), "capture.cr2", x.f.node.BlobHash, x.f.node.Size, "application/octet-stream")
	require.NoError(t, err)
	asset, err := s.PromotePhotoNode(ctx, raw.ID, nil, photostore.PhotoRoleRAW, "")
	require.NoError(t, err)
	original := x.f.asset
	_, err = s.DetachPhotoFile(ctx, original.ID, original.Revision, original.Files[0].ID, photostore.PhotoDetachOptions{})
	require.NoError(t, err)
	_, err = s.AttachPhotoFile(ctx, asset.ID, asset.Revision, x.f.node.ID, photostore.PhotoRoleImage, nil)
	require.NoError(t, err)
	after, err := s.FaceMatchingInputs(ctx)
	require.NoError(t, err)
	require.Len(t, after.Sets, 1)
	require.Equal(t, asset.ID, after.Sets[0].Faces[0].MatchingAssetID)
	require.NotEqual(t, before.Signature, after.Signature)
}

// Exercise the consumer read after reopening independently of writer triggers.
// The fixture publishes real face generations and payloads for all three readers.
func TestFaceMatchingInputsPreserveStoredAuthority(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, damage string
	}{
		{"missing preview", `DELETE FROM visual_preview_heads; DELETE FROM visual_preview_generations`},
		{"replaced preview", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			x := newFaceEmbeddingFixture(t, false)
			ctx := t.Context()
			x.enable(t)
			_, err := x.worker.ScanOnce(ctx)
			require.NoError(t, err)
			before, err := x.f.catalog.FaceMatchingInputs(ctx)
			require.NoError(t, err)
			require.Len(t, before.Sets, 1)
			set := before.Sets[0].Set
			head := processingstore.EmbeddingHeadRecord{
				FencingToken: 2, Key: processingstore.EmbeddingHeadKey{ContentVersionID: set.ContentVersionID, BindingID: set.BindingID, InputKind: set.InputKind},
				SetID: set.ID, VectorSpaceID: set.VectorSpace.ID, ProcessingProfileFingerprint: set.ProcessingProfileFingerprint, PublishedAt: set.CreatedAt,
			}
			require.NoError(t, x.f.catalog.PublishEmbeddingHead(ctx, head), "the publication token is valid before the source changes")
			db, err := corestore.DefaultSQLiteDriver().Open(x.f.databasePath, docsqlite.OpenOptions{Access: docsqlite.ReadWriteExisting, TransactionMode: docsqlite.Immediate})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			switch tc.name {
			case "replaced preview":
				// Regenerate the purged preview while retaining the earlier face vectors.
				_, err = db.ExecContext(ctx, `DELETE FROM visual_preview_heads; DELETE FROM visual_preview_generations`)
				require.NoError(t, err)
				written, err := x.f.blobs.WriteDetailedContext(ctx, bytes.NewReader(mediatest.JPEG(8, 8, color.Black)))
				require.NoError(t, err)
				canonical, _, err := document.MarshalVisualPreviewV1(document.VisualPreviewV1{
					ContractVersion: document.VisualPreviewContractV1, SourceSHA256: x.f.written.Hash,
					Recipe: x.f.recipe, State: document.VisualPreviewReady,
					Output: &document.VisualPreviewOutputV1{BlobSHA256: written.Hash, Size: written.Size, MediaType: "image/jpeg", Width: 8, Height: 8},
				})
				require.NoError(t, err)
				_, err = x.f.catalog.PublishVisualPreviewGeneration(ctx, x.f.node.CurrentVersionID, canonical, new(processingBlobPhysical(t, written)))
				require.NoError(t, err)
			default:
				for statement := range strings.SplitSeq(tc.damage, ";") {
					_, err = db.ExecContext(ctx, statement)
					require.NoError(t, err)
				}
			}
			reopened, err := store.Open(ctx, x.f.databasePath)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, reopened.Close()) })
			after, err := reopened.FaceMatchingInputs(ctx)
			require.NoError(t, err)
			assert.Empty(t, after.Sets, "fenced or missing authority must stop contributing")
			require.ErrorIs(t, reopened.ReplaceFaceSuggestions(ctx, before, nil), corestore.ErrStaleRevision, "the captured suggestion pass must fence the same changed authority")
			err = reopened.PublishEmbeddingHead(ctx, head)
			require.ErrorIs(t, err, processingstore.ErrEmbeddingAuthorityStale, "publication must fence the same stale face or preview evidence")
		})
	}
}

// A catalog retained by a newer binary can contain authority this reader does not support.
func TestFaceMatchingReadersRejectFutureContracts(t *testing.T) {
	t.Parallel()
	for _, table := range []string{"embedding_vector_sets", "embedding_vector_spaces"} {
		t.Run(table, func(t *testing.T) {
			t.Parallel()
			x := newFaceEmbeddingFixture(t, false)
			ctx := t.Context()
			x.enable(t)
			_, err := x.worker.ScanOnce(ctx)
			require.NoError(t, err)

			person, err := x.f.catalog.CreatePerson(ctx, "Ada", "operator")
			require.NoError(t, err)
			_, err = x.f.catalog.DecidePhotoFace(ctx, x.inputs[0].ContentVersionID, photostore.PhotoFaceDecisionRequest{FaceID: x.inputs[0].FaceID, Revision: x.inputs[0].Revision, Action: "name", PersonID: person.PersonID})
			require.NoError(t, err)
			candidate, err := photostore.NewFaceCandidate([]photostore.FaceSuggestionFace{{PhotoFace: x.inputs[1]}}, person.PersonID, person.DisplayName)
			require.NoError(t, err)
			captured, err := x.f.catalog.FaceMatchingInputs(ctx)
			require.NoError(t, err)
			require.NoError(t, x.f.catalog.ReplaceFaceSuggestions(ctx, captured, []photostore.PersonMatchCandidate{candidate}))
			retained, _, err := x.f.catalog.PersonCandidates(ctx, "open", 24, 0)
			require.NoError(t, err)
			require.Len(t, retained, 1)
			hiddenVersion := x.f.addPhoto(t, "unrelated-hidden.jpg", 713)
			hiddenNode, err := x.f.catalog.ContentVersionByID(ctx, hiddenVersion)
			require.NoError(t, err)
			asset, err := x.f.catalog.PhotoAssetForNode(ctx, hiddenNode.NodeID)
			require.NoError(t, err)
			require.NoError(t, x.f.catalog.SetupPhotoHidden(ctx, "synthetic-passcode"))
			_, err = x.f.catalog.SetPhotoAssetHidden(ctx, asset.ID, asset.Revision, true)
			require.NoError(t, err)
			db, err := corestore.DefaultSQLiteDriver().Open(x.f.databasePath, docsqlite.OpenOptions{Access: docsqlite.ReadWriteExisting, TransactionMode: docsqlite.Immediate})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			// Model a downgrade fixture without allowing immutable authority writes in production.
			_, err = db.ExecContext(ctx, "DROP TRIGGER "+table+"_immutable_update")
			require.NoError(t, err)
			_, err = db.ExecContext(ctx, "UPDATE "+table+" SET contract_version='review-future/v99'")
			require.NoError(t, err)
			reopened, err := store.Open(ctx, x.f.databasePath)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, reopened.Close()) })
			contractError := "embedding vector-set contract version is unsupported"
			if table == "embedding_vector_spaces" {
				contractError = "embedding vector-space contract version is unsupported"
			}
			_, _, err = reopened.PeopleByDisplayName(ctx, "", "", "", 24, false, peoplestore.PeopleSearchOptions{FaceID: x.inputs[0].FaceID, FaceReader: x.f.blobs, RecentFirst: true})
			require.ErrorContains(t, err, contractError)
			require.ErrorContains(t, x.service.rebuildFaceSuggestions(ctx, faceSuggestionComparisonBatch), contractError)
			_, _, err = reopened.FaceCandidates(ctx, x.f.blobs, 24, 0)
			require.ErrorContains(t, err, contractError)
			_, err = reopened.DecidePersonCandidate(ctx, x.f.blobs, peoplestore.CandidateDecision{CandidateID: retained[0].CandidateID, ExpectedRevision: retained[0].Revision, Action: "reject", FaceOnly: true})
			require.ErrorContains(t, err, contractError)
		})
	}
}

func TestFaceRankingContinuationRejectsChangedCentroids(t *testing.T) {
	t.Parallel()
	checkFaceRankingContinuationRejectsChangedCentroids(t, newFaceEmbeddingFixture)
}

func checkFaceRankingContinuationRejectsChangedCentroids(t *testing.T, open faceEmbeddingFixtureFactory) {
	t.Helper()
	x := open(t, false)
	x.matchAll = true
	ctx := t.Context()
	ada, err := x.f.catalog.CreatePerson(ctx, "Ada", "operator")
	require.NoError(t, err)
	beth, err := x.f.catalog.CreatePerson(ctx, "Beth", "operator")
	require.NoError(t, err)
	cara, err := x.f.catalog.CreatePerson(ctx, "Cara", "operator")
	require.NoError(t, err)
	version := x.f.addPhoto(t, "ranking-evidence.jpg", 720)
	var moving processingstore.PhotoFace
	for i, person := range []string{ada.PersonID, ada.PersonID, beth.PersonID, cara.PersonID} {
		face, _, err := x.f.catalog.CreatePhotoFace(ctx, version, uuid.New().String(), document.FaceBox{X: .1 + float64(i)*.2, Y: .6, Width: .1, Height: .1}, person)
		require.NoError(t, err)
		if i == 0 {
			moving = face
		}
	}
	x.vectorForBox = func(box embedclient.FaceBox) []float32 {
		angle := 0.0
		if box.Y > .5 {
			switch {
			case box.X < .2:
				angle = 0
			case box.X < .4:
				angle = 2.4
			case box.X < .6:
				angle = 1.7
			default:
				angle = 2.8
			}
		}
		values := make([]float32, 512)
		values[0], values[1] = float32(math.Cos(angle)), float32(math.Sin(angle))
		return values
	}
	x.enable(t)
	_, err = x.worker.ScanOnce(ctx)
	require.NoError(t, err)
	options := peoplestore.PeopleSearchOptions{FaceID: x.inputs[0].FaceID, FaceReader: x.f.blobs, RecentFirst: true}
	first, _, err := x.f.catalog.PeopleByDisplayName(ctx, "", "", "", 2, false, options)
	require.NoError(t, err)
	require.Len(t, first, 2)
	require.Equal(t, "Ada", first[0].DisplayName)
	require.Equal(t, "Beth", first[1].DisplayName)
	_, err = x.f.catalog.DecidePhotoFace(ctx, version, photostore.PhotoFaceDecisionRequest{FaceID: moving.FaceID, Revision: moving.Revision, Action: "name", PersonID: cara.PersonID})
	require.NoError(t, err)
	fresh, _, err := x.f.catalog.PeopleByDisplayName(ctx, "", "", "", 24, false, options)
	require.NoError(t, err)
	require.Len(t, fresh, 3)
	require.Equal(t, "Cara", fresh[0].DisplayName)
	require.Equal(t, "Beth", fresh[1].DisplayName)
	require.Equal(t, "Ada", fresh[2].DisplayName)
	options.AfterRecent = first[1].RecentRank
	_, _, err = x.f.catalog.PeopleByDisplayName(ctx, "", first[1].DisplayNameFolded, first[1].PersonID, 2, false, options)
	require.ErrorIs(t, err, corestore.ErrStaleRevision, "changed centroids must invalidate continuation instead of repeating Ada and omitting Cara")
}
func TestFaceSuggestionSurvivesOtherPersonRejectionWithHiddenLocked(t *testing.T) {
	t.Parallel()
	checkFaceSuggestionSurvivesOtherPersonRejectionWithHiddenLocked(t, newFaceEmbeddingFixture)
}

func checkFaceSuggestionSurvivesOtherPersonRejectionWithHiddenLocked(t *testing.T, open faceEmbeddingFixtureFactory) {
	t.Helper()
	x := open(t, false)
	x.matchAll = true
	ctx := t.Context()
	ada, err := x.f.catalog.CreatePerson(ctx, "Ada", "operator")
	require.NoError(t, err)
	beth, err := x.f.catalog.CreatePerson(ctx, "Beth", "operator")
	require.NoError(t, err)
	_, err = x.f.catalog.DecidePhotoFace(ctx, x.inputs[0].ContentVersionID, photostore.PhotoFaceDecisionRequest{FaceID: x.inputs[0].FaceID, Revision: x.inputs[0].Revision, Action: "name", PersonID: ada.PersonID})
	require.NoError(t, err)
	hidden := x.f.addPhoto(t, "hidden.jpg", 713)
	version, err := x.f.catalog.ContentVersionByID(ctx, hidden)
	require.NoError(t, err)
	asset, err := x.f.catalog.PhotoAssetForNode(ctx, version.NodeID)
	require.NoError(t, err)
	require.NoError(t, x.f.catalog.SetupPhotoHidden(ctx, "synthetic-passcode"))
	_, err = x.f.catalog.SetPhotoAssetHidden(ctx, asset.ID, asset.Revision, true)
	require.NoError(t, err)
	x.enable(t)
	_, err = x.worker.ScanOnce(ctx)
	require.NoError(t, err)
	require.NoError(t, x.service.rebuildFaceSuggestions(ctx, faceSuggestionComparisonBatch))
	before, _, err := x.f.catalog.FaceCandidates(ctx, x.f.blobs, 24, 0)
	require.NoError(t, err)
	require.Len(t, before, 1)
	require.Equal(t, ada.PersonID, before[0].SuggestedPersonID)
	require.Len(t, before[0].Faces, 1)
	require.Equal(t, x.inputs[1].FaceID, before[0].Faces[0].FaceID)
	_, err = x.f.catalog.DecidePhotoFace(ctx, x.inputs[1].ContentVersionID, photostore.PhotoFaceDecisionRequest{FaceID: x.inputs[1].FaceID, Revision: x.inputs[1].Revision, Action: "reject", PersonID: beth.PersonID})
	require.NoError(t, err)
	after, _, err := x.f.catalog.FaceCandidates(ctx, x.f.blobs, 24, 0)
	require.NoError(t, err)
	require.Len(t, after, 1)
	require.Equal(t, before[0].CandidateID, after[0].CandidateID)
	require.Equal(t, ada.PersonID, after[0].SuggestedPersonID)
	require.Len(t, after[0].Faces, 1)
	require.Equal(t, x.inputs[1].FaceID, after[0].Faces[0].FaceID)
	_, err = x.f.catalog.DecidePersonCandidate(ctx, x.f.blobs, peoplestore.CandidateDecision{CandidateID: after[0].CandidateID, ExpectedRevision: after[0].Revision, FaceOnly: true, Action: "link", PersonID: ada.PersonID})
	require.NoError(t, err)
}
