package storetest

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/emailmime"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/kit/packstore"
)

const catalogEmailSource = "From: Sender <sender@example.test>\r\nSubject: Synthetic email\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=example\r\n\r\n--example\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nChosen synthetic body.\r\n--example\r\nContent-Type: application/octet-stream\r\nContent-Transfer-Encoding: base64\r\nContent-Disposition: attachment; filename=sample.bin\r\n\r\nAAECAw==\r\n--example--\r\n"

type EmailFixture struct {
	s           *store.Store
	blobs       *packstore.LooseStore
	Publication peoplestore.EmailPublication
	Bytes       map[string][]byte
}

func NewEmailFixture(t *testing.T, s *store.Store, name string) EmailFixture {
	t.Helper()
	return NewEmailSourceFixture(t, s, name, catalogEmailSource)
}

func NewEmailSourceFixture(t *testing.T, s *store.Store, name, raw string) EmailFixture {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	layout, err := packstore.NewLayout(filepath.Join(root, "blobs"), packstore.LayoutOptions{Staging: packstore.StagingStoreDirectory, StagingDir: "tmp"})
	require.NoError(t, err)
	bs, err := packstore.NewLooseStore(layout)
	require.NoError(t, err)
	f := EmailFixture{s: s, blobs: bs, Bytes: make(map[string][]byte)}
	source := []byte(raw)
	sum := sha256.Sum256(source)
	hash := hex.EncodeToString(sum[:])
	decoded, err := emailmime.Decode(t.Context(), hash, int64(len(source)), bytes.NewReader(source), root)
	require.NoError(t, err)
	defer func() { require.NoError(t, decoded.Close()) }()
	require.NoError(t, func() error {
		receipt, e := bs.Write(t.Context(), bytes.NewReader(source), packstore.WriteOptions{Durability: packstore.DurablePublication, Dedup: packstore.VerifyFullHash, MaxBytes: 128 << 20})
		if e != nil {
			return fmt.Errorf("staging synthetic email: %w", e)
		}
		enc := "raw"
		node, e := s.CreateFile(t.Context(), s.RootID(), name, hash, int64(len(source)), "message/rfc822", corestore.BlobPhysical{Encoding: enc, StoredBytes: receipt.StoredSize, Created: receipt.Created, PackEligible: true})
		if e != nil {
			return fmt.Errorf("staging synthetic email: %w", e)
		}
		f.Publication.ContentVersionID = node.CurrentVersionID
		for _, a := range decoded.Artifacts() {
			r, e := decoded.OpenArtifact(t.Context(), a.PartPath, string(a.Reference.Role))
			if e != nil {
				return fmt.Errorf("staging synthetic email: %w", e)
			}
			b, e := io.ReadAll(r)
			closeErr := r.Close()
			if e != nil {
				return fmt.Errorf("staging synthetic email: %w", e)
			}
			if closeErr != nil {
				return closeErr
			}
			wr, e := bs.Write(t.Context(), bytes.NewReader(b), packstore.WriteOptions{Durability: packstore.DurablePublication, Dedup: packstore.VerifyFullHash, MaxBytes: 128 << 20})
			if e != nil {
				return fmt.Errorf("staging synthetic email: %w", e)
			}
			require.Equal(t, a.Reference.SHA256, string(wr.Hash))
			require.Equal(t, a.Reference.Size, wr.Size)
			enc := "raw"
			if e = s.RecordRenditionBlob(t.Context(), string(wr.Hash), wr.Size, corestore.BlobPhysical{Encoding: enc, StoredBytes: wr.StoredSize, Created: wr.Created, PackEligible: true}); e != nil {
				return fmt.Errorf("staging synthetic email: %w", e)
			}
			f.Publication.Artifacts = append(f.Publication.Artifacts, photostore.EmailPartArtifactRecord{PartPath: a.PartPath, Role: string(a.Reference.Role), BlobSHA256: string(wr.Hash), Size: wr.Size})
			f.Bytes[string(wr.Hash)] = b
		}
		return nil
	}())
	f.Publication.CanonicalJSON, _, err = document.MarshalEmailV1(decoded.Evidence)
	require.NoError(t, err)
	return f
}

func StageEmailPDFFixture(t *testing.T, s *store.Store) processingstore.RenditionAttachmentRecord {
	t.Helper()
	f := NewEmailFixture(t, s, "message.eml")
	view, err := s.PublishEmailGeneration(t.Context(), f.Publication)
	require.NoError(t, err)
	profile := CatalogProcessingProfileWith(t, false, func(p *document.ProcessingProfileV1) {
		*p, err = document.EmailPDFProfile(document.EmailPDFBindingV1{GenerationID: view.Generation.ID, GenerationChecksum: view.Generation.Checksum,
			Recipe: document.EmailPDFRecipeV1{Contract: document.EmailPDFContract, RendererVersion: "synthetic-v1", RendererSHA256: FakeHash("a1"), WorkerSHA256: FakeHash("a2"), BubblewrapSHA256: FakeHash("a3"), FontsSHA256: FakeHash("a4"), Paper: "A4"}})
		require.NoError(t, err)
	})
	pdf := CatalogRenditionBuild(s, profile)
	pdf.ID, pdf.SourceSHA256, pdf.Completeness = FakeHash("b5"), view.Version.BlobHash, document.EvidenceDegradedProvenance
	pdf.Units, pdf.LexicalSegments = nil, nil
	pdf.CapturedArtifactPolicy = jsontext.Value(`{"roles":[{"max_count":1,"min_count":1,"role":"email_pdf"},{"max_count":1,"min_count":1,"role":"normalized_evidence"},{"max_count":1,"min_count":1,"role":"sanitized_markdown"}],"version":1}`)
	pdf.CapturedArtifactPolicyFingerprint = TestSHA256(pdf.CapturedArtifactPolicy)
	pdf.Artifacts = append(pdf.Artifacts, processingstore.RenditionArtifactRecord{ID: "artifact_" + FakeHash("23"), Role: string(document.EvidenceArtifactPDF), BlobHash: CatalogEvidenceBlobHash, Size: int64(len(CatalogBlobContents[CatalogEvidenceBlobHash])), Checksum: CatalogEvidenceBlobHash, State: processingstore.RenditionArtifactVerified})
	pdf.DeclaredArtifactCount = len(pdf.Artifacts)
	path, body := photostore.EmailSelectedBody(view.Evidence)
	require.NotNil(t, body)
	pdf.ProviderReceipt, err = json.Marshal(document.RenditionReceipt{ProviderID: document.EmailPDFContract, SourceSHA256: pdf.SourceSHA256, RenditionRequestFingerprint: profile.RenditionRequestFingerprint,
		EmailPDF: &document.EmailPDFOutputV1{BodyPath: *path, BodySHA256: body.SHA256, BodySize: body.Size, PDFSHA256: CatalogEvidenceBlobHash, PDFSize: int64(len(CatalogBlobContents[CatalogEvidenceBlobHash])), Pages: 1}})
	require.NoError(t, err)
	require.NoError(t, s.StageRenditionBuild(t.Context(), pdf))
	attachment := processingstore.RenditionAttachmentRecord{ID: FakeHash("b6"), VaultID: s.VaultID(), ContentVersionID: view.Version.ID, BuildID: pdf.ID, Profile: profile, AttachedAt: corestore.NowRFC3339()}
	return attachment
}
