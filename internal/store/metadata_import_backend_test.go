package store_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/bundle"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/pgtest"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/productionstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/store/pgschema"
	"go.kenn.io/docbank/internal/storetest"
)

// metadataImportCatalogSeeds returns the stores whose metadata
// checkMetadataImportCatalogsPostgres imports, by subtest name.
func metadataImportCatalogSeeds() map[string]func(*testing.T) *store.Store {
	seeds := storetest.RetainedMetadataCatalogSeeds()
	seeds["NUL validity note"] = func(t *testing.T) *store.Store {
		t.Helper()
		s := storetest.New(t)
		seedNULValidityDeclarations(t, s)
		return s
	}
	seeds["NUL watch"] = func(t *testing.T) *store.Store {
		t.Helper()
		return seedNULWatch(t, storetest.New(t))
	}
	seeds["NUL package header"] = func(t *testing.T) *store.Store {
		t.Helper()
		return seedNULPackageHeader(t, storetest.New(t))
	}
	seeds["NUL preview"] = func(t *testing.T) *store.Store {
		t.Helper()
		return seedNULPreview(t, storetest.New(t))
	}
	seeds["NUL MIME"] = func(t *testing.T) *store.Store {
		t.Helper()
		return seedNULMIME(t, storetest.New(t))
	}
	seeds["NUL saved query"] = func(t *testing.T) *store.Store {
		t.Helper()
		return seedNULSavedQuery(t, storetest.New(t))
	}
	seeds["NUL snapshot"] = func(t *testing.T) *store.Store {
		t.Helper()
		return seedNULSnapshot(t, storetest.New(t))
	}
	seeds["NUL processing"] = func(t *testing.T) *store.Store {
		t.Helper()
		return seedNULProcessing(t, storetest.New(t))
	}
	seeds["NUL package labels"] = func(t *testing.T) *store.Store {
		t.Helper()
		return seedNULPackageLabels(t, storetest.New(t))
	}
	seeds["NUL mailbox state"] = func(t *testing.T) *store.Store {
		t.Helper()
		return seedNULMailbox(t, storetest.New(t))
	}
	seeds["NUL XMP receipt"] = func(t *testing.T) *store.Store {
		t.Helper()
		return seedNULXMP(t, storetest.New(t))
	}
	seeds["NUL media identities and inputs"] = func(t *testing.T) *store.Store {
		t.Helper()
		s := storetest.New(t)
		node := storetest.MustFile(t, s, s.RootID(), "recording.wav", storetest.FakeHash("d6"), 10, "audio/wav")
		sourceID := "source\x00id"
		_, err := s.RetainMediaReference(t.Context(), processingstore.MediaReferencePublicationRequest{Operation: processingstore.MediaOperation{ID: "00000000-0000-4000-8000-000000000801", Principal: "operator", Verb: "submit_remote_recording", SourceID: sourceID, RequestSHA256: storetest.FakeHash("d5")}, Provider: "url", OriginScope: "scope", IdentitySHA256: storetest.FakeHash("d4"), Outcome: "unsupported", Occurrence: processingstore.MediaOccurrenceInput{ID: "appearance\x00id", SourceID: sourceID, Principal: "operator", Ref: "ref", Revision: "1", Filename: "recording.wav", MessageJSON: "{}"}})
		require.NoError(t, err)
		require.NoError(t, s.PublishMediaSourceVersion(t.Context(), processingstore.MediaSourceVersionInput{ID: "version\x00id", SourceID: sourceID, ContentVersionID: node.CurrentVersionID, CaptureJSON: "{}", Revision: 1, BindOccurrenceIDs: []string{"appearance\x00id"}}))
		_, err = s.ImportMediaInputArtifact(t.Context(), processingstore.MediaInputArtifactRequest{Operation: processingstore.MediaOperation{ID: "00000000-0000-4000-8000-000000000802", Principal: "operator", Verb: "import_recording_artifact", SourceID: sourceID, RequestSHA256: storetest.FakeHash("d3")}, InputID: "input\x00id", OccurrenceID: "appearance\x00id", SourceVersionID: "version\x00id", VirtualPath: "/inputs/transcript.txt", MediaType: "text/plain", ByteLength: 12, Physical: corestore.BlobPhysical{Encoding: "raw", StoredBytes: 12, Created: true}, Kind: "transcript", Origin: "origin\x00value", Provider: "provider\x00value", Language: "language\x00value", InputSHA: storetest.FakeHash("d2")})
		require.NoError(t, err)
		return s
	}
	seeds["NUL archive identities"] = func(t *testing.T) *store.Store {
		t.Helper()
		s := storetest.New(t)
		require.NoError(t, s.RegisterMailboxArchive(t.Context(), productionstore.MailboxArchive{ID: "archive\x00id", Owner: "owner\x00id", Description: "description"}))
		email := storetest.NewEmailFixture(t, s, "archive.eml")
		source, err := photostore.EmailVersion(t.Context(), s.DB, email.Publication.ContentVersionID)
		require.NoError(t, err)
		run := storetest.MustIngestRun(t, s, "mailbox", "Synthetic archive")
		settings, err := (productionstore.MailboxSettings{DestinationID: s.RootID()}).Canonical()
		require.NoError(t, err)
		_, err = s.PublishMailboxTransfer(t.Context(), productionstore.MailboxTransferPublication{Owner: "owner\x00id", Run: run, Request: productionstore.MailboxTransferRequest{ArchiveID: "archive\x00id", Reference: "reference\x00original", SHA256: source.BlobHash, Size: source.Size, Settings: settings, DestinationID: s.RootID(), Name: "message.eml"}, Email: email.Publication})
		require.NoError(t, err)

		return s
	}
	seeds["NUL assertion note"] = func(t *testing.T) *store.Store {
		t.Helper()
		s := storetest.New(t)
		node, face := storetest.FaceForDecisionTest(t, s, "")
		person := storetest.MustPerson(t, s, "Candidate\x00Name", "operator")
		_, err := s.AssertDocumentPerson(t.Context(), photostore.PersonDocumentAssertion{ContentVersionID: node.CurrentVersionID, PersonID: person.PersonID, Role: "author", Action: "assert", Note: "note\x00evidence", Revision: 1})
		require.NoError(t, err)
		_, err = s.DecidePhotoFace(t.Context(), node.CurrentVersionID, photostore.PhotoFaceDecisionRequest{FaceID: face.FaceID, PersonID: person.PersonID, Action: "name", Revision: face.Revision})
		require.NoError(t, err)
		return s
	}
	seeds["NUL face receipt"] = func(t *testing.T) *store.Store {
		t.Helper()
		s := storetest.New(t)
		node := storetest.BrowsePhotoNode(t, s, "portrait.jpg", storetest.FakeHash("d9"), "image/jpeg")
		require.NoError(t, s.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
			return s.PublishFaceDetectionTx(t.Context(), tx, node.CurrentVersionID, storetest.FakeHash("d8"), document.FaceDetection{Faces: []document.FaceObservation{{Box: document.FaceBox{Width: .3, Height: .4}}}}, time.Now())
		}))
		faces, _, _, err := storetest.PhotoFacePersonNames(t.Context(), s, node.CurrentVersionID)
		require.NoError(t, err)
		require.Len(t, faces, 1)
		face := faces[0]
		raw, err := json.Marshal([]photostore.PersonCandidateOccurrence{{ContentVersionID: node.CurrentVersionID, Role: "depicted", EvidenceKind: "face", EvidenceID: face.FaceID}})
		require.NoError(t, err)
		candidate, err := photostore.NormalizePersonCandidate(photostore.PersonMatchCandidate{ActorKey: "face:" + face.FaceID, DisplayName: "Face\x00Name", Reason: photostore.PersonCandidateReasonFaceMatch, Evidence: raw})
		require.NoError(t, err)
		require.NoError(t, s.WithLogicalTx(t.Context(), func(tx *sql.Tx) error {
			_, retained, err := s.OpenPersonCandidate(t.Context(), tx, candidate)
			require.True(t, retained)
			return err
		}))
		_, err = s.DecidePhotoFace(t.Context(), node.CurrentVersionID, photostore.PhotoFaceDecisionRequest{FaceID: face.FaceID, Action: "dismiss", Revision: face.Revision})
		require.NoError(t, err)
		return s
	}
	seeds["NUL archive"] = func(t *testing.T) *store.Store {
		t.Helper()
		s := storetest.New(t)
		require.NoError(t, s.RegisterMailboxArchive(t.Context(), productionstore.MailboxArchive{ID: "archive", Owner: "operator", Description: "archive\x00description"}))
		return s
	}
	seeds["NUL photo facts"] = func(t *testing.T) *store.Store {
		t.Helper()
		s := storetest.New(t)
		node := storetest.BrowsePhotoNode(t, s, "camera.jpg", storetest.FakeHash("c7"), "image/jpeg")
		storetest.BrowsePhotoMetadata(t, s, node, "nul-photo", storetest.PhotoMetadataField("image.exif.camera_make", "image.exif", "Make", storetest.PhotoString("Camera\x00Make")), storetest.PhotoMetadataField("image.exif.lens_model", "image.exif", "LensModel", storetest.PhotoString("Lens\x00Model")))
		return s
	}
	seeds["NUL remote source"] = func(t *testing.T) *store.Store {
		t.Helper()
		s := storetest.New(t)
		source := storetest.FakeHash("c6")
		_, err := s.RetainMediaReference(t.Context(), processingstore.MediaReferencePublicationRequest{Operation: processingstore.MediaOperation{ID: "00000000-0000-4000-8000-000000000801", Principal: "operator", Verb: "submit_remote_recording", RequestSHA256: storetest.FakeHash("c5"), SourceID: source}, Provider: "url\x00provider", OriginScope: "scope\x00origin", IdentitySHA256: storetest.FakeHash("c4"), Outcome: "unsupported", Occurrence: processingstore.MediaOccurrenceInput{ID: "occurrence", SourceID: source, Principal: "operator", Ref: "ref", Revision: "1", Filename: "recording.wav", MessageJSON: "{}"}})
		require.NoError(t, err)
		return s
	}
	seeds["NUL source description"] = func(t *testing.T) *store.Store {
		t.Helper()
		s := storetest.New(t)
		run := storetest.MustIngestRun(t, s, "cli", "source\x00description \\u0000 café")
		_, err := s.IngestFileExact(t.Context(), run, s.RootID(), "nul.txt", storetest.FakeHash("b4"), 9, "text/plain", "opaque://report", "")
		require.NoError(t, err)
		plan, err := s.PreviewInitialAudit(t.Context(), s.RootID(), "cli", nil)
		require.NoError(t, err)
		_, err = s.EnableInitialAudit(t.Context(), plan)
		require.NoError(t, err)
		return s
	}
	for name, input := range map[string]corestore.ProvenanceAppendInput{
		"NUL source reference":   {SourceKind: "agent", SourceDescription: "supplied source", OriginalPath: "opaque://source\x00reference \\u0000 café"},
		"NUL caller source kind": {SourceKind: "agent\x00kind \\u0000 café", SourceDescription: "supplied source", OriginalPath: "opaque://source"},
	} {
		seeds[name] = func(t *testing.T) *store.Store {
			t.Helper()
			s := storetest.New(t)
			node := storetest.MustFile(t, s, s.RootID(), "nul.jpg", storetest.FakeHash("b5"), 9, "image/jpeg")
			plan, err := s.PreviewInitialAudit(t.Context(), s.RootID(), "cli", nil)
			require.NoError(t, err)
			_, err = s.EnableInitialAudit(t.Context(), plan)
			require.NoError(t, err)
			input.NodeID, input.IfRevision = node.ID, node.Revision
			_, err = s.AppendNodeProvenance(t.Context(), input)
			require.NoError(t, err)
			return s
		}
	}
	seeds["NUL operational photo source"] = func(t *testing.T) *store.Store {
		t.Helper()
		s := storetest.New(t)
		run := storetest.MustIngestRun(t, s, "cli\x00kind", "operational source")
		_, err := s.IngestFileExact(t.Context(), run, s.RootID(), "nul-photo.jpg", storetest.FakeHash("b6"), 9, "image/jpeg", "/source/\x00reference/photo.jpg", "2024-03-05T10:00:00Z")
		require.NoError(t, err)
		plan, err := s.PreviewInitialAudit(t.Context(), s.RootID(), "cli", nil)
		require.NoError(t, err)
		_, err = s.EnableInitialAudit(t.Context(), plan)
		require.NoError(t, err)
		return s
	}
	seeds["NUL person name"] = func(t *testing.T) *store.Store {
		t.Helper()
		s := storetest.New(t)
		person := storetest.MustPerson(t, s, "Ada\x00李明", "operator")
		storetest.MustPerson(t, s, "Zoe", "operator")
		version := storetest.SeedDocumentPeopleEvent(t, s, "claim.txt", "c9", nil)
		node := storetest.MustNode(t, s, version.NodeID)
		_, err := s.SetCustodian(t.Context(), peoplestore.CustodianRequest{Scope: peoplestore.CustodianScope{Kind: "document", NodeID: node.ID, ContentVersionID: node.CurrentVersionID}, PersonID: person.PersonID, RawLabel: "Ada\x00label", Rank: "primary", Basis: "operator_assigned", SourceRef: "claim\x00reference", IfMatchRevision: 1})
		require.NoError(t, err)
		_, err = s.LinkExternalIdentity(t.Context(), peoplestore.PersonExternalIdentity{PersonID: person.PersonID, System: "msgvault", ArchiveID: "synthetic", UID: "synthetic-id", UIDKind: "vcard_uid", UIDState: "current", DisplayNameSnapshot: "Ada\x00snapshot"}, person.Revision)
		require.NoError(t, err)
		person, _, err = s.PersonByID(t.Context(), person.PersonID)
		require.NoError(t, err)
		_, err = s.AddPersonIdentity(t.Context(), person.PersonID, person.Revision, peoplestore.PersonIdentity{Kind: "email", ValueDisplay: "evidence@example.test", Origin: "operator", EvidenceKind: "operator_assertion", EvidenceID: "claim\x00\\evidence", Confidence: "operator_asserted"})
		require.NoError(t, err)
		asset := storetest.AlbumAsset(t, s, "portrait.jpg")
		photo := storetest.RequireNodeByID(t, s, asset.Files[0].NodeID)
		_, err = s.MarkPersonInPhoto(t.Context(), photo.CurrentVersionID, person.PersonID, "")
		require.NoError(t, err)
		return s
	}
	seeds["NUL extraction"] = func(t *testing.T) *store.Store {
		t.Helper()
		s := storetest.New(t)
		node := storetest.MustFile(t, s, s.RootID(), "text.txt", storetest.FakeHash("c8"), 15, "text/plain")
		require.NoError(t, s.RecordExtraction(t.Context(), peoplestore.ExtractionResult{BlobHash: node.BlobHash, Extractor: "custom\x00extractor", ExtractorVersion: 1, Status: processingstore.ExtractionOK, Text: "before\x00after café"}))
		require.NoError(t, s.RecordExtraction(t.Context(), peoplestore.ExtractionResult{BlobHash: node.BlobHash, Extractor: "failed\x00extractor", ExtractorVersion: 1, Status: processingstore.ExtractionFailed, Error: "failure\x00detail"}))
		return s
	}
	seeds["large extraction"] = func(t *testing.T) *store.Store {
		t.Helper()
		s := storetest.New(t)
		var text strings.Builder
		for i := range 100000 {
			fmt.Fprintf(&text, "word%d ", i)
		}
		node := storetest.MustFile(t, s, s.RootID(), "large.txt", storetest.TestSHA256([]byte(text.String())), int64(text.Len()), "text/plain")
		require.NoError(t, s.RecordExtraction(t.Context(), peoplestore.ExtractionResult{BlobHash: node.BlobHash,
			Extractor: "synthetic", ExtractorVersion: 1, Status: processingstore.ExtractionOK, Text: text.String()}))
		return s
	}
	for name, text := range map[string]string{"NUL leading email text": " \x00after", "NUL email text": "before\x00after"} {
		seeds[name] = func(t *testing.T) *store.Store {
			t.Helper()
			s := storetest.New(t)
			fixture := storetest.NewEmailSourceFixture(t, s, "source.eml", "Content-Type: multipart/mixed; boundary=m\r\n\r\n--m\r\nContent-Type: text/plain\r\nContent-Disposition: attachment; filename=source.txt\r\n\r\nbody\r\n--m--\r\n")
			view, err := s.PublishEmailGeneration(t.Context(), fixture.Publication)
			require.NoError(t, err)
			receipt, err := s.PublishEmailDocuments(t.Context(), storetest.AttachmentRequest(t, s, view, "native-nul"))
			require.NoError(t, err)
			require.NoError(t, s.RecordExtraction(t.Context(), peoplestore.ExtractionResult{BlobHash: receipt.Relations[0].Child.SHA256, Extractor: processingstore.LegacyPlainTextExtractor, ExtractorVersion: processingstore.LegacyPlainTextExtractorVersion, Status: processingstore.ExtractionOK, Text: text}))
			_, err = s.MigrateLegacyPlainText(t.Context())
			require.NoError(t, err)
			return s
		}
	}
	seeds["NUL media occurrence"] = func(t *testing.T) *store.Store {
		t.Helper()
		s := storetest.New(t)
		request := storetest.SuppliedMediaPublicationFixture(t, s)
		request.Operation.Principal = "operator\x00principal"
		request.Occurrence.Principal = request.Operation.Principal
		request.Occurrence.Ref = "ref\x00original"
		request.Occurrence.Revision = "revision\x001"
		request.Occurrence.Filename = "recording\x00name.mp3"
		request.Occurrence.PersonRef = "person\x00ref"
		request.Occurrence.SpeakerLabel = "speaker\x00label"
		_, err := s.RetainSuppliedMedia(t.Context(), request)
		require.NoError(t, err)
		return s
	}
	seeds["mailbox work"] = seedMetadataImportMailbox
	seeds["mailbox job"] = func(t *testing.T) *store.Store {
		t.Helper()
		s := seeds["mailbox"](t)
		_, err := s.BeginMailboxJob(t.Context(), "operator", productionstore.MailboxJobRequest{ID: "queued-job", ContainerID: "synthetic-mailbox", ContainerSHA256: storetest.FakeHash("ac"), Settings: productionstore.MailboxSettings{DestinationID: s.RootID()}})
		require.NoError(t, err)
		return s
	}
	seeds["photo suggestions"] = seedMetadataImportSuggestions
	seeds["rendered pages"] = seedMetadataImportPages
	seeds["received records"] = func(t *testing.T) *store.Store {
		t.Helper()
		s := storetest.New(t)
		job, record, labels, receipt := storetest.ReceivedRecordPublication(t, s)
		_, err := s.CommitPackageRecordWithLease(t.Context(), job.ID, job.Epoch, job.Token, record, labels, receipt)
		require.NoError(t, err)
		_, err = s.FinishPackageImportJob(t.Context(), job.ID, job.Epoch, job.Token, "failed", "", "", nil)
		require.NoError(t, err)
		return s
	}
	seeds["export plan"] = func(t *testing.T) *store.Store {
		t.Helper()
		s := storetest.New(t)
		plan := storetest.ExportPlanFixture(t, s, "operator")
		id, err := corestore.NewUUIDv4()
		require.NoError(t, err)
		job, err := s.QueueExportJob(t.Context(), "operator", bundle.JobRequest{OperationID: id, PlanID: plan.ID, Fingerprint: plan.Fingerprint})
		require.NoError(t, err)
		claim, err := s.ClaimExportJob(t.Context())
		require.NoError(t, err)
		require.NoError(t, s.AdvanceExportJob(t.Context(), claim, plan.RoleEntries, plan.RoleBytes))
		require.NoError(t, s.FinishExportJob(t.Context(), claim, &bundle.Receipt{Format: bundle.Format, PlanFingerprint: plan.Fingerprint, SHA256: storetest.FakeHash("e2"), Size: 100, Entries: plan.ArchiveEntries()}, job.ID+".zip", ""))
		return s
	}
	seeds["represented snapshot"] = func(t *testing.T) *store.Store {
		t.Helper()
		s := storetest.New(t)
		node := storetest.MustFile(t, s, s.RootID(), "report.txt", storetest.FakeHash("a3"), 12, "text/plain")
		id, err := corestore.NewUUIDv4()
		require.NoError(t, err)
		occurrence := strings.Repeat("c", 32)
		_, err = s.SealCollectionSnapshot(t.Context(), productionstore.SnapshotSealRequest{SnapshotID: id, Members: []querystore.CollectionSnapshotMember{{Ordinal: 1, OccurrenceID: occurrence, NodeID: node.ID, ContentVersionID: node.CurrentVersionID, BlobSHA256: node.BlobHash, Size: node.Size, FamilyID: occurrence, FamilyOrder: 1, DisplayName: node.Name, FrozenFieldsJSON: "{}", DocumentKind: "other", Representations: []querystore.CollectionSnapshotRepresentation{{OccurrenceID: occurrence, Role: "native", Status: productionstore.RoleAvailable, TextAuthority: "none", ContentVersionID: node.CurrentVersionID, BlobSHA256: node.BlobHash, MediaType: node.MimeType, Size: node.Size}}}}})
		require.NoError(t, err)
		return s
	}
	seeds["media input"] = func(t *testing.T) *store.Store {
		t.Helper()
		s := storetest.New(t)
		retained, err := s.RetainSuppliedMedia(t.Context(), storetest.SuppliedMediaPublicationFixture(t, s))
		require.NoError(t, err)
		_, err = s.ImportMediaInputArtifact(t.Context(), processingstore.MediaInputArtifactRequest{
			Operation: processingstore.MediaOperation{ID: "00000000-0000-4000-8000-000000000064", Principal: "operator", Verb: "import_recording_artifact", SourceID: retained.SourceID, RequestSHA256: storetest.TestSHA256([]byte("artifact-request"))},
			InputID:   storetest.TestSHA256([]byte("artifact")), OccurrenceID: retained.OccurrenceID, SourceVersionID: retained.SourceVersionID,
			VirtualPath: "/media-input/transcript.txt", MediaType: "text/plain", ByteLength: 20,
			Physical: corestore.BlobPhysical{Encoding: "raw", StoredBytes: 20, Created: true}, Kind: "transcript", Origin: "supplied", Language: "en", InputSHA: storetest.TestSHA256([]byte("transcript")),
		})
		require.NoError(t, err)
		return s
	}
	seeds["preview and checksum"] = func(t *testing.T) *store.Store {
		t.Helper()
		s := storetest.New(t)
		node := storetest.MustFile(t, s, s.RootID(), "photo.raw", storetest.FakeHash("11"), 12, "image/x-raw")
		_, err := s.PublishVisualPreview(t.Context(), node.CurrentVersionID, storetest.ReadyVisualPreview(t, node.BlobHash, storetest.FakeHash("22"), 9), &corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: 9})
		require.NoError(t, err)
		require.NoError(t, s.RecordVerifiedBlobChecksum(t.Context(), corestore.BlobChecksumRecord{BlobSHA256: node.BlobHash, MD5: strings.Repeat("a", 32)}))
		return s
	}
	seeds["audit and moved parents"] = func(t *testing.T) *store.Store {
		t.Helper()
		s := storetest.New(t)
		storetest.SeedMetadataRoundTrip(t, s)
		parent := storetest.MustDir(t, s, s.RootID(), "newer-parent")
		old := storetest.MustNodeAt(t, s, "/Projects")
		storetest.MustMove(t, s, old.ID, parent.ID, "Projects", old.Revision)
		deleted := storetest.MustDir(t, s, s.RootID(), "deleted-highest")
		storetest.MustTrash(t, s, deleted.ID, deleted.Revision)
		_, err := s.TrashEmptyBounded(t.Context(), 0, 10, true)
		require.NoError(t, err)
		plan, err := s.PreviewInitialAudit(t.Context(), s.RootID(), "cli", nil)
		require.NoError(t, err)
		_, err = s.EnableInitialAudit(t.Context(), plan)
		require.NoError(t, err)
		return s
	}
	seeds["hidden photo lockout"] = func(t *testing.T) *store.Store {
		t.Helper()
		s := storetest.New(t)
		asset := storetest.AlbumAsset(t, s, "hidden.jpg")
		require.NoError(t, s.SetupPhotoHidden(t.Context(), "synthetic-passcode"))
		storetest.MustHideAsset(t, s, asset.ID, asset.Revision, true)
		for range 4 {
			_, _, err := s.UnlockPhotoHidden(t.Context(), "wrong-passcode")
			require.Error(t, err)
		}
		return s
	}
	seeds["processing jobs"] = func(t *testing.T) *store.Store {
		t.Helper()
		s := storetest.New(t)
		versions := storetest.SeedRenditionCatalogVersions(t, s)
		request := storetest.RenditionJobTestRequest(versions[0], storetest.CatalogProcessingProfile(t, false))
		storetest.GrantRenditionJobConsent(t, s, request)
		storetest.MustEnqueueRendition(t, s, request)
		return s
	}
	seeds["candidate faces"] = func(t *testing.T) *store.Store {
		t.Helper()
		s := storetest.New(t)
		node, face := storetest.FaceForDecisionTest(t, s, "")
		storetest.BuildFaceMatchCandidateForTest(t, s, node.CurrentVersionID, face.FaceID, 1, 0)
		person := storetest.MustPerson(t, s, "Example Person", "operator")
		_, err := s.AssertDocumentPerson(t.Context(), photostore.PersonDocumentAssertion{ContentVersionID: node.CurrentVersionID, PersonID: person.PersonID, Role: "author", Action: "assert", Revision: 1})
		require.NoError(t, err)
		require.NoError(t, s.SetupPhotoHidden(t.Context(), "synthetic-passcode"))
		return s
	}
	seeds["photo projection pages"] = func(t *testing.T) *store.Store {
		t.Helper()
		s := storetest.New(t)
		run := storetest.MustIngestRun(t, s, "cli", "Synthetic dated photos")
		tag := storetest.MustTag(t, s, "retained")
		for i := range 205 {
			node := storetest.IngestMtimePhoto(t, s, run, fmt.Sprintf("photo-%03d.jpg", i), "2024-03-05T10:00:00Z")
			storetest.MustAssignTag(t, s, tag.ID, node.ID, node.Revision)
		}
		return s
	}
	// Verify these native fixtures actually produce the custom records whose
	// insertion behavior the round trip must exercise.
	return seeds
}

func checkMetadataImportCatalogsPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	seeds := metadataImportCatalogSeeds()
	requiredKinds := map[string][]string{
		"NUL validity note":               {"node_supersession", "node_effective_window"},
		"NUL watch":                       {"watch_source"},
		"NUL package header":              {"package", "package_volume"},
		"NUL preview":                     {"visual_preview_generation"},
		"NUL MIME":                        {"content_version"},
		"NUL saved query":                 {"saved_query"},
		"NUL snapshot":                    {"collection_snapshot", "collection_snapshot_member", "collection_snapshot_representation"},
		"NUL processing":                  {"processing_profile", "rendition_build", "rendition_unit", "processing_consent_grant", "rendition_job"},
		"NUL package labels":              {"package_label", "package_record", "package_import_receipt"},
		"NUL mailbox state":               {"mailbox_container", "mailbox_job", "mailbox_occurrence"},
		"NUL XMP receipt":                 {"photo_change_receipt"},
		"NUL media identities and inputs": {"media_source", "media_source_version", "media_occurrence", "media_input_artifact", "media_operation"},
		"NUL archive identities":          {"mailbox_archive", "mailbox_transfer_receipt"},

		"NUL assertion note": {"person_document_assertion", "photo_change_receipt"},
		"NUL archive":        {"mailbox_archive"},
		"NUL photo facts":    {"source_metadata_generation"},
		"NUL remote source":  {"media_source", "media_occurrence"},
		"NUL face receipt":   {"photo_change_receipt", "person_match_candidate"},

		"mailbox job":                  {"mailbox_job"},
		"mailbox work":                 {"mailbox_job", "mailbox_occurrence", "mailbox_archive", "mailbox_transfer_receipt", "mailbox_container", "email_document_publication"},
		"photo suggestions":            {"photo_suggestion"},
		"rendered pages":               {"page_document", "page_recipe", "page_image", "page_render_job"},
		"preview and checksum":         {"blob_checksum", "visual_preview_generation"},
		"received records":             {"package_record", "package_label", "package_import_receipt", "package_import_job", "package", "package_volume"},
		"represented snapshot":         {"collection_snapshot", "collection_snapshot_member", "collection_snapshot_representation"},
		"export plan":                  {"export_authority"},
		"candidate faces":              {"person_document_assertion"},
		"media input":                  {"media_source", "media_source_version", "media_occurrence", "media_input_artifact", "media_operation"},
		"embeddings":                   {"embedding_input_generation"},
		"photo checkout":               {"photo_checkout", "photo_checkout_entry"},
		"audit and moved parents":      {"blob", "audit_record"},
		"hidden photo lockout":         {"photo_hidden_failure"},
		"processing":                   {"processing_profile", "rendition_head", "rendition_lexical_generation", "current_rendition_root"},
		"processing jobs":              {"processing_incarnation", "processing_consent_grant", "rendition_job", "rendition_job_waiter"},
		"NUL source description":       {"ingest", "provenance", "audit_record"},
		"NUL person name":              {"person", "person_identity", "custodian_assignment", "person_external_identity"},
		"NUL extraction":               {"extracted_text"},
		"large extraction":             {"extracted_text"},
		"NUL email text":               {"extracted_text", "rendition_lexical_segment", "rendition_lexical_generation"},
		"NUL leading email text":       {"extracted_text", "rendition_lexical_segment", "rendition_lexical_generation"},
		"NUL media occurrence":         {"media_occurrence", "media_operation"},
		"NUL source reference":         {"ingest", "provenance", "audit_record"},
		"NUL caller source kind":       {"ingest", "provenance", "audit_record"},
		"NUL operational photo source": {"ingest", "provenance", "audit_record", "photo_file"},
	}
	for name, seed := range seeds {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			source := seed(t)
			var input bytes.Buffer
			require.NoError(t, source.ExportMetadata(ctx, &input))
			require.Subset(t, metadataImportRecordTypes(t, input.Bytes()), requiredKinds[name])
			// The target is a copy of a fresh installation, which import
			// accepts as pristine. Other tests import into empty databases.
			setup, owner, login := storetest.NewTemplateDatabase(t)
			cfg := pgschema.Config{Schema: "documents", SchemaOwner: owner}
			release := pgtest.ReserveSchemaInstall(t)
			err := store.ImportPostgresMetadata(ctx, setup, cfg, bytes.NewReader(input.Bytes()))
			release()
			require.NoError(t, err)
			runtime := storetest.OpenPostgresStore(t, owner, login)
			output := storetest.ExportMetadata(t, runtime)
			require.Equal(t, input.String(), string(output))
			require.NoError(t, runtime.ValidateMetadata(ctx))
			recovered := storetest.RestoreMetadata(t, output)
			roundTrip := storetest.ExportMetadata(t, recovered)
			require.Equal(t, input.String(), string(roundTrip))
			projections := func(store *store.Store) []string {
				var result []string
				require.NoError(t, corestore.QueryRows(ctx, store.DB, `SELECT file_id,sort_key,day,COALESCE(modified_time,''),COALESCE(folder_key,'') FROM photo_timeline ORDER BY file_id`, nil, func(rows *sql.Rows) error {
					var file, sortKey, day, modified, folder string
					if err := rows.Scan(&file, &sortKey, &day, &modified, &folder); err != nil {
						return err
					}
					result = append(result, file, sortKey, day, modified, folder)
					return nil
				}))
				require.NoError(t, corestore.QueryRows(ctx, store.DB, `SELECT asset_id FROM photo_xmp_unsettled ORDER BY asset_id`, nil, func(rows *sql.Rows) error {
					var asset string
					if err := rows.Scan(&asset); err != nil {
						return err
					}
					result = append(result, asset)
					return nil
				}))
				return result
			}
			require.Equal(t, projections(recovered), projections(runtime))
			if name == "photo projection pages" {
				for _, store := range []*store.Store{source, runtime, recovered} {
					var timeline, pending int
					require.NoError(t, store.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM photo_timeline`).Scan(&timeline))
					require.NoError(t, store.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM photo_xmp_unsettled`).Scan(&pending))
					require.Equal(t, 205, timeline)
					require.Equal(t, 205, pending)
				}
			}

			before, err := source.VerifyAudit(ctx, nil)
			require.NoError(t, err)
			after, err := runtime.VerifyAudit(ctx, nil)
			require.NoError(t, err)
			require.Equal(t, before, after)

			if name == "NUL watch" {
				for _, store := range []*store.Store{runtime, recovered} {
					checkNULWatch(t, store)
				}
			}
			if name == "NUL package header" {
				for _, store := range []*store.Store{runtime, recovered} {
					checkNULPackageHeader(t, store)
				}
			}
			if name == "NUL preview" {
				for _, store := range []*store.Store{runtime, recovered} {
					checkNULPreview(t, store)
				}
			}
			if name == "NUL MIME" {
				pdfs, err := source.PDFTextTargetsAfter(ctx, storetest.FakeHash("e3"), "", 100, 100, true)
				require.NoError(t, err)
				require.Len(t, pdfs, 2)
				emails, err := source.MissingEmailTargetsAfter(ctx, storetest.FakeHash("e4"), storetest.FakeHash("e5"), "", 100)
				require.NoError(t, err)
				require.Len(t, emails, 1)
				for _, store := range []*store.Store{runtime, recovered} {
					got, err := store.PDFTextTargetsAfter(ctx, storetest.FakeHash("e3"), "", 100, 100, true)
					require.NoError(t, err)
					require.Equal(t, pdfs, got)
					gotEmails, err := store.MissingEmailTargetsAfter(ctx, storetest.FakeHash("e4"), storetest.FakeHash("e5"), "", 100)
					require.NoError(t, err)
					require.Equal(t, emails, gotEmails)
				}
				for _, store := range []*store.Store{runtime, recovered} {
					checkNULMIME(t, store)
				}
			}
			if name == "NUL saved query" {
				for _, store := range []*store.Store{runtime, recovered} {
					checkNULSavedQuery(t, store)
				}
			}
			if name == "NUL snapshot" {
				for _, store := range []*store.Store{runtime, recovered} {
					checkNULSnapshot(t, store)
				}
			}
			if name == "NUL package labels" {
				for _, store := range []*store.Store{runtime, recovered} {
					checkNULPackageLabels(t, store)
				}
			}
			if name == "NUL mailbox state" {
				for _, store := range []*store.Store{runtime, recovered} {
					checkNULMailbox(t, store)
				}
			}
			if name == "NUL XMP receipt" {
				for _, store := range []*store.Store{runtime, recovered} {
					checkNULXMP(t, store)
				}
			}
			if name == "NUL archive identities" {
				for _, store := range []*store.Store{runtime, recovered} {
					receipt, err := store.MailboxTransfer(ctx, "owner\x00id", "archive\x00id", "reference\x00original")
					require.NoError(t, err)
					require.Equal(t, "archive\x00id", receipt.Request.ArchiveID)
					require.NoError(t, store.RegisterMailboxArchive(ctx, productionstore.MailboxArchive{ID: "archive\x00id", Owner: "owner\x00id", Description: "description"}))
					require.NoError(t, store.RegisterMailboxArchive(ctx, productionstore.MailboxArchive{ID: "new\x00archive", Owner: "owner\x00id", Description: "new"}))
				}
			}
			if name == "NUL media identities and inputs" {
				for _, store := range []*store.Store{runtime, recovered} {
					item, err := store.MediaSourceVersion(ctx, "operator", "source\x00id", "version\x00id")
					require.NoError(t, err)
					require.Equal(t, "appearance\x00id", item.OccurrenceID)
					require.Equal(t, "source\x00id", item.Receipt.SourceID)
					input, err := store.SuppliedTranscriptForSourceVersion(ctx, "operator", "transcript", "source\x00id", "version\x00id", "")
					require.NoError(t, err)
					require.Equal(t, "input\x00id", input.InputID)
					require.Equal(t, "origin\x00value", input.Origin)
					require.Equal(t, "provider\x00value", input.Provider)
					require.Equal(t, "language\x00value", input.Language)
					visible, err := store.MediaInputBindingVisible(ctx, "operator", "source\x00id", "version\x00id", "input\x00id")
					require.NoError(t, err)
					require.True(t, visible)
					_, err = store.ImportMediaInputArtifact(ctx, processingstore.MediaInputArtifactRequest{Operation: processingstore.MediaOperation{ID: "00000000-0000-4000-8000-000000000803", Principal: "operator", Verb: "import_recording_artifact", SourceID: "source\x00id", RequestSHA256: storetest.FakeHash("d3")}, InputID: "input\x00id", OccurrenceID: "appearance\x00id", SourceVersionID: "version\x00id", VirtualPath: "/inputs/transcript.txt", MediaType: "text/plain", ByteLength: 12, Physical: corestore.BlobPhysical{Encoding: "raw", StoredBytes: 12}, Kind: "transcript", Origin: "origin\x00value", Provider: "provider\x00value", Language: "language\x00value", InputSHA: storetest.FakeHash("d2")})
					require.NoError(t, err)
					page, total, more, err := store.MediaOccurrences(ctx, "operator", "source\x00id", "appearance\x00id", 10)
					require.NoError(t, err)
					require.Equal(t, 1, total)
					require.False(t, more)
					require.Empty(t, page)
					_, err = store.RecordMediaOccurrenceRevocation(ctx, storetest.TestMediaOperation("revoke_occurrence", "operator"), "appearance\x00id", "1")
					require.NoError(t, err)
				}
			}
			if name == "NUL assertion note" {
				for _, store := range []*store.Store{runtime, recovered} {
					node := storetest.MustNodeAt(t, store, "/portrait.jpg")
					person := storetest.MustPerson(t, store, "Author", "operator")
					assertion, err := store.AssertDocumentPerson(ctx, photostore.PersonDocumentAssertion{ContentVersionID: node.CurrentVersionID, PersonID: person.PersonID, Role: "author", Action: "assert", Note: "new\x00note", Revision: 1})
					require.NoError(t, err)
					require.Equal(t, "new\x00note", assertion.Note)
				}
			}

			if name == "NUL archive" {
				for _, store := range []*store.Store{runtime, recovered} {
					require.NoError(t, store.RegisterMailboxArchive(ctx, productionstore.MailboxArchive{ID: "archive", Owner: "operator", Description: "archive\x00description"}))
					require.NoError(t, store.RegisterMailboxArchive(ctx, productionstore.MailboxArchive{ID: "new-archive", Owner: "operator", Description: "new\x00description"}))
				}
			}

			if name == "NUL photo facts" {
				for _, store := range []*store.Store{runtime, recovered} {
					node := storetest.MustNodeAt(t, store, "/camera.jpg")
					facts, err := store.ContentVersionPhotoMetadata(ctx, node.CurrentVersionID)
					require.NoError(t, err)
					require.Equal(t, "Camera\x00Make", *facts.Fields.CameraMake)
					require.Equal(t, "Lens\x00Model", *facts.Fields.LensModel)
					storetest.BrowsePhotoMetadata(t, store, node, "changed-nul", storetest.PhotoMetadataField("image.exif.camera_make", "image.exif", "Make", storetest.PhotoString("New\x00Camera")))
					facts, err = store.ContentVersionPhotoMetadata(ctx, node.CurrentVersionID)
					require.NoError(t, err)
					require.Equal(t, "New\x00Camera", *facts.Fields.CameraMake)
				}
			}
			if name == "NUL face receipt" {
				for _, store := range []*store.Store{runtime, recovered} {
					var id string
					require.NoError(t, store.DB.QueryRowContext(ctx, `SELECT receipt_id FROM photo_change_receipts WHERE operation='face_decision' LIMIT 1`).Scan(&id))
					_, err = store.UndoPhotoFaceDecision(ctx, id)
					require.NoError(t, err)
					candidates, _, err := store.PersonCandidates(ctx, "open", 10, 0)
					require.NoError(t, err)
					require.Len(t, candidates, 1)
					require.Equal(t, "Face\x00Name", candidates[0].DisplayName)
					node := storetest.MustNodeAt(t, store, "/portrait.jpg")
					faces, _, _, err := storetest.PhotoFacePersonNames(ctx, store, node.CurrentVersionID)
					require.NoError(t, err)
					require.Len(t, faces, 1)
					_, err = store.DecidePhotoFace(ctx, node.CurrentVersionID, photostore.PhotoFaceDecisionRequest{FaceID: faces[0].FaceID, Action: "dismiss", Revision: faces[0].Revision})
					require.NoError(t, err)
					require.NoError(t, store.WithStorageTx(ctx, func(tx *sql.Tx) error {
						return store.PublishFaceDetectionTx(ctx, tx, node.CurrentVersionID, storetest.FakeHash("b9"), document.FaceDetection{}, time.Now())
					}))
					protected, _, _, err := storetest.PhotoFacePersonNames(ctx, store, node.CurrentVersionID)
					require.NoError(t, err)
					require.Len(t, protected, 1)
					require.Equal(t, faces[0].FaceID, protected[0].FaceID)
					fresh, _, err := store.CreatePhotoFace(ctx, node.CurrentVersionID, "00000000-0000-4000-8000-000000000903", document.FaceBox{Width: .1, Height: .1}, "")
					require.NoError(t, err)
					_, err = store.DecidePhotoFace(ctx, node.CurrentVersionID, photostore.PhotoFaceDecisionRequest{FaceID: fresh.FaceID, Action: "name", PersonName: "New\x00Person", Revision: fresh.Revision})
					require.NoError(t, err)
					require.NoError(t, store.ValidateMetadata(ctx))
				}
			}
			if name == "NUL person name" {
				first, _, err := source.PeopleByDisplayName(ctx, "", "", "", 1, false, peoplestore.PeopleSearchOptions{})
				require.NoError(t, err)
				require.Equal(t, "Ada\x00李明", first[0].DisplayName)
				for _, store := range []*store.Store{runtime, recovered} {
					page, _, err := store.PeopleByDisplayName(ctx, "", "", "", 1, false, peoplestore.PeopleSearchOptions{})
					require.NoError(t, err)
					require.Equal(t, first, page)
					identities, err := store.PersonIdentities(ctx, page[0].PersonID)
					require.NoError(t, err)
					require.Len(t, identities, 1)
					require.Equal(t, "claim\x00\\evidence", identities[0].EvidenceID)
					next, _, err := store.PeopleByDisplayName(ctx, "", page[0].DisplayNameFolded, page[0].PersonID, 1, false, peoplestore.PeopleSearchOptions{})
					require.NoError(t, err)
					require.Len(t, next, 1)
					require.Equal(t, "Zoe", next[0].DisplayName)
					recent, _, err := store.PeopleByDisplayName(ctx, "", "", "", 10, false, peoplestore.PeopleSearchOptions{RecentFirst: true})
					require.NoError(t, err)
					require.Len(t, recent, 2)
					require.Equal(t, "Ada\x00李明", recent[0].DisplayName)
					require.NotEmpty(t, recent[0].RecentRank)
					continued, _, err := store.PeopleByDisplayName(ctx, "Ada", recent[0].DisplayNameFolded, recent[0].PersonID, 10, false, peoplestore.PeopleSearchOptions{RecentFirst: true, AfterRecent: recent[0].RecentRank})
					require.NoError(t, err)
					require.Empty(t, continued)
					for prefix, count := range map[string]int{"Ada": 1, "李": 1, "Ada\x00李": 1, "a\x00李": 0, "明": 0} {
						matches, _, err := store.PeopleByDisplayName(ctx, prefix, "", "", 10, false, peoplestore.PeopleSearchOptions{})
						require.NoError(t, err, prefix)
						require.Len(t, matches, count, prefix)
					}
					for _, name := range []string{"Xa\x00Y a\x00Y", "李·明\x00😀Fun"} {
						storetest.MustPerson(t, store, name, "operator")
					}
					for _, prefix := range []string{"a\x00Y", "明", "Fun"} {
						matches, _, err := store.PeopleByDisplayName(ctx, prefix, "", "", 10, false, peoplestore.PeopleSearchOptions{})
						require.NoError(t, err)
						require.Len(t, matches, 1)
					}
				}
				for _, store := range []*store.Store{runtime, recovered} {
					node := storetest.MustNodeAt(t, store, "/claim.txt")
					target := storetest.RequireDocumentEventTarget(t, store, node.CurrentVersionID)
					record := storetest.DocumentEventRecord(t, store.VaultID(), node.CurrentVersionID, "c9")
					raw, _, err := document.MarshalDocumentEventsV1(record)
					require.NoError(t, err)
					_, err = store.PublishDocumentEvents(ctx, target, querystore.DocumentEventsDeriverFingerprint, storetest.RequireDocumentEventInputsSHA256(t, store, target), raw)
					require.NoError(t, err)
					input, err := store.PrepareDocumentPeopleInputs(ctx, node.CurrentVersionID)
					require.NoError(t, err)
					require.Len(t, input.Custodians, 1)
					claim := input.Custodians[0]
					require.Equal(t, "Ada\x00label", claim.RawLabel)
					publication := peoplestore.DocumentPeoplePublication{People: document.DocumentPeopleV1{ContractVersion: document.PersonContractV1, ContentVersionID: input.ContentVersionID, EventGenerationID: input.EventGenerationID, Edges: []document.DocumentPersonEdgeV1{{PersonID: *claim.PersonID, Role: "custodian", EvidenceKind: "custodian_assignment", EvidenceID: claim.AssignmentID, Confidence: "operator_asserted", Basis: "operator_assigned", RawLabel: claim.RawLabel, ClaimCount: 1}}}, InputsSHA256: storetest.FakeHash("c3"), ResolverFingerprint: document.PersonResolverFingerprint(), NodeID: input.NodeID, BindingEpoch: input.BindingEpoch, AssertionRevisions: input.AssertionRevisions, NodeRevision: input.NodeRevision}
					_, err = store.PublishDocumentPeople(ctx, publication)
					require.NoError(t, err)
					edges, _, err := store.DocumentPeopleForVersion(ctx, node.CurrentVersionID)
					require.NoError(t, err)
					require.Len(t, edges, 1)
					require.Equal(t, "Ada\x00label", edges[0].RawLabel)
				}
				created := storetest.MustPerson(t, runtime, "New\x00Person", "operator")
				updated, err := runtime.UpdatePerson(ctx, created.PersonID, created.Revision, "Renamed\x00Person")
				require.NoError(t, err)
				got, _, err := runtime.PersonByID(ctx, updated.PersonID)
				require.NoError(t, err)
				require.Equal(t, "Renamed\x00Person", got.DisplayName)
			}
			if name == "large extraction" {
				node := storetest.MustNodeAt(t, runtime, "/large.txt")
				var original, retained string
				require.NoError(t, source.DB.QueryRowContext(ctx, `SELECT text FROM extracted_text WHERE blob_hash=$1`, node.BlobHash).Scan(&original))
				require.NoError(t, runtime.RecordExtraction(ctx, peoplestore.ExtractionResult{BlobHash: node.BlobHash,
					Extractor: "synthetic", ExtractorVersion: 2, Status: processingstore.ExtractionOK, Text: original}))
				require.NoError(t, runtime.DB.QueryRowContext(ctx, `SELECT text FROM extracted_text WHERE blob_hash=$1`, node.BlobHash).Scan(&retained))
				require.Equal(t, original, retained)
				require.NoError(t, runtime.RecordExtraction(ctx, peoplestore.ExtractionResult{BlobHash: node.BlobHash,
					Extractor: processingstore.LegacyPlainTextExtractor, ExtractorVersion: 1, Status: processingstore.ExtractionOK, Text: original}))
				migration, err := runtime.MigrateLegacyPlainText(ctx)
				require.NoError(t, err)
				active, err := runtime.ActiveRendition(ctx, node.CurrentVersionID, migration.ProfileFingerprint)
				require.NoError(t, err)
				var published strings.Builder
				for _, segment := range active.Build.LexicalSegments {
					published.WriteString(segment.Text)
				}
				require.Equal(t, original, published.String())
				require.NoError(t, runtime.ValidateMetadata(ctx))
				hits, _, err := runtime.SearchPage(ctx, "large", 10)
				require.NoError(t, err)
				require.Len(t, hits, 1)
				require.Equal(t, node.ID, hits[0].Node.ID)
			}
			if name == "NUL extraction" {
				// Restored search indexes must serve preserved text on both sides of NUL.
				for _, query := range []string{"before", "after", "cafe"} {
					hits, truncated, err := runtime.SearchPage(ctx, query, 10)
					require.NoError(t, err)
					require.False(t, truncated)
					require.Len(t, hits, 1)
					require.Equal(t, "text.txt", hits[0].Node.Name)
				}
				node := storetest.MustNodeAt(t, runtime, "/text.txt")
				require.NoError(t, runtime.RecordExtraction(ctx, peoplestore.ExtractionResult{BlobHash: node.BlobHash, Extractor: "custom\x00extractor", ExtractorVersion: 2, Status: processingstore.ExtractionOK, Text: "new\x00text"}))
				require.NoError(t, runtime.SeedTextExtractionQueue(ctx, "custom\x00extractor", 2))
				var got string
				require.NoError(t, runtime.DB.QueryRowContext(ctx, `SELECT text FROM extracted_text WHERE blob_hash=$1 AND extractor=$2`, node.BlobHash, []byte("custom\x00extractor")).Scan(&got))
				require.Equal(t, "new\x00text", got)
				require.NoError(t, runtime.RecordExtraction(ctx, peoplestore.ExtractionResult{BlobHash: node.BlobHash, Extractor: "failed\x00extractor", ExtractorVersion: 1, Status: processingstore.ExtractionFailed, Error: "error\x00detail"}))
				require.NoError(t, runtime.ValidateMetadata(ctx))
			}
			if name == "NUL leading email text" || name == "NUL email text" {
				node := storetest.MustNodeAt(t, source, "/source.eml")
				query := document.EmailDocumentRelationQuery{ParentVersionID: node.CurrentVersionID}
				want, err := source.EmailDocumentRelations(ctx, query)
				require.NoError(t, err)
				require.Len(t, want.Items, 1)
				if name == "NUL leading email text" {
					require.Equal(t, "none", want.Items[0].State)
				} else {
					require.Equal(t, "indexed", want.Items[0].State)
				}
				for _, store := range []*store.Store{runtime, recovered} {
					got, err := store.EmailDocumentRelations(ctx, query)
					require.NoError(t, err)
					require.Equal(t, want, got)
				}
				child := want.Items[0].Relation.Child
				require.NoError(t, runtime.RecordExtraction(ctx, peoplestore.ExtractionResult{BlobHash: child.SHA256, Extractor: processingstore.LegacyPlainTextExtractor, ExtractorVersion: processingstore.LegacyPlainTextExtractorVersion, Status: processingstore.ExtractionOK, Text: "new\x00body"}))
				got, err := runtime.EmailDocumentRelations(ctx, query)
				require.NoError(t, err)
				require.Equal(t, "indexed", got.Items[0].State)
				require.NoError(t, runtime.ValidateMetadata(ctx))
			}
			if name == "NUL media occurrence" {
				for _, store := range []*store.Store{runtime, recovered} {
					items, total, _, err := store.MediaOccurrences(ctx, "operator\x00principal", "", "", 10)
					require.NoError(t, err)
					require.Equal(t, 1, total)
					require.Equal(t, "ref\x00original", items[0].Ref)
					require.Equal(t, "revision\x001", items[0].Revision)
					require.Equal(t, "recording\x00name.mp3", items[0].Filename)
					require.Equal(t, "person\x00ref", items[0].PersonRef)
					require.Equal(t, "speaker\x00label", items[0].SpeakerLabel)
					in := processingstore.MediaOccurrenceInput{ID: items[0].OccurrenceID, SourceID: items[0].SourceID, SourceVersionID: items[0].SourceVersionID, Principal: "operator\x00principal", Ref: items[0].Ref, Revision: items[0].Revision, Filename: items[0].Filename, PersonRef: items[0].PersonRef, SpeakerLabel: items[0].SpeakerLabel, MessageJSON: items[0].MessageJSON}
					// A native exact replay must find the binary caller revision.
					_, err = store.RecordMediaOccurrence(ctx, storetest.TestMediaOperation("declare_occurrence", in.Principal), in)
					require.NoError(t, err)
					_, err = store.RecordMediaOccurrenceRevocation(ctx, storetest.TestMediaOperation("revoke_occurrence", in.Principal), in.ID, in.Revision)
					require.NoError(t, err)
					_, err = store.MediaOccurrence(ctx, in.Principal, in.ID)
					require.ErrorIs(t, err, corestore.ErrNotFound)
				}
			}
			if name == "NUL operational photo source" {
				node := storetest.MustNodeAt(t, source, "/nul-photo.jpg")
				want, err := source.NodeProvenance(ctx, node.ID, 10, 0)
				require.NoError(t, err)
				require.Len(t, want.Items, 1)
				for _, store := range []*store.Store{runtime, recovered} {
					got, err := store.NodeProvenance(ctx, node.ID, 10, 0)
					require.NoError(t, err)
					require.Equal(t, want, got)
					collections, total, err := store.Collections(ctx, 10, 0)
					require.NoError(t, err)
					require.Equal(t, 1, total)
					require.Equal(t, "cli\x00kind", collections[0].SourceKind)
					var path string
					require.NoError(t, store.DB.QueryRowContext(ctx, `SELECT original_path FROM photo_source_claims`).Scan(&path))
					require.Equal(t, "/source/\x00reference/photo.jpg", path)
				}
				run := storetest.MustIngestRun(t, runtime, "cli\x00kind", "operational source")
				_, err = runtime.IngestFileExact(ctx, run, runtime.RootID(), "new-photo.jpg", storetest.FakeHash("b7"), 9, "image/jpeg", "/source/\x00reference/new.jpg", "2024-03-05T10:00:00Z")
				require.NoError(t, err)
				_, err = runtime.VerifyAudit(ctx, &before.Evidence)
				require.NoError(t, err)
			}
			if name == "NUL source reference" || name == "NUL caller source kind" {
				node := storetest.MustNodeAt(t, source, "/nul.jpg")
				want, err := source.NodeProvenance(ctx, node.ID, 10, 0)
				require.NoError(t, err)
				require.Len(t, want.Items, 1)
				for _, store := range []*store.Store{runtime, recovered} {
					got, err := store.NodeProvenance(ctx, node.ID, 10, 0)
					require.NoError(t, err)
					require.Equal(t, want, got)
					collections, total, err := store.Collections(ctx, 10, 0)
					require.NoError(t, err)
					require.Zero(t, total)
					require.Empty(t, collections)
				}
				_, err = runtime.AppendNodeProvenance(ctx, corestore.ProvenanceAppendInput{NodeID: node.ID, IfRevision: node.Revision, SourceKind: "new\x00kind", SourceDescription: "new source", OriginalPath: "opaque://new\x00reference"})
				require.NoError(t, err)
				got, err := runtime.NodeProvenance(ctx, node.ID, 10, 0)
				require.NoError(t, err)
				require.Len(t, got.Items, 2)
				require.Equal(t, "new\x00kind", got.Items[0].SourceKind)
				require.Equal(t, "opaque://new\x00reference", got.Items[0].OriginalPath)
				_, err = runtime.VerifyAudit(ctx, &before.Evidence)
				require.NoError(t, err)
			}
			if name == "NUL source description" {
				node := storetest.MustNodeAt(t, source, "/nul.txt")
				want, err := source.NodeProvenance(ctx, node.ID, 10, 0)
				require.NoError(t, err)
				require.Equal(t, "source\x00description \\u0000 café", want.Items[0].SourceDescription)
				collection, err := source.CollectionByID(ctx, want.Items[0].IngestID)
				require.NoError(t, err)
				for _, store := range []*store.Store{runtime, recovered} {
					got, err := store.NodeProvenance(ctx, node.ID, 10, 0)
					require.NoError(t, err)
					require.Equal(t, want, got)
					collections, total, err := store.Collections(ctx, 10, 0)
					require.NoError(t, err)
					require.Equal(t, 1, total)
					require.Equal(t, []querystore.Collection{collection}, collections)
				}
				_, err = runtime.AppendNodeProvenance(ctx, corestore.ProvenanceAppendInput{NodeID: node.ID, IfRevision: node.Revision, SourceKind: "agent", SourceDescription: "new\x00source", OriginalPath: "opaque://new-reference"})
				require.NoError(t, err)
				got, err := runtime.NodeProvenance(ctx, node.ID, 10, 0)
				require.NoError(t, err)
				require.Len(t, got.Items, 2)
				require.Equal(t, "new\x00source", got.Items[0].SourceDescription)
				_, err = runtime.VerifyAudit(ctx, &before.Evidence)
				require.NoError(t, err)
			}
			if name == "hidden photo lockout" {
				_, _, err := runtime.UnlockPhotoHidden(ctx, "wrong-passcode")
				require.Error(t, err)
				var count, lastID int64
				require.NoError(t, runtime.DB.QueryRowContext(ctx, `SELECT COUNT(*),MAX(failure_id) FROM photo_hidden_failures`).Scan(&count, &lastID))
				require.Equal(t, int64(5), count)
				require.Equal(t, int64(5), lastID)
			}
			if name == "candidate faces" {
				visible, _, err := runtime.PersonCandidates(ctx, "open", 10, 0)
				require.NoError(t, err)
				require.Len(t, visible, 1)
				node := storetest.MustNodeAt(t, runtime, "/portrait.jpg")
				asset := storetest.MustAssetOf(t, runtime, node.ID)
				storetest.MustHideAsset(t, runtime, asset.ID, asset.Revision, true)
				visible, _, err = runtime.PersonCandidates(ctx, "open", 10, 0)
				require.NoError(t, err)
				require.Empty(t, visible, "restored candidate face membership must hide evidence from hidden photos")
			}
			if name == "audit and moved parents" {
				sequence, err := source.AuditNodeSequence(ctx, source.DB)
				require.NoError(t, err)
				node := storetest.MustDir(t, runtime, runtime.RootID(), "after-transfer")
				require.Equal(t, sequence+1, node.ID)
				_, err = runtime.VerifyAudit(ctx, &before.Evidence)
				require.NoError(t, err)
			}
		})
	}
}

