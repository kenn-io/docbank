package store

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/emailmime"
	"go.kenn.io/kit/packstore"
)

const catalogEmailSource = "From: Sender <sender@example.test>\r\nSubject: Synthetic email\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=example\r\n\r\n--example\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nChosen synthetic body.\r\n--example\r\nContent-Type: application/octet-stream\r\nContent-Transfer-Encoding: base64\r\nContent-Disposition: attachment; filename=sample.bin\r\n\r\nAAECAw==\r\n--example--\r\n"

type emailFixture struct {
	s           *Store
	blobs       *packstore.LooseStore
	publication EmailPublication
	bytes       map[string][]byte
}

func newEmailFixture(tb testing.TB, s *Store, name string) emailFixture {
	tb.Helper()
	return newEmailSourceFixture(tb, s, name, catalogEmailSource)
}

func newEmailSourceFixture(tb testing.TB, s *Store, name, raw string) emailFixture {
	tb.Helper()
	root, err := filepath.EvalSymlinks(tb.TempDir())
	require.NoError(tb, err)
	layout, err := packstore.NewLayout(filepath.Join(root, "blobs"), packstore.LayoutOptions{Staging: packstore.StagingStoreDirectory, StagingDir: "tmp"})
	require.NoError(tb, err)
	bs, err := packstore.NewLooseStore(layout)
	require.NoError(tb, err)
	f := emailFixture{s: s, blobs: bs, bytes: make(map[string][]byte)}
	source := []byte(raw)
	sum := sha256.Sum256(source)
	hash := hex.EncodeToString(sum[:])
	decoded, err := emailmime.Decode(tb.Context(), hash, int64(len(source)), bytes.NewReader(source), root)
	require.NoError(tb, err)
	defer func() { require.NoError(tb, decoded.Close()) }()
	require.NoError(tb, func() error {
		receipt, e := bs.Write(tb.Context(), bytes.NewReader(source), packstore.WriteOptions{Durability: packstore.DurablePublication, Dedup: packstore.VerifyFullHash, MaxBytes: 128 << 20})
		if e != nil {
			return fmt.Errorf("staging synthetic email: %w", e)
		}
		enc := "raw"
		node, e := s.CreateFile(tb.Context(), s.RootID(), name, hash, int64(len(source)), "message/rfc822", BlobPhysical{Encoding: enc, StoredBytes: receipt.StoredSize, Created: receipt.Created, PackEligible: true})
		if e != nil {
			return fmt.Errorf("staging synthetic email: %w", e)
		}
		f.publication.ContentVersionID = node.CurrentVersionID
		for _, a := range decoded.Artifacts() {
			r, e := decoded.OpenArtifact(tb.Context(), a.PartPath, string(a.Reference.Role))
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
			wr, e := bs.Write(tb.Context(), bytes.NewReader(b), packstore.WriteOptions{Durability: packstore.DurablePublication, Dedup: packstore.VerifyFullHash, MaxBytes: 128 << 20})
			if e != nil {
				return fmt.Errorf("staging synthetic email: %w", e)
			}
			require.Equal(tb, a.Reference.SHA256, string(wr.Hash))
			require.Equal(tb, a.Reference.Size, wr.Size)
			enc := "raw"
			if e = s.RecordRenditionBlob(tb.Context(), string(wr.Hash), wr.Size, BlobPhysical{Encoding: enc, StoredBytes: wr.StoredSize, Created: wr.Created, PackEligible: true}); e != nil {
				return fmt.Errorf("staging synthetic email: %w", e)
			}
			f.publication.Artifacts = append(f.publication.Artifacts, EmailPartArtifactRecord{PartPath: a.PartPath, Role: string(a.Reference.Role), BlobSHA256: string(wr.Hash), Size: wr.Size})
			f.bytes[string(wr.Hash)] = b
		}
		return nil
	}())
	f.publication.CanonicalJSON, _, err = document.MarshalEmailV1(decoded.Evidence)
	require.NoError(tb, err)
	return f
}

