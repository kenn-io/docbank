package storetest

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json/v2"
	"os"
	"strconv"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/kit/packstore"
)

type FaceCandidateGroupFixture struct {
	Node          corestore.Node
	First, Second processingstore.PhotoFace
	OtherNodes    []corestore.Node
	Faces         []photostore.FaceSuggestionFace
	Group         photostore.PersonMatchCandidate
}

func FaceCandidatePair(t *testing.T, s *store.Store) FaceCandidateGroupFixture {
	t.Helper()
	node, first := FaceForDecisionTest(t, s, "")
	second, _, err := s.CreatePhotoFace(t.Context(), node.CurrentVersionID, uuid.New().String(), document.FaceBox{X: .5, Width: .2, Height: .2}, "")
	require.NoError(t, err)
	return FaceCandidateGroupFixture{Node: node, First: first, Second: second, Faces: []photostore.FaceSuggestionFace{{PhotoFace: first}, {PhotoFace: second}}}
}

func FaceCandidateGroup(t *testing.T, s *store.Store) FaceCandidateGroupFixture {
	t.Helper()
	pair := FaceCandidatePair(t, s)
	var err error
	for _, name := range []string{"second.jpg", "third.jpg"} {
		other := BrowsePhotoNode(t, s, name, FakeHash("b2"), "image/jpeg")
		face, _, err := s.CreatePhotoFace(t.Context(), other.CurrentVersionID, uuid.New().String(), document.FaceBox{Width: .2, Height: .2}, "")
		require.NoError(t, err)
		pair.OtherNodes = append(pair.OtherNodes, other)
		pair.Faces = append(pair.Faces, photostore.FaceSuggestionFace{PhotoFace: face})
	}
	pair.Group, err = photostore.NewFaceCandidate(pair.Faces, "", "")
	require.NoError(t, err)
	return pair
}

func FaceMatchingSnapshot(t *testing.T, s *store.Store) photostore.FaceMatchingSnapshot {
	t.Helper()
	snapshot, err := s.FaceMatchingInputs(t.Context())
	require.NoError(t, err)
	return snapshot
}

type MemoryRenditionBlobReader map[string][]byte

func (m MemoryRenditionBlobReader) OpenStreamContext(_ context.Context, hash string) (packstore.VerifiedReadCloser, int64, error) {
	payload, ok := m[hash]
	if !ok {
		return nil, 0, os.ErrNotExist
	}
	return &VisualPreviewVerifiedReader{Reader: bytes.NewReader(payload)}, int64(len(payload)), nil
}