func metadataImportRecordTypes(t *testing.T, input []byte) []string {
	t.Helper()
	var kinds []string
	for line := range bytes.SplitSeq(bytes.TrimSpace(input), []byte{'\n'}) {
		var record struct {
			Type string `json:"type"`
		}
		require.NoError(t, json.Unmarshal(line, &record))
		kinds = append(kinds, record.Type)
	}
	slices.Sort(kinds)
	return slices.Compact(kinds)
}

func seedMetadataImportMailbox(t *testing.T) *store.Store {
	t.Helper()
	ctx := t.Context()
	s := storetest.New(t)
	email := storetest.NewEmailFixture(t, s, "seed.eml")
	source, err := photostore.EmailVersion(ctx, s.DB, email.Publication.ContentVersionID)
	require.NoError(t, err)
	c := productionstore.MailboxContainerRequest{ID: "source", Owner: "operator", SHA256: source.BlobHash, Size: source.Size, Format: "mbox"}
	_, err = s.BeginMailboxContainer(ctx, c)
	require.NoError(t, err)
	require.NoError(t, s.PutMailboxChunk(ctx, c.Owner, c.ID, productionstore.MailboxChunk{Index: 0, SHA256: c.SHA256, Size: c.Size}))
	_, err = s.SealMailboxContainer(ctx, c.Owner, c.ID, c.SHA256, c.Size)
	require.NoError(t, err)
	_, err = s.BeginMailboxJob(ctx, c.Owner, productionstore.MailboxJobRequest{ID: "job", ContainerID: c.ID, ContainerSHA256: c.SHA256, Settings: productionstore.MailboxSettings{DestinationID: s.RootID()}})
	require.NoError(t, err)
	job, err := s.ClaimMailboxJob(ctx)
	require.NoError(t, err)
	require.NoError(t, s.RegisterMailboxArchive(ctx, productionstore.MailboxArchive{ID: "mailbox:" + job.CollectionID, Owner: c.Owner, Description: "Synthetic archive"}))
	settings, err := job.Settings.Canonical()
	require.NoError(t, err)
	location := productionstore.MailboxLocation{ContainerID: c.ID, Entry: "source.mbox", EntrySHA256: c.SHA256, Sequence: 1, End: c.Size, RawSHA256: c.SHA256, EMLSHA256: c.SHA256, EMLSize: c.Size, Separator: "From synthetic", Labels: []string{}}
	occurrence := productionstore.MailboxOccurrence{JobID: job.ID, Ordinal: 1, Location: location}
	require.NoError(t, s.StartMailboxOccurrence(ctx, job.ID, job.Claim, occurrence))
	publication := productionstore.MailboxTransferPublication{Owner: c.Owner, Request: productionstore.MailboxTransferRequest{ArchiveID: "mailbox:" + job.CollectionID, Reference: "0:1", SHA256: c.SHA256, Size: c.Size, Settings: settings, DestinationID: s.RootID(), Name: "message.eml"}, Email: email.Publication, Location: &location}
	require.NoError(t, s.CommitMailboxOccurrence(ctx, job.ID, job.Claim, occurrence, &publication))
	require.NoError(t, s.FinishMailboxJob(ctx, job.ID, job.Claim, "complete", "", true))
	return s
}

