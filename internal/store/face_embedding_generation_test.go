package store

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/processingstore"
)

func TestFaceEmbeddingIdentityLiteral(t *testing.T) {
	t.Parallel()
	face := processingstore.PhotoFace{FaceID: "00000000-0000-4000-8000-000000000001", Box: document.FaceBox{X: .125, Y: .25, Width: .5, Height: .375}}
	checksum := processingstore.FaceEmbeddingChecksum(fakeHash("a1"), face)
	require.Equal(t, "9a45296aeab1e7db9b7af51435d3a1b019bfcfae747c8ac0d29369038a56e5fd", checksum)
	generation := processingstore.EmbeddingInputGenerationRecord{SourceVersionID: "00000000-0000-4000-8000-000000000002", ProcessingProfileFingerprint: fakeHash("b2"), EvidenceFingerprint: fakeHash("c3"), GenerationChecksum: fakeHash("a1"), ChunkPolicyFingerprint: processingstore.FaceEmbeddingPolicyFingerprint(), Inputs: []processingstore.EmbeddingInputReference{{ID: face.FaceID, RenderedChecksum: checksum}}}
	generation.ID = processingstore.FaceEmbeddingGenerationID(generation, "face")
	require.Equal(t, "3903c30f51ca9eb9da1ad7ce9ce2b720329f0fca6981dc48ab4b08f965112629", generation.ID)
	require.NoError(t, processingstore.ValidateFaceEmbeddingGeneration(generation, "face"))
	unsupported := generation
	unsupported.ChunkPolicyFingerprint = fakeHash("unsupported-policy")
	unsupported.ID = processingstore.FaceEmbeddingGenerationID(unsupported, "face")
	require.EqualError(t, processingstore.ValidateFaceEmbeddingGeneration(unsupported, "face"), "invalid face generation identity")
	face.Box.X = .25
	require.NotEqual(t, checksum, processingstore.FaceEmbeddingChecksum(fakeHash("a1"), face))
	require.EqualError(t, processingstore.ValidateFaceEmbeddingGeneration(generation, "other-model"), "invalid face generation identity")
	generation.Inputs = append([]processingstore.EmbeddingInputReference{{ID: "00000000-0000-4000-8000-000000000003", RenderedChecksum: checksum}}, generation.Inputs...)
	generation.ID = processingstore.FaceEmbeddingGenerationID(generation, "face")
	require.EqualError(t, processingstore.ValidateFaceEmbeddingGeneration(generation, "face"), "face inputs must have sorted unique face IDs")
}

func TestFaceVectorSubsetMembership(t *testing.T) {
	t.Parallel()
	first := "00000000-0000-4000-8000-000000000001"
	second := "00000000-0000-4000-8000-000000000002"
	generation := processingstore.EmbeddingInputGenerationRecord{ChunkPolicyFingerprint: processingstore.FaceEmbeddingPolicyFingerprint(), Inputs: []processingstore.EmbeddingInputReference{{ID: first, RenderedChecksum: fakeHash("a1")}, {ID: second, RenderedChecksum: fakeHash("a1")}}}
	space := processingstore.EmbeddingVectorSpaceRecord{ID: fakeHash("b2"), Dimensions: 512}
	set := processingstore.EmbeddingVectorSetRecord{ContractVersion: processingstore.EmbeddingVectorSetContractV1, ID: fakeHash("c3"), PayloadChecksum: fakeHash("c3"), PayloadBlobHash: fakeHash("d4"), PayloadSize: 2048, VectorSpaceID: space.ID, Dimensions: 512, RowCount: 1, ManifestChecksum: "b7d17261f5a101b8d5cdcc80690adb98381aec32dd486df2b90adff7c28b9612", Rows: []processingstore.EmbeddingVectorRowRecord{{RowID: second, InputID: second, Dimensions: 512, Checksum: fakeHash("a1")}}}
	require.NoError(t, processingstore.ValidateEmbeddingVectorSet(set, space, generation))
	generation.Inputs = generation.Inputs[:1]
	require.EqualError(t, processingstore.ValidateEmbeddingVectorSet(set, space, generation), "embedding vector set contains an unexpected input row")
}
