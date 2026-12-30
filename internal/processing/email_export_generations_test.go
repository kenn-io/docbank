package processing

import (
	"bytes"
	"encoding/json/v2"
	"strings"
	"testing"
	"time"

	"github.com/go-pdf/fpdf"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/bundle"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/processingstore"
)

func TestExportEmailPDFMatchesSelectedAttachmentGeneration(t *testing.T) {
	t.Parallel()
	f := newEmailPipelineFixture(t)
	target := f.add(t, "synthetic.eml", emailPipelineSource, "message/rfc822")
	current := mustEmailTarget(t, f.catalog, f.blobs, f.spool, target)
	// A toolchain change gives the same source a different decoder recipe.
	// Retain a validated historical recipe without running an older decoder.
	historicalEvidence := current.Evidence
	historicalEvidence.Recipe.GoVersion += "-historical-test"
	raw, _, err := document.MarshalEmailV1(historicalEvidence)
	require.NoError(t, err)
	historical, err := f.catalog.PublishEmailGeneration(t.Context(), peoplestore.EmailPublication{ContentVersionID: target.Version.ID, CanonicalJSON: raw, Artifacts: current.Generation.Artifacts})
	require.NoError(t, err)
	pdf := fpdf.New("P", "mm", "A4", "")
	pdf.AddPage()
	pdf.SetFont("Helvetica", "", 12)
	pdf.Text(20, 20, "Synthetic generation export")
	var rendered bytes.Buffer
	require.NoError(t, pdf.Output(&rendered))
	runtime := &EmailPDFRuntime{Catalog: f.catalog, Blobs: f.blobs, Renderer: pdfTestRenderer{rendered.Bytes()}, Recipe: document.EmailPDFRecipeV1{Contract: document.EmailPDFContract, RendererVersion: "synthetic-test", RendererSHA256: strings.Repeat("a", 64), WorkerSHA256: strings.Repeat("b", 64), FontsSHA256: strings.Repeat("c", 64), BubblewrapSHA256: strings.Repeat("d", 64), Paper: "A4"}}
	worker := mustRenditionWorker(t, RenditionWorkerConfig{Catalog: f.catalog, Blobs: f.blobs, Runtime: runtime, Gate: newTestOperationGate(), Owner: "generation-export", LeaseDuration: time.Minute, IdleDelay: time.Millisecond})
	render := func(generation string) string {
		request, err := runtime.Request(t.Context(), target.Version.ID, generation, "A4")
		require.NoError(t, err)
		grantWorkerConsent(t, f.catalog, request)
		job, _ := mustEnqueueRendition(t, f.catalog, request)
		_, err = worker.RunJob(t.Context(), job.ID)
		require.NoError(t, err)
		status := mustRenditionJob(t, f.catalog, job.ID)
		require.Equal(t, processingstore.RenditionJobCompleted, status.State)
		return request.Profile.Fingerprint
	}
	historicalProfile := render(historical.Generation.ID)
	current = mustEmailTarget(t, f.catalog, f.blobs, f.spool, target)
	require.NotEqual(t, historical.Generation.ID, current.Generation.ID)
	publication := mustPublishEmail(t, f.catalog, f.blobs, pipelineDocumentRequest(t, f, current, "current-inventory"))
	historicalPublication := mustPublishEmail(t, f.catalog, f.blobs, pipelineDocumentRequest(t, f, historical, "historical-inventory"))
	source, err := f.catalog.CreateExportSource(t.Context(), "owner", bundle.SourceRequest{OperationID: uuid.NewString(), Kind: "nodes", NodeIDs: []int64{target.Version.NodeID}}, nil)
	require.NoError(t, err)
	recipe := mustCanonical(t, runtime.Recipe)
	for _, policy := range []bundle.RolePolicy{
		{Role: "email_pdf", RecipeSHA256: renditionBytesSHA256(recipe)},
		{Role: "email_pdf", ProfileFingerprint: historicalProfile},
	} {
		request := bundle.PlanRequest{OperationID: uuid.NewString(), SourceID: source.ID, MemberHash: source.MemberHash, Roles: []bundle.RolePolicy{policy, {Role: "attachment_original"}}, Publications: []bundle.PublicationSelection{{VersionID: target.Version.ID, OperationID: publication.OperationID}}}
		_, err = f.catalog.CreateExportPlan(t.Context(), "owner", request)
		require.ErrorIs(t, err, bundle.ErrUnavailable)
		request.OperationID = uuid.NewString()
		request.Roles[0].AllowUnavailable = true
		plan := mustExportPlan(t, f.catalog, request)
		require.NoError(t, f.catalog.WalkExportDocuments(t.Context(), plan.ID, func(d bundle.Document) error {
			if d.Attachment == nil {
				require.Equal(t, "unavailable", d.Roles[0].Status)
				require.Equal(t, current.Generation.ID, d.Inventory.GenerationID)
			}
			return nil
		}))
	}
	currentProfile := render(current.Generation.ID)
	for _, selection := range []struct{ operation, generation, profile string }{
		{publication.OperationID, current.Generation.ID, currentProfile},
		{historicalPublication.OperationID, historical.Generation.ID, historicalProfile},
	} {
		for _, policy := range []bundle.RolePolicy{
			{Role: "email_pdf", RecipeSHA256: renditionBytesSHA256(recipe)},
			{Role: "email_pdf", ProfileFingerprint: selection.profile},
		} {
			plan := mustExportPlan(t, f.catalog, bundle.PlanRequest{OperationID: uuid.NewString(), SourceID: source.ID, MemberHash: source.MemberHash, Roles: []bundle.RolePolicy{policy, {Role: "attachment_original"}}, Publications: []bundle.PublicationSelection{{VersionID: target.Version.ID, OperationID: selection.operation}}})
			require.NoError(t, f.catalog.WalkExportDocuments(t.Context(), plan.ID, func(d bundle.Document) error {
				if d.Attachment == nil {
					var receipt document.EmailPDFReceiptV1
					require.NoError(t, json.Unmarshal(d.Roles[0].Recipe, &receipt))
					require.Equal(t, selection.generation, receipt.Binding.GenerationID)
				}
				return nil
			}))
		}
	}
	_, err = f.catalog.CreateExportPlan(t.Context(), "owner", bundle.PlanRequest{OperationID: uuid.NewString(), SourceID: source.ID, MemberHash: source.MemberHash, Roles: []bundle.RolePolicy{{Role: "email_pdf", RecipeSHA256: renditionBytesSHA256(recipe)}}})
	require.ErrorIs(t, err, bundle.ErrConflict, "without an attachment selection, two PDF generations remain ambiguous")
	require.NoError(t, f.catalog.ValidateMetadata(t.Context()))
}
