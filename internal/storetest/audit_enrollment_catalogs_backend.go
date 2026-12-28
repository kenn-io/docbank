package storetest

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/productionstore"
	"go.kenn.io/docbank/internal/store"
)

func RetainedMetadataCatalogSeeds() map[string]func(*testing.T) *store.Store {
	return map[string]func(*testing.T) *store.Store{
		"processing": func(t *testing.T) *store.Store {
			t.Helper()
			s := New(t)
			_, _, build := SeedProcessingMetadataCatalog(t, s)
			require.NoError(t, s.PutCurrentRenditionRoot(t.Context(), processingstore.CurrentRenditionRoot{
				ID: "retained-build", Kind: processingstore.RenditionRootRetention,
				TargetKind: processingstore.RenditionRootBuild, TargetID: build.ID,
				FencingToken: 1, RecordedAt: build.CompletedAt,
			}))
			return s
		},
		"embeddings": func(t *testing.T) *store.Store {
			t.Helper()
			s, version, profile, attachment := NewEmbeddingCatalogFixture(t)
			for _, input := range []struct {
				kind                processingstore.EmbeddingInputKind
				binding, attachment string
			}{
				{document.EmbeddingInputOriginalFile, "optional", ""},
				{document.EmbeddingInputRenditionChunk, "chunk", attachment},
			} {
				record := EmbeddingSetFixture(t.Context(), s, version, profile.Fingerprint, input.kind, input.binding, input.attachment)
				require.NoError(t, s.StageEmbeddingSet(t.Context(), record))
				require.NoError(t, s.PublishEmbeddingHead(t.Context(), processingstore.EmbeddingHeadRecord{
					FencingToken: 1, Key: processingstore.EmbeddingHeadKey{ContentVersionID: version, BindingID: input.binding, InputKind: input.kind},
					SetID: record.ID, VectorSpaceID: record.VectorSpace.ID, ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: EmbeddingCatalogTime,
				}))
			}
			return s
		},
		"pages and numbering": func(t *testing.T) *store.Store {
			t.Helper()
			s := New(t)
			snapshot, inputs := BatesFixture(t, s)
			namespace, err := s.EnsureBatesNamespace(t.Context(), "DOC", "", 6)
			require.NoError(t, err)
			_, err = s.ReserveBatesRange(t.Context(), BatesRequest(t, namespace, snapshot, inputs))
			require.NoError(t, err)
			return s
		},
		"received package": func(t *testing.T) *store.Store {
			t.Helper()
			s := New(t)
			SeedReceivedPackage(t, s, "collection")
			return s
		},
		"email and media": func(t *testing.T) *store.Store {
			t.Helper()
			s := New(t)
			email := NewEmailFixture(t, s, "message.eml")
			_, err := s.PublishEmailGeneration(t.Context(), email.Publication)
			require.NoError(t, err)
			_, err = s.RetainSuppliedMedia(t.Context(), SuppliedMediaPublicationFixture(t, s))
			require.NoError(t, err)
			return s
		},
		"mailbox": func(t *testing.T) *store.Store {
			t.Helper()
			s := New(t)
			request := productionstore.MailboxContainerRequest{ID: "synthetic-mailbox", Owner: "operator", SHA256: FakeHash("ac"), Size: 3, Format: "mbox"}
			_, err := s.BeginMailboxContainer(t.Context(), request)
			require.NoError(t, err)
			require.NoError(t, s.RecordRenditionBlob(t.Context(), request.SHA256, 3, corestore.BlobPhysical{Encoding: "raw", StoredBytes: 3, PackEligible: true, Created: true}))
			require.NoError(t, s.PutMailboxChunk(t.Context(), request.Owner, request.ID, productionstore.MailboxChunk{Index: 0, SHA256: request.SHA256, Size: 3}))
			_, err = s.SealMailboxContainer(t.Context(), request.Owner, request.ID, request.SHA256, 3)
			require.NoError(t, err)
			return s
		},
		"detected faces": func(t *testing.T) *store.Store {
			t.Helper()
			fixture := NewFaceDetectionTestFixture(t)
			require.NoError(t, fixture.Scan("b1",
				document.FaceObservation{
					Box:  document.FaceBox{X: .1, Y: .1, Width: .2, Height: .2},
					Roll: new(0.0), Facing: new(.9), EyesOpen: new(true), Smile: new(false),
				},
				document.FaceObservation{Box: document.FaceBox{X: .7, Y: .7, Width: .2, Height: .2}},
			))
			return fixture.S
		},
		"photo checkout": func(t *testing.T) *store.Store {
			t.Helper()
			s := New(t)
			asset := AlbumAsset(t, s, "photo.jpg")
			_, _, _, err := s.CreatePhotoCheckout(t.Context(), photostore.PhotoCheckoutSelection{AssetIDs: []string{asset.ID}}, "synthetic-checkout", "", 100)
			require.NoError(t, err)
			return s
		},
		"people": func(t *testing.T) *store.Store {
			t.Helper()
			s := New(t)
			file := MustFile(t, s, s.RootID(), "report.txt", FakeHash("a1"), 9, "text/plain")
			person := MustPerson(t, s, "Example Person", "operator")
			person, identity := AddTestPersonIdentity(t, s, person, "email", "person@example.test", "enrollment")
			operationID, err := corestore.NewUUIDv4()
			require.NoError(t, err)
			_, err = s.SplitPerson(t.Context(), peoplestore.PersonSplitRequest{
				PersonID: person.PersonID, OperationID: operationID, DisplayName: "Other Person",
				Revision: person.Revision, IdentityIDs: []string{identity.IdentityID},
			})
			require.NoError(t, err)
			_, err = s.SetCustodian(t.Context(), peoplestore.CustodianRequest{
				Scope:    peoplestore.CustodianScope{Kind: "document", NodeID: file.ID, ContentVersionID: file.CurrentVersionID},
				RawLabel: "Example Person", Rank: "primary", Basis: "operator_assigned", IfMatchRevision: 1,
			})
			require.NoError(t, err)
			return s
		},
	}
}