func seedMetadataImportSuggestions(t *testing.T) *store.Store {
	t.Helper()
	s := storetest.New(t)
	asset := storetest.AlbumAsset(t, s, "partly-decided.jpg")
	proposal := storetest.PutPhotoSuggestion(t, s, asset, document.PhotoDescription{Caption: "A harbor.", Tags: []string{"coast", "sunset"}})
	storetest.AcceptPhotoSuggestion(t, s, proposal, true, "coast")
	asset = storetest.AlbumAsset(t, s, "dismissed.jpg")
	proposal = storetest.PutPhotoSuggestion(t, s, asset, document.PhotoDescription{Caption: "A river."})
	_, err := s.RespondPhotoSuggestion(t.Context(), proposal.ID, storetest.DismissalOf(t.Context(), t, s, proposal))
	require.NoError(t, err)
	asset = storetest.AlbumAsset(t, s, "settled.jpg")
	proposal = storetest.PutPhotoSuggestion(t, s, asset, document.PhotoDescription{Caption: "A mountain."})
	storetest.AcceptPhotoSuggestion(t, s, proposal, true)
	return s
}

func seedMetadataImportPages(t *testing.T) *store.Store {
	t.Helper()
	s := storetest.New(t)
	request := storetest.PageStoreRequest(t, s)
	id, err := corestore.NewUUIDv4()
	require.NoError(t, err)
	job, err := s.QueuePageJob(t.Context(), id, request)
	require.NoError(t, err)
	claim, err := s.ClaimPageJob(t.Context())
	require.NoError(t, err)
	frames := storetest.PageStoreFrames(t, request)
	require.NoError(t, s.PublishPageFrames(t.Context(), claim, frames))
	recipe := storetest.PageStoreRecipe()
	require.NoError(t, s.PublishPageImage(t.Context(), claim, storetest.PageStoreImage(t, frames[0], recipe), recipe, &corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: 10}))
	require.NoError(t, s.CancelPageJob(t.Context(), job.ID, request.Binding()))
	return s
}