func emailTableCounts(t *testing.T, s *Store) []int {
	t.Helper()
	var result []int
	for _, table := range []string{"email_generations", "email_part_artifacts", "email_attachments", "email_heads", "email_body_results", "rendition_blob_staging"} {
		var n int
		require.NoError(t, s.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM "+table).Scan(&n))
		result = append(result, n)
	}
	return result
}

func checkEmailPublicationSharesGenerationAndRetiresStaging(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	f := newEmailFixture(t, s, "first.eml")
	first, err := s.PublishEmailGeneration(t.Context(), f.publication)
	require.NoError(t, err)
	require.Equal(t, "pending", first.BodySearch.State)
	for hash := range f.bytes {
		var n int
		require.NoError(t, s.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM rendition_blob_staging WHERE blob_hash=$1", hash).Scan(&n))
		require.Zero(t, n)
	}
	node, err := s.CreateFile(t.Context(), s.RootID(), "second.eml", first.Version.BlobHash, first.Version.Size, "message/rfc822")
	require.NoError(t, err)
	p := f.publication
	p.ContentVersionID = node.CurrentVersionID
	second, err := s.PublishEmailGeneration(t.Context(), p)
	require.NoError(t, err)
	require.Equal(t, first.Generation.ID, second.Generation.ID)
	require.NotEqual(t, first.Attachment.ID, second.Attachment.ID)
	require.Equal(t, first.Version.ID, first.Attachment.ContentVersionID)
	require.Equal(t, second.Version.ID, second.Attachment.ContentVersionID)
	again, err := s.PublishEmailGeneration(t.Context(), f.publication)
	require.NoError(t, err)
	require.Equal(t, first.Attachment.AttachedAt, again.PublishedAt)
	unrelated, err := s.CreateFile(t.Context(), s.RootID(), "other.eml", fakeHash("a4"), 4, "message/rfc822")
	require.NoError(t, err)
	_, err = s.EmailMetadataGeneration(t.Context(), unrelated.CurrentVersionID, first.Generation.ID)
	require.ErrorIs(t, err, ErrNotFound)
	for _, a := range f.publication.Artifacts {
		r, err := s.EmailPart(t.Context(), first.Version.ID, first.Generation.ID, a.PartPath, a.Role)
		require.NoError(t, err)
		require.Equal(t, a.BlobSHA256, r.BlobSHA256)
		if a.PartPath == "1.2" {
			require.Equal(t, "sample.bin", r.Filename)
		}
	}
	checkRetentionMetadata(t, s)
}

func checkEmailSupersededBeforeBodyPublication(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	f := newEmailFixture(t, s, "message.eml")
	_, cursor, err := s.VaultChanges(t.Context(), "", 500)
	require.NoError(t, err)
	first, err := s.PublishEmailGeneration(t.Context(), f.publication)
	require.NoError(t, err)
	require.Equal(t, "pending", first.BodySearch.State)
	changed := first.Evidence
	changed.Recipe.GoVersion += "-different"
	next := f.publication
	next.CanonicalJSON, _, err = document.MarshalEmailV1(changed)
	require.NoError(t, err)
	selected, err := s.PublishEmailGeneration(t.Context(), next)
	require.NoError(t, err)
	require.Equal(t, "pending", selected.BodySearch.State)
	historical, err := s.EmailMetadataGeneration(t.Context(), first.Version.ID, first.Generation.ID)
	require.NoError(t, err)
	require.Equal(t, EmailBodySearch{State: "unavailable", Reason: new("superseded")}, historical.BodySearch)
	reselected, err := s.PublishEmailGeneration(t.Context(), f.publication)
	require.NoError(t, err)
	require.Equal(t, "pending", reselected.BodySearch.State)
	_, err = s.PublishEmailGeneration(t.Context(), f.publication)
	require.NoError(t, err)
	changes, _, err := s.VaultChanges(t.Context(), cursor, 500)
	require.NoError(t, err)
	require.Len(t, changes, 3, "initial selection, changed head, and reselection; retry is silent")
	for _, change := range changes {
		require.Equal(t, "processed", change.Kind)
		require.Equal(t, first.Version.NodeID, change.NodeID)
	}
}

func TestEmailPublicationRejectsInvalidAuthorityAtomically(t *testing.T) {
	t.Parallel()
	for _, tc := range []string{"canonical", "omitted", "extra", "role", "size", "source", "missing_blob"} {
		t.Run(tc, func(t *testing.T) {
			s := newTestStore(t)
			f := newEmailFixture(t, s, "source.eml")
			first, err := s.PublishEmailGeneration(t.Context(), f.publication)
			require.NoError(t, err)
			p := f.publication
			p.Artifacts = slices.Clone(p.Artifacts)
			p.CanonicalJSON = bytes.Clone(p.CanonicalJSON)
			switch tc {
			case "canonical":
				p.CanonicalJSON = append(p.CanonicalJSON, ' ')
			case "omitted":
				p.Artifacts = p.Artifacts[1:]
			case "extra":
				p.Artifacts = append(p.Artifacts, p.Artifacts[0])
			case "role":
				p.Artifacts[0].Role = "unknown"
			case "size":
				p.Artifacts[0].Size++
			case "source":
				n, e := s.CreateFile(t.Context(), s.RootID(), "wrong.eml", fakeHash("a5"), 5, "message/rfc822")
				require.NoError(t, e)
				p.ContentVersionID = n.CurrentVersionID
			case "missing_blob":
				_, err = s.db.ExecContext(t.Context(), "PRAGMA foreign_keys=OFF")
				require.NoError(t, err)
				_, err = s.db.ExecContext(t.Context(), "DELETE FROM blobs WHERE hash=?", p.Artifacts[0].BlobSHA256)
				require.NoError(t, err)
				_, err = s.db.ExecContext(t.Context(), "PRAGMA foreign_keys=ON")
				require.NoError(t, err)
			}
			before := emailTableCounts(t, s)
			_, err = s.PublishEmailGeneration(t.Context(), p)
			require.Error(t, err)
			require.Equal(t, before, emailTableCounts(t, s))
			var selected string
			require.NoError(t, s.db.QueryRowContext(t.Context(), "SELECT attachment_id FROM email_heads WHERE content_version_id=?", first.Version.ID).Scan(&selected))
			require.Equal(t, first.Attachment.ID, selected)
		})
	}
}

func TestEmailPublicationRollbackPreservesNewStagingAndOldHead(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	f := newEmailFixture(t, s, "source.eml")
	first, err := s.PublishEmailGeneration(t.Context(), f.publication)
	require.NoError(t, err)
	changed := first.Evidence
	changed.Recipe.GoVersion += "-different"
	p := f.publication
	p.CanonicalJSON, _, err = document.MarshalEmailV1(changed)
	require.NoError(t, err)
	for _, a := range p.Artifacts {
		require.NoError(t, s.RecordRenditionBlob(t.Context(), a.BlobSHA256, a.Size, BlobPhysical{Encoding: "raw", StoredBytes: a.Size, PackEligible: true, Created: true}))
	}
	before := emailTableCounts(t, s)
	_, err = s.db.ExecContext(t.Context(), `CREATE TRIGGER fail_email_head BEFORE UPDATE ON email_heads BEGIN SELECT RAISE(ABORT,'synthetic email head failure'); END`)
	require.NoError(t, err)
	_, err = s.PublishEmailGeneration(t.Context(), p)
	require.ErrorContains(t, err, "synthetic email head failure")
	require.Equal(t, before, emailTableCounts(t, s))
	got, err := s.EmailMetadata(t.Context(), first.Version.ID)
	require.NoError(t, err)
	require.Equal(t, first.Generation.ID, got.Generation.ID)
	_, err = s.db.ExecContext(t.Context(), `DROP TRIGGER fail_email_head`)
	require.NoError(t, err)
	_, err = s.PublishEmailGeneration(t.Context(), p)
	require.NoError(t, err)
	require.Zero(t, emailTableCounts(t, s)[5])
}

func checkEmailMissingStatesAndDeterministicRefusal(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	f := newEmailFixture(t, s, "pending.eml")
	v, err := s.EmailMetadata(t.Context(), f.publication.ContentVersionID)
	require.ErrorIs(t, err, ErrEmailPending)
	require.Equal(t, f.publication.ContentVersionID, v.Version.ID)
	n, err := s.CreateFile(t.Context(), s.RootID(), "unsupported.eml", fakeHash("a6"), 6, "application/octet-stream")
	require.NoError(t, err)
	v, err = s.EmailMetadata(t.Context(), n.CurrentVersionID)
	require.ErrorIs(t, err, ErrEmailNotSupported)
	require.Equal(t, n.CurrentVersionID, v.Version.ID)
	v, err = s.EmailMetadata(t.Context(), "missing")
	require.ErrorIs(t, err, ErrNotFound)
	require.Empty(t, v.Version.ID)
	n, err = s.CreateFile(t.Context(), s.RootID(), "oversize.eml", fakeHash("a7"), 128<<20+1, "message/rfc822")
	require.NoError(t, err)
	decoded, err := emailmime.Decode(t.Context(), n.BlobHash, n.Size, bytes.NewReader(nil), t.TempDir())
	require.NoError(t, err)
	defer func() { require.NoError(t, decoded.Close()) }()
	encoded, _, err := document.MarshalEmailV1(decoded.Evidence)
	require.NoError(t, err)
	v, err = s.PublishEmailGeneration(t.Context(), EmailPublication{ContentVersionID: n.CurrentVersionID, CanonicalJSON: encoded})
	require.NoError(t, err)
	require.Empty(t, v.Generation.Artifacts)
	require.Equal(t, document.EmailVerification("catalog_only"), v.Evidence.Source.Verification)
	_, err = s.EmailPart(t.Context(), n.CurrentVersionID, v.Generation.ID, "1", "raw_headers")
	require.ErrorIs(t, err, ErrEmailPartUnavailable)
	checkRetentionMetadata(t, s)
}

func checkEmailPDFAttachmentNotifiesOnce(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	seedRenditionCatalogVersions(t, s)
	attachment := stageEmailPDFFixture(t, s)
	_, cursor, err := s.VaultChanges(t.Context(), "", 500)
	require.NoError(t, err)
	for range 2 {
		require.NoError(t, publishAttachmentForTest(t, s, attachment))
	}
	receipt, err := s.EmailPDFReceipt(t.Context(), attachment.ContentVersionID, attachment.Profile.Fingerprint)
	require.NoError(t, err)
	require.Equal(t, attachment.ID, receipt.AttachmentID)
	require.Equal(t, attachment.ContentVersionID, receipt.Source.VersionID)
	require.Equal(t, catalogEvidenceBlobHash, receipt.Output.PDFSHA256)
	require.Equal(t, int64(1), receipt.Output.Pages)
	receipts, err := s.EmailPDFReceipts(t.Context(), attachment.ContentVersionID)
	require.NoError(t, err)
	require.Equal(t, []EmailPDFReceipt{receipt}, receipts)
	changes, _, err := s.VaultChanges(t.Context(), cursor, 500)
	require.NoError(t, err)
	require.Len(t, changes, 1)
	require.Equal(t, "processed", changes[0].Kind)
	require.Equal(t, receipt.Source.NodeID, changes[0].NodeID)
}

func stageEmailPDFFixture(t *testing.T, s *Store) RenditionAttachmentRecord {
	t.Helper()
	f := newEmailFixture(t, s, "message.eml")
	view, err := s.PublishEmailGeneration(t.Context(), f.publication)
	require.NoError(t, err)
	profile := catalogProcessingProfileWith(t, false, func(p *document.ProcessingProfileV1) {
		*p, err = document.EmailPDFProfile(document.EmailPDFBindingV1{GenerationID: view.Generation.ID, GenerationChecksum: view.Generation.Checksum,
			Recipe: document.EmailPDFRecipeV1{Contract: document.EmailPDFContract, RendererVersion: "synthetic-v1", RendererSHA256: fakeHash("a1"), WorkerSHA256: fakeHash("a2"), BubblewrapSHA256: fakeHash("a3"), FontsSHA256: fakeHash("a4"), Paper: "A4"}})
		require.NoError(t, err)
	})
	pdf := catalogRenditionBuild(s, profile)
	pdf.ID, pdf.SourceSHA256, pdf.Completeness = fakeHash("b5"), view.Version.BlobHash, document.EvidenceDegradedProvenance
	pdf.Units, pdf.LexicalSegments = nil, nil
	pdf.CapturedArtifactPolicy = jsontext.Value(`{"roles":[{"max_count":1,"min_count":1,"role":"email_pdf"},{"max_count":1,"min_count":1,"role":"normalized_evidence"},{"max_count":1,"min_count":1,"role":"sanitized_markdown"}],"version":1}`)
	pdf.CapturedArtifactPolicyFingerprint = testSHA256(pdf.CapturedArtifactPolicy)
	pdf.Artifacts = append(pdf.Artifacts, RenditionArtifactRecord{ID: "artifact_" + fakeHash("23"), Role: string(document.EvidenceArtifactPDF), BlobHash: catalogEvidenceBlobHash, Size: int64(len(catalogBlobContents[catalogEvidenceBlobHash])), Checksum: catalogEvidenceBlobHash, State: RenditionArtifactVerified})
	pdf.DeclaredArtifactCount = len(pdf.Artifacts)
	path, body := emailSelectedBody(view.Evidence)
	require.NotNil(t, body)
	pdf.ProviderReceipt, err = json.Marshal(document.RenditionReceipt{ProviderID: document.EmailPDFContract, SourceSHA256: pdf.SourceSHA256, RenditionRequestFingerprint: profile.RenditionRequestFingerprint,
		EmailPDF: &document.EmailPDFOutputV1{BodyPath: *path, BodySHA256: body.SHA256, BodySize: body.Size, PDFSHA256: catalogEvidenceBlobHash, PDFSize: int64(len(catalogBlobContents[catalogEvidenceBlobHash])), Pages: 1}})
	require.NoError(t, err)
	require.NoError(t, s.StageRenditionBuild(t.Context(), pdf))
	attachment := RenditionAttachmentRecord{ID: fakeHash("b6"), VaultID: s.VaultID(), ContentVersionID: view.Version.ID, BuildID: pdf.ID, Profile: profile, AttachedAt: nowRFC3339()}
	return attachment
}
