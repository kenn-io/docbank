package processing

import (
	"bytes"
	"context"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-pdf/fpdf"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/redactiontest"
	"go.kenn.io/docbank/internal/store"
)

type preparationFixture struct {
	publicationFixture

	service *Service
	request RedactionPreparationRequest
}

func newPreparationFixture(t *testing.T, text string) preparationFixture {
	t.Helper()
	// Return earlier tests' freed heaps before the process-wide RSS check.
	debug.FreeOSMemory()
	f := newPublicationFixture(t)
	// Capture/lifecycle assertions need native text, not a full Letter raster.
	pdf := fpdf.NewCustom(&fpdf.InitType{UnitStr: "pt", Size: fpdf.SizeType{Wd: 144, Ht: 144}})
	pdf.SetAutoPageBreak(false, 0)
	pdf.SetFont("Helvetica", "", 10)
	pdf.AddPage()
	for index, line := range strings.Split(text, "\n") {
		pdf.Text(12, 24+float64(index)*16, line)
	}
	var output bytes.Buffer
	require.NoError(t, pdf.Output(&output))
	data := output.Bytes()
	node := storeFile(t, f.catalog, f.blobs, "native.pdf", data, "application/pdf")
	service := mustService(t, ServiceConfig{Catalog: f.catalog, Blobs: f.blobs, Gate: newTestOperationGate(),
		SpoolDirectory: filepath.Join(t.TempDir(), "spool")})
	t.Cleanup(func() { require.NoError(t, service.Shutdown(context.Background())) })
	return preparationFixture{publicationFixture: f, service: service, request: RedactionPreparationRequest{
		Selection: processingstore.PageBinding{NodeID: node.ID, Revision: node.Revision,
			Source: document.PageSource{VersionID: node.CurrentVersionID, SHA256: node.BlobHash, Size: node.Size}}}}
}

//nolint:paralleltest // Qualified PDFium accounts for process-wide RSS.
func TestRedactionPreparationSelection(t *testing.T) {
	runtime := redactiontest.PageRuntime(t)
	f := newPreparationFixture(t, "SECRET KEEP SECRET")
	result := mustPrepareNativePDF(t, f.service, f.request, runtime)
	require.Equal(t, "SECRET KEEP SECRET", result.Map.Text)
	require.Equal(t, f.request.Selection, result.Selection)
	for _, test := range []struct {
		name   string
		change func(*RedactionPreparationRequest)
		want   error
	}{
		{"missing version", func(r *RedactionPreparationRequest) {
			r.Selection.Source.VersionID = "00000000-0000-4000-8000-000000000001"
		}, corestore.ErrNotFound},
		{"wrong owner", func(r *RedactionPreparationRequest) { r.Selection.NodeID = f.catalog.RootID() }, corestore.ErrNotFound},
		{"stale before hash", func(r *RedactionPreparationRequest) {
			r.Selection.Revision++
			r.Selection.Source.SHA256 = strings.Repeat("a", 64)
		}, corestore.ErrStaleRevision},
		{"bad hash", func(r *RedactionPreparationRequest) { r.Selection.Source.SHA256 = strings.Repeat("a", 64) }, ErrRedactionPreparationInvalid},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := f.request
			test.change(&request)
			_, err := f.service.PrepareNativePDF(t.Context(), request, runtime)
			require.ErrorIs(t, err, test.want)
		})
	}
	receipt := mustWriteBlob(t, f.blobs, strings.NewReader("replacement"))
	node, _ := mustReplace(t, f.catalog, f.request.Selection.NodeID, corestore.UnconditionalRev,
		receipt.Hash, receipt.Size, "text/plain", processingBlobPhysical(t, receipt))
	f.request.Selection.Revision = node.Revision
	old := mustPrepareNativePDF(t, f.service, f.request, runtime)
	require.Equal(t, result.Map, old.Map)
	mustTrash(t, f.catalog, node.ID, corestore.UnconditionalRev)
	_, err := f.service.PrepareNativePDF(t.Context(), f.request, runtime)
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func TestRedactionPreparationUnavailable(t *testing.T) {
	t.Parallel()
	f := newPreparationFixture(t, "SECRET KEEP SECRET")
	_, err := f.service.PrepareNativePDF(t.Context(), f.request, nil)
	require.ErrorIs(t, err, ErrRedactionPreparationUnavailable)
	f.request.Selection.Source.Size = document.MaxPageSourceBytes + 1
	_, err = f.service.PrepareNativePDF(t.Context(), f.request, nil)
	require.ErrorIs(t, err, ErrRedactionPreparationLimit)
}

