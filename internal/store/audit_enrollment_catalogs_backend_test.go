package store

import (
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/audithistory"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/productionstore"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func retainedMetadataCatalogSeeds() map[string]func(*testing.T) *Store {
	return map[string]func(*testing.T) *Store{
		"processing": func(t *testing.T) *Store {
			t.Helper()
			s := newTestStore(t)
			_, _, build := seedProcessingMetadataCatalog(t, s)
			require.NoError(t, s.PutCurrentRenditionRoot(t.Context(), processingstore.CurrentRenditionRoot{
				ID: "retained-build", Kind: processingstore.RenditionRootRetention,
				TargetKind: processingstore.RenditionRootBuild, TargetID: build.ID,
				FencingToken: 1, RecordedAt: build.CompletedAt,
			}))
			return s
		},
		"embeddings": func(t *testing.T) *Store {
			t.Helper()
			s, version, profile, attachment := newEmbeddingCatalogFixture(t)
			for _, input := range []struct {
				kind                processingstore.EmbeddingInputKind
				binding, attachment string
			}{
				{document.EmbeddingInputOriginalFile, "optional", ""},
				{document.EmbeddingInputRenditionChunk, "chunk", attachment},
			} {
				record := embeddingSetFixture(t.Context(), s, version, profile.Fingerprint, input.kind, input.binding, input.attachment)
				require.NoError(t, s.StageEmbeddingSet(t.Context(), record))
				require.NoError(t, s.PublishEmbeddingHead(t.Context(), processingstore.EmbeddingHeadRecord{
					FencingToken: 1, Key: processingstore.EmbeddingHeadKey{ContentVersionID: version, BindingID: input.binding, InputKind: input.kind},
					SetID: record.ID, VectorSpaceID: record.VectorSpace.ID, ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: embeddingCatalogTime,
				}))
			}
			return s
		},
		"pages and numbering": func(t *testing.T) *Store {
			t.Helper()
			s := newTestStore(t)
			snapshot, inputs := batesFixture(t, s)
			namespace, err := s.EnsureBatesNamespace(t.Context(), "DOC", "", 6)
			require.NoError(t, err)
			_, err = s.ReserveBatesRange(t.Context(), batesRequest(t, namespace, snapshot, inputs))
			require.NoError(t, err)
			return s
		},
		"received package": func(t *testing.T) *Store {
			t.Helper()
			s := newTestStore(t)
			seedReceivedPackage(t, s, "collection")
			return s
		},
		"email and media": func(t *testing.T) *Store {
			t.Helper()
			s := newTestStore(t)
			email := newEmailFixture(t, s, "message.eml")
			_, err := s.PublishEmailGeneration(t.Context(), email.publication)
			require.NoError(t, err)
			_, err = s.RetainSuppliedMedia(t.Context(), suppliedMediaPublicationFixture(t, s))
			require.NoError(t, err)
			return s
		},
		"mailbox": func(t *testing.T) *Store {
			t.Helper()
			s := newTestStore(t)
			request := productionstore.MailboxContainerRequest{ID: "synthetic-mailbox", Owner: "operator", SHA256: fakeHash("ac"), Size: 3, Format: "mbox"}
			_, err := s.BeginMailboxContainer(t.Context(), request)
			require.NoError(t, err)
			require.NoError(t, s.RecordRenditionBlob(t.Context(), request.SHA256, 3, corestore.BlobPhysical{Encoding: "raw", StoredBytes: 3, PackEligible: true, Created: true}))
			require.NoError(t, s.PutMailboxChunk(t.Context(), request.Owner, request.ID, productionstore.MailboxChunk{Index: 0, SHA256: request.SHA256, Size: 3}))
			_, err = s.SealMailboxContainer(t.Context(), request.Owner, request.ID, request.SHA256, 3)
			require.NoError(t, err)
			return s
		},
		"detected faces": func(t *testing.T) *Store {
			t.Helper()
			fixture := newFaceDetectionTestFixture(t)
			require.NoError(t, fixture.scan("b1",
				document.FaceObservation{
					Box:  document.FaceBox{X: .1, Y: .1, Width: .2, Height: .2},
					Roll: new(0.0), Facing: new(.9), EyesOpen: new(true), Smile: new(false),
				},
				document.FaceObservation{Box: document.FaceBox{X: .7, Y: .7, Width: .2, Height: .2}},
			))
			return fixture.s
		},
		"photo checkout": func(t *testing.T) *Store {
			t.Helper()
			s := newTestStore(t)
			asset := albumAsset(t, s, "photo.jpg")
			_, _, _, err := s.CreatePhotoCheckout(t.Context(), photostore.PhotoCheckoutSelection{AssetIDs: []string{asset.ID}}, "synthetic-checkout", "", 100)
			require.NoError(t, err)
			return s
		},
		"people": func(t *testing.T) *Store {
			t.Helper()
			s := newTestStore(t)
			file := mustFile(t, s, s.RootID(), "report.txt", fakeHash("a1"), 9, "text/plain")
			person := mustPerson(t, s, "Example Person", "operator")
			person, identity := addTestPersonIdentity(t, s, person, "email", "person@example.test", "enrollment")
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

// Enrollment must validate retained catalogs even when their documents are
// outside the new scope. Use native publications so nested readers see real rows.
func checkAuditEnrollmentCatalogsPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	for name, seed := range retainedMetadataCatalogSeeds() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			setup, owner, login := newTemplateDatabase(t)
			source := seed(t)
			target := mustDir(t, source, source.RootID(), "Audited")
			destination := openPostgresStore(t, owner, login)
			destination.Vault = source.Vault
			_, err := setup.ExecContext(t.Context(), `UPDATE documents.vault_metadata SET vault_uid=$1`, source.Vault)
			require.NoError(t, err)
			copyStoreCatalogFixture(t, source, setup, postgresEnrollmentCatalogs)
			plan, err := destination.PreviewInitialAudit(t.Context(), target.ID, "cli", nil)
			require.NoError(t, err)
			want, err := source.EnableInitialAudit(t.Context(), plan)
			require.NoError(t, err)
			got, err := destination.EnableInitialAudit(t.Context(), plan)
			require.NoError(t, err)
			require.Equal(t, want, got)
			wantRecords, err := audithistory.LoadInitialAuditRecords(t.Context(), source.DB)
			require.NoError(t, err)
			records, err := audithistory.LoadInitialAuditRecords(t.Context(), destination.DB)
			require.NoError(t, err)
			require.Len(t, records, len(wantRecords))
			for kind, group := range wantRecords {
				require.ElementsMatch(t, group, records[kind], kind)
			}
		})
	}
}

func checkAuditEnrollmentFreshPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	_, owner, login := newTemplateDatabase(t)
	s := openPostgresStore(t, owner, login)
	plan, err := s.PreviewInitialAudit(t.Context(), s.RootID(), "cli", nil)
	require.NoError(t, err)
	status, err := s.EnableInitialAudit(t.Context(), plan)
	require.NoError(t, err)
	require.Len(t, status.Scopes, 1)
	_, err = s.EnableInitialAudit(t.Context(), plan)
	require.ErrorIs(t, err, corestore.ErrAuditAlreadyEnabled)
}

func checkAuditEnrollmentChangedPreviewPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	setup, owner, login := newTemplateDatabase(t)
	destination := openPostgresStore(t, owner, login)
	source := newTestStore(t)
	source.Vault = destination.Vault
	_, err := source.WriteDB.ExecContext(t.Context(), `UPDATE vault_metadata SET vault_uid=$1`, source.Vault)
	require.NoError(t, err)
	first := mustDir(t, source, source.RootID(), "First")
	second := mustDir(t, source, source.RootID(), "Second")
	copyStoreCatalogFixture(t, source, setup, postgresEnrollmentCatalogs)
	for _, target := range []corestore.Node{first, second} {
		plan, err := destination.PreviewInitialAudit(t.Context(), target.ID, "cli", nil)
		require.NoError(t, err)
		// A real directory write changes the frozen topology and allocation head.
		mustDir(t, source, first.ID, "Created after "+target.Name)
		copyStoreCatalogFixture(t, source, setup, postgresEnrollmentCatalogs)
		before, err := destination.AuditStatus(t.Context(), nil)
		require.NoError(t, err)
		_, err = destination.EnableInitialAudit(t.Context(), plan)
		require.ErrorIs(t, err, corestore.ErrAuditPreviewStale)
		status, err := destination.AuditStatus(t.Context(), nil)
		require.NoError(t, err)
		require.Equal(t, before, status)
		plan, err = destination.PreviewInitialAudit(t.Context(), target.ID, "cli", nil)
		require.NoError(t, err)
		want, err := source.EnableInitialAudit(t.Context(), plan)
		require.NoError(t, err)
		got, err := destination.EnableInitialAudit(t.Context(), plan)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
}

func checkAuditEnrollmentPhotoReceiptPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	setup, owner, login := newTemplateDatabase(t)
	destination := openPostgresStore(t, owner, login)
	source := newTestStore(t)
	source.Vault = destination.Vault
	_, err := source.WriteDB.ExecContext(t.Context(), `UPDATE vault_metadata SET vault_uid=$1`, source.Vault)
	require.NoError(t, err)
	asset := albumAsset(t, source, "photo.jpg")
	receipt, err := editPhotoAuthored(t.Context(), source, []photostore.PhotoAuthoredTarget{{FileID: asset.Files[0].ID, Revision: 1, Patch: vaultrecord.PhotoAuthoredPatch{Rating: new(3)}}})
	require.NoError(t, err)
	target := mustDir(t, source, source.RootID(), "Audited")
	copyStoreCatalogFixture(t, source, setup, postgresEnrollmentCatalogs)
	plan, err := destination.PreviewInitialAudit(t.Context(), target.ID, "cli", nil)
	require.NoError(t, err)
	// Keep canonical receipt fields consistent, but refer to a different node.
	receipt.Before[0].NodeID = target.ID
	receipt.After[0].NodeID = target.ID
	beforeJSON, err := json.Marshal(receipt.Before, json.Deterministic(true))
	require.NoError(t, err)
	afterJSON, err := json.Marshal(receipt.AfterState(), json.Deterministic(true))
	require.NoError(t, err)
	lookup, err := photostore.PhotoReceiptQueryJSON("authored", string(afterJSON))
	require.NoError(t, err)
	_, err = setup.ExecContext(t.Context(), `UPDATE documents.photo_change_receipts
 SET before_json=$1,after_json=$2,query_json=$3 WHERE receipt_id=$4`, string(beforeJSON), string(afterJSON), lookup, receipt.ReceiptID)
	require.NoError(t, err)

	_, err = destination.EnableInitialAudit(t.Context(), plan)
	require.ErrorContains(t, err, "authored receipts reference missing or different file nodes")
	counts, err := audithistory.AuditAuthorityCounts(t.Context(), destination.DB)
	require.NoError(t, err)
	require.Equal(t, [5]int64{}, counts)
}