func SeedDecidePersonCandidateWithPublishedFaceIndex(t *testing.T, s *store.Store, reader processingstore.RenditionBlobReader) (photostore.FaceCandidate, MemoryRenditionBlobReader) {
	t.Helper()
	ctx := t.Context()
	s, _, profile, _ := SeedEmbeddingCatalog(t, s)
	storedBlobs := MemoryRenditionBlobReader{}

	person, err := s.CreatePerson(ctx, "Ada", "operator")
	require.NoError(t, err)
	require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
	hiddenNode := BrowsePhotoNode(t, s, "hidden-ref.jpg", FakeHash("c9"), "image/jpeg")
	hiddenAsset, err := s.PhotoAssetForNode(ctx, hiddenNode.ID)
	require.NoError(t, err)
	_, err = s.SetPhotoAssetHidden(ctx, hiddenAsset.ID, hiddenAsset.Revision, true)
	require.NoError(t, err)

	namedNode := BrowsePhotoNode(t, s, "named-ref.jpg", FakeHash("a1"), "image/jpeg")
	namedFace, _, err := s.CreatePhotoFace(ctx, namedNode.CurrentVersionID, uuid.New().String(), document.FaceBox{Width: .2, Height: .2}, person.PersonID)
	require.NoError(t, err)
	candNode := BrowsePhotoNode(t, s, "candidate.jpg", FakeHash("b2"), "image/jpeg")
	candFace, _, err := s.CreatePhotoFace(ctx, candNode.CurrentVersionID, uuid.New().String(), document.FaceBox{Width: .2, Height: .2}, "")
	require.NoError(t, err)

	// Publish real face embeddings for both visible photos and build a face
	// vector index so authorizedFaceCandidatesTx must open and read the face
	// index to authorize the named candidate without falling back to blobs.
	recipe, err := document.BuiltInVisualPreviewRecipe("grid")
	require.NoError(t, err)
	descriptor := EmbeddingCatalogDescriptor()
	descriptor.InputKinds = []document.EmbeddingInputKind{document.EmbeddingInputFace}
	descriptor, err = document.NewEmbeddingDescriptor(descriptor)
	require.NoError(t, err)
	var portable document.ProcessingProfileV1
	require.NoError(t, json.Unmarshal(profile.CanonicalProfile, &portable))
	const faceBindingID = "optional"
	for i := range portable.Embeddings {
		if portable.Embeddings[i].Name == faceBindingID {
			portable.Embeddings[i].InputKind = document.EmbeddingInputFace
			portable.Embeddings[i].Descriptor.Fingerprint = descriptor.Fingerprint
		}
	}
	canonicalProfile, fingerprints, err := document.CanonicalProfile(portable)
	require.NoError(t, err)
	profile.CanonicalProfile, profile.Fingerprint = canonicalProfile, fingerprints.Profile
	profile.RenditionRequestFingerprint = fingerprints.RenditionRequest
	profile.EvidenceLexicalFingerprint = fingerprints.EvidenceLexical
	profile.RetentionDisclosureFingerprint = fingerprints.RetentionDisclosure
	require.NoError(t, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		return processingstore.EnsureProcessingProfileTx(ctx, tx, profile, s.PostgresSchema != "")
	}))

	faceSpace := fingerprints.VectorSpace[faceBindingID]
	faceVectors := map[string][][]float32{}
	for i, item := range []struct {
		node corestore.Node
		face processingstore.PhotoFace
	}{{namedNode, namedFace}, {candNode, candFace}} {
		preview, err := s.PublishVisualPreview(ctx, item.node.CurrentVersionID,
			ReadyVisualPreviewWithRecipe(t, item.node.BlobHash, FakeHash(strconv.Itoa(10+i)), 9, recipe),
			&corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: 9})
		require.NoError(t, err)
		gen := processingstore.EmbeddingInputGenerationRecord{
			SourceVersionID:              item.node.CurrentVersionID,
			ProcessingProfileFingerprint: profile.Fingerprint,
			EvidenceFingerprint:          preview.Checksum,
			TokenizerFingerprint:         TestSHA256([]byte("face-tok")),
			ChunkPolicyFingerprint:       processingstore.FaceEmbeddingPolicyFingerprint(),
			FormatterFingerprint:         TestSHA256([]byte("face-fmt")),
			GenerationChecksum:           preview.Preview.Output.BlobSHA256,
			Inputs: []processingstore.EmbeddingInputReference{{
				ID:               item.face.FaceID,
				RenderedChecksum: processingstore.FaceEmbeddingChecksum(preview.Preview.Output.BlobSHA256, item.face),
			}},
			CreatedAt: EmbeddingCatalogTime,
		}
		gen.ID = processingstore.FaceEmbeddingGenerationID(gen, faceBindingID)
		vecSet, err := document.NewVectorSetV1(document.VectorSetV1Input{
			VectorSpaceFingerprint: faceSpace,
			Metric:                 descriptor.Metric,
			Normalization:          descriptor.Normalization,
			Dimension:              8,
			InputKeys:              []string{item.face.FaceID},
			InputChecksums:         []string{gen.Inputs[0].RenderedChecksum},
			Values:                 [][]float64{{1, 0, 0, 0, 0, 0, 0, 0}},
		})
		require.NoError(t, err)
		payload, setID, err := document.EncodeVectorSetV1(vecSet)
		require.NoError(t, err)
		payloadHash := TestSHA256(payload)
		storedBlobs[payloadHash] = payload
		require.NoError(t, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
			return s.EnsureBlobTx(ctx, tx, payloadHash, int64(len(payload)))
		}))
		record := processingstore.EmbeddingSetRecord{
			ID: TestSHA256([]byte("face-embed-set-" + item.face.FaceID)), VaultID: s.VaultID(),
			BindingID: faceBindingID, InputKind: document.EmbeddingInputFace,
			ContentVersionID: item.node.CurrentVersionID, ProcessingProfileFingerprint: profile.Fingerprint,
			EmbeddingInputFingerprint: fingerprints.EmbeddingInput[faceBindingID],
			VectorSpace: processingstore.EmbeddingVectorSpaceRecord{
				ID: faceSpace, ContractVersion: processingstore.EmbeddingVectorSpaceContractV1, Descriptor: descriptor,
			},
			InputGeneration: gen,
			VectorSet: processingstore.EmbeddingVectorSetRecord{
				ID: setID, ContractVersion: processingstore.EmbeddingVectorSetContractV1, VectorSpaceID: faceSpace,
				PayloadBlobHash: payloadHash, PayloadChecksum: setID, Payload: payload,
			},
			CreatedAt: EmbeddingCatalogTime,
		}
		require.NoError(t, s.StageEmbeddingSet(ctx, record))
		require.NoError(t, s.PublishEmbeddingHead(ctx, processingstore.EmbeddingHeadRecord{
			FencingToken: 1,
			Key:          processingstore.EmbeddingHeadKey{ContentVersionID: item.node.CurrentVersionID, BindingID: faceBindingID, InputKind: document.EmbeddingInputFace},
			SetID:        record.ID, VectorSpaceID: faceSpace,
			ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: EmbeddingCatalogTime,
		}))
		faceVectors[setID] = [][]float32{{1, 0, 0, 0, 0, 0, 0, 0}}
	}
	PublishVectorIndexForTest(t, s, faceSpace, time.Now().UTC(), VectorIndexPublish{Vectors: faceVectors})

	group, err := photostore.NewFaceCandidate([]photostore.FaceSuggestionFace{{PhotoFace: candFace}}, person.PersonID, person.DisplayName)
	require.NoError(t, err)
	require.NoError(t, s.ReplaceFaceSuggestions(ctx, FaceMatchingSnapshot(t, s), []photostore.PersonMatchCandidate{group}))
	if reader == nil {
		reader = storedBlobs
	}
	page, total, err := s.FaceCandidates(ctx, reader, 24, 0)
	require.NoError(t, err)
	require.EqualValues(t, 1, total)
	require.Len(t, page, 1)
	require.Equal(t, person.PersonID, page[0].SuggestedPersonID)
	return page[0], storedBlobs
}