//nolint:paralleltest // Qualified PDFium accounts for process-wide RSS.
func TestRedactionPreparationAdmittedRead(t *testing.T) {
	runtime := redactiontest.PageRuntime(t)
	f := newPreparationFixture(t, "RETAINED")
	entered, resume := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	defer release()
	paused := mustBlobs(t, &citationPausedCatalog{PackCatalog: store.NewPackCatalog(f.catalog),
		entered: entered, resume: resume}, filepath.Join(filepath.Dir(f.databasePath), "blobs"))
	defer func() { require.NoError(t, paused.Close()) }()
	f.service.blobs = paused
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	done := make(chan error, 1)
	var result RedactionPreparation
	go func() { var err error; result, err = f.service.PrepareNativePDF(ctx, f.request, runtime); done <- err }()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("capture stopped before I/O: %v", err)
	}
	_, err := f.service.PrepareNativePDF(ctx, f.request, runtime)
	require.ErrorIs(t, err, ErrRedactionPreparationBusy)
	err = f.service.gate.MutateContext(ctx, func() error {
		_, _, err := f.catalog.Trash(ctx, f.request.Selection.NodeID, corestore.UnconditionalRev)
		return err
	})
	require.NoError(t, err)
	release()
	require.NoError(t, <-done)
	require.Equal(t, "RETAINED", result.Map.Text)
	require.Equal(t, f.request.Selection, result.Selection)
}

//nolint:paralleltest // Qualified PDFium accounts for process-wide RSS.
func TestRedactionPreparationShutdown(t *testing.T) {
	runtime := redactiontest.PageRuntime(t)
	f := newPreparationFixture(t, "SECRET KEEP SECRET")
	entered, resume := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	defer release()
	paused := mustBlobs(t, &citationPausedCatalog{PackCatalog: store.NewPackCatalog(f.catalog),
		entered: entered, resume: resume}, filepath.Join(filepath.Dir(f.databasePath), "blobs"))
	defer func() { require.NoError(t, paused.Close()) }()
	f.service.blobs = paused
	done := make(chan error, 1)
	go func() { _, err := f.service.PrepareNativePDF(t.Context(), f.request, runtime); done <- err }()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("not admitted: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	require.NoError(t, f.service.Shutdown(ctx))
	require.ErrorIs(t, <-done, ErrRedactionPreparationUnavailable)
	_, err := f.service.PrepareNativePDF(t.Context(), f.request, runtime)
	require.ErrorIs(t, err, ErrRedactionPreparationUnavailable)
	require.NotErrorIs(t, err, context.Canceled)
}

//nolint:paralleltest // Qualified PDFium accounts for process-wide RSS.
func TestRedactionPreparationResultLimit(t *testing.T) {
	runtime := redactiontest.PageRuntime(t)
	f := newPreparationFixture(t, "SECRET KEEP SECRET")
	result, err := f.service.prepareNativePDF(t.Context(), f.request, runtime, 1)
	require.ErrorIs(t, err, ErrRedactionPreparationLimit)
	require.Empty(t, result.Map.Text)
}

//nolint:paralleltest // Qualified PDFium accounts for process-wide RSS.
func TestRedactionPreparationCanceledReadReleasesSlot(t *testing.T) {
	runtime := redactiontest.PageRuntime(t)
	f := newPreparationFixture(t, "RETAINED")
	entered, resume := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	defer release()
	paused := mustBlobs(t, &citationPausedCatalog{PackCatalog: store.NewPackCatalog(f.catalog),
		entered: entered, resume: resume}, filepath.Join(filepath.Dir(f.databasePath), "blobs"))
	defer func() { require.NoError(t, paused.Close()) }()
	f.service.blobs = paused
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := f.service.PrepareNativePDF(ctx, f.request, runtime); done <- err }()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("not admitted: %v", err)
	}
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	release()
	result := mustPrepareNativePDF(t, f.service, f.request, runtime)
	require.Equal(t, "RETAINED", result.Map.Text)
}

//nolint:paralleltest // Qualified PDFium accounts for process-wide RSS.
func TestRedactionPreparationPageLimit(t *testing.T) {
	runtime := redactiontest.PageRuntime(t)
	f := newPreparationFixture(t, "SECRET KEEP SECRET")
	pdf := fpdf.New("P", "pt", "Letter", "")
	pdf.SetFont("Helvetica", "", 12)
	for range 17 {
		pdf.AddPage()
		pdf.Text(72, 72, "retained native text")
	}
	var data bytes.Buffer
	require.NoError(t, pdf.Output(&data))
	receipt := mustWriteBlob(t, f.blobs, &data)
	node, version := mustReplace(t, f.catalog, f.request.Selection.NodeID,
		corestore.UnconditionalRev, receipt.Hash, receipt.Size, "application/pdf", processingBlobPhysical(t, receipt))
	f.request.Selection = processingstore.PageBinding{NodeID: node.ID, Revision: node.Revision,
		Source: document.PageSource{VersionID: version.ID, SHA256: receipt.Hash, Size: receipt.Size}}
	result, err := f.service.PrepareNativePDF(t.Context(), f.request, runtime)
	require.ErrorIs(t, err, ErrRedactionPreparationLimit)
	require.Empty(t, result.Map.Text)
}