type failedMetadataReader struct{ err error }

func (r failedMetadataReader) Read([]byte) (int, error) { return 0, r.err }

func checkMetadataImportRollbackPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	source := storetest.New(t)
	storetest.MustFile(t, source, source.RootID(), "retained.txt", storetest.FakeHash("a1"), 9, "text/plain")
	input := storetest.ExportMetadata(t, source)
	for name, late := range map[string]bool{"interrupted stream": false, "late allocation write": true} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			setup, owner := pgtest.NewDatabase(t)
			cfg := pgschema.Config{Schema: "documents", SchemaOwner: owner}
			release := pgtest.ReserveSchemaInstall(t)
			before, err := pgschema.Setup(ctx, setup, cfg)
			release()
			require.NoError(t, err)
			var broken = io.MultiReader(bytes.NewReader(input), failedMetadataReader{errors.New("source interrupted")})
			writer := setup
			injected := false
			var injectionErr error
			if late {
				conn, err := setup.Conn(ctx)
				require.NoError(t, err)
				var config *pgx.ConnConfig
				require.NoError(t, conn.Raw(func(raw any) error {
					native, ok := raw.(*stdlib.Conn)
					require.True(t, ok)
					config = native.Conn().Config().Copy()
					return nil
				}))
				require.NoError(t, conn.Close())
				config.Tracer = storetest.RenditionQueryStart(func(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) {
					if !injected && strings.HasPrefix(data.SQL, "UPDATE node_allocation SET high_water=") {
						injectionErr = setup.QueryRowContext(ctx, `SELECT pg_terminate_backend($1,5000)`, conn.PgConn().PID()).Scan(&injected)
					}
				})
				writer = stdlib.OpenDB(*config)
				t.Cleanup(func() { require.NoError(t, writer.Close()) })
				broken = bytes.NewReader(input)
			}
			release = pgtest.ReserveSchemaInstall(t)
			err = store.ImportPostgresMetadata(ctx, writer, cfg, broken)
			release()
			require.Error(t, err)
			if late {
				require.NoError(t, injectionErr)
				require.True(t, injected)
			}

			release = pgtest.ReserveSchemaInstall(t)
			after, err := pgschema.Setup(ctx, setup, cfg)
			release()
			require.NoError(t, err)
			require.Equal(t, before, after)
			var nodes, blobs, highWater int64
			require.NoError(t, setup.QueryRowContext(ctx, `SELECT
				(SELECT COUNT(*) FROM documents.nodes), (SELECT COUNT(*) FROM documents.blobs),
				(SELECT high_water FROM documents.node_allocation WHERE singleton=1)`).Scan(&nodes, &blobs, &highWater))
			require.Equal(t, int64(1), nodes)
			require.Zero(t, blobs)
			require.Equal(t, int64(1), highWater)

			release = pgtest.ReserveSchemaInstall(t)
			err = store.ImportPostgresMetadata(ctx, setup, cfg, bytes.NewReader(input))
			release()
			require.NoError(t, err)
		})
	}
}

func checkMetadataImportAdmissionPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	ctx := t.Context()
	source := storetest.New(t)
	input := storetest.ExportMetadata(t, source)
	setup, owner := pgtest.NewDatabase(t)
	cfg := pgschema.Config{Schema: "documents", SchemaOwner: owner}
	setup.SetMaxOpenConns(1)
	var originalPath string
	require.NoError(t, setup.QueryRowContext(ctx, `SHOW search_path`).Scan(&originalPath))
	runtime := storetest.NewPostgresSchemaStore(t, setup, cfg)
	release := pgtest.ReserveSchemaInstall(t)
	err := store.ImportPostgresMetadata(ctx, runtime.DB, cfg, bytes.NewReader(input))
	release()
	require.ErrorContains(t, err, "schema owner role")
	storetest.MustDir(t, runtime, runtime.RootID(), "keep-this")
	var before, after bytes.Buffer
	require.NoError(t, runtime.ExportMetadata(ctx, &before))
	release = pgtest.ReserveSchemaInstall(t)
	err = store.ImportPostgresMetadata(ctx, setup, cfg, bytes.NewReader(input))
	release()
	require.ErrorContains(t, err, "not pristine")
	require.NoError(t, runtime.ExportMetadata(ctx, &after))
	require.Equal(t, before.String(), after.String())
	var path string
	require.NoError(t, setup.QueryRowContext(ctx, `SHOW search_path`).Scan(&path))
	require.Equal(t, originalPath, path, "the caller's pool search path stays unchanged")
	require.Zero(t, setup.Stats().InUse)
}

func checkMetadataImportKeepsFreshConsentPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	ctx := t.Context()
	source := storetest.New(t)
	request := storetest.TestProviderAuthorizationRequest()
	storetest.GrantConsentFor(t, source, request)
	_, err := source.AuthorizeProviderOperation(ctx, request)
	require.NoError(t, err)
	input := storetest.ExportMetadata(t, source)
	setup, owner := pgtest.NewDatabase(t)
	cfg := pgschema.Config{Schema: "documents", SchemaOwner: owner}
	release := pgtest.ReserveSchemaInstall(t)
	require.NoError(t, store.ImportPostgresMetadata(ctx, setup, cfg, bytes.NewReader(input)))
	release()
	runtime := storetest.NewPostgresSchemaStore(t, setup, cfg)
	_, err = runtime.AuthorizeProviderOperation(ctx, request)
	require.ErrorIs(t, err, processingstore.ErrProcessingConsentRequired)
	storetest.GrantConsentFor(t, runtime, request)
	_, err = runtime.AuthorizeProviderOperation(ctx, request)
	require.NoError(t, err)
}
