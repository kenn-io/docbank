package processing

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"uuid"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document/redaction"
	"go.kenn.io/docbank/internal/redactiontest"
)

//nolint:paralleltest // Qualified PDFium accounts for process-wide RSS.
func TestNativeRedactionRenderPhases(t *testing.T) {
	runtime := redactiontest.PageRuntime(t)
	f := newPreparationFixture(t, "SECRET KEEP SECRET")
	prep := mustPrepareNativePDF(t, f.service, f.request, runtime)
	masks := []RedactionMask{{ID: uuid.New(), Selector: redaction.Selector{Kind: "text", MapSHA256: prep.Map.SHA256, Span: &redaction.Span{End: 6}}}}
	review := mustResolveNativePDF(t, f.service, RedactionResolveRequest{Preparation: prep, Masks: masks}, runtime)
	request := RedactionRenderRequest{Preparation: prep, Masks: masks, ReviewSHA256: review.SHA256}
	for _, scenario := range []string{"success", "replaced PDF path", "changed verified PDF", "corrupt PDF", "cleanup failure", "PDF cap", "PNG cap", "ZIP cap"} {
		t.Run(scenario, func(t *testing.T) {
			controls := nativeRedactionControls{limits: defaultNativeRedactionLimits}
			verified, packaged, sent := false, false, false
			var originalPDF []byte
			controls.hooks.beforeVerify = func(file *os.File) error {
				rel, err := filepath.Rel(f.service.spoolDirectory, file.Name())
				require.NoError(t, err)
				require.True(t, filepath.IsLocal(rel))
				for _, pattern := range []string{"docbank-source-*", "docbank-fresh-*"} {
					files, err := filepath.Glob(filepath.Join(filepath.Dir(file.Name()), pattern))
					require.NoError(t, err)
					require.Empty(t, files)
				}
				if scenario == "corrupt PDF" {
					_, err := file.WriteAt([]byte("broken"), 0)
					return err
				}
				return nil
			}
			controls.hooks.afterVerify = func(dir string) error {
				verified = true
				pdfs, err := filepath.Glob(filepath.Join(dir, "redacted-*.pdf"))
				require.NoError(t, err)
				require.Len(t, pdfs, 1)
				originalPDF, err = os.ReadFile(pdfs[0])
				require.NoError(t, err)
				if scenario == "replaced PDF path" {
					require.NoError(t, os.Rename(pdfs[0], pdfs[0]+".original"))
					require.NoError(t, os.WriteFile(pdfs[0], []byte("replacement"), 0600))
				}
				if scenario == "changed verified PDF" {
					require.NoError(t, os.WriteFile(pdfs[0], bytes.Repeat([]byte("x"), len(originalPDF)), 0600))
				}
				files, err := filepath.Glob(filepath.Join(dir, "*.png"))
				require.NoError(t, err)
				require.NotEmpty(t, files)
				snapshots, err := filepath.Glob(filepath.Join(dir, "docbank-verify-*"))
				require.NoError(t, err)
				require.Empty(t, snapshots)
				if scenario == "cleanup failure" {
					require.NoError(t, os.Remove(files[0]))
					require.NoError(t, os.Mkdir(files[0], 0700))
					require.NoError(t, os.WriteFile(filepath.Join(files[0], "occupied"), []byte("synthetic"), 0600))
				}
				return nil
			}
			controls.hooks.beforePackage = func(dir string) error {
				packaged = true
				files, err := filepath.Glob(filepath.Join(dir, "*.png"))
				require.NoError(t, err)
				require.Empty(t, files)
				return nil
			}
			if scenario == "PDF cap" {
				controls.limits.pdf = 64
			}
			if scenario == "ZIP cap" {
				controls.limits.archive = 64
			}
			if scenario == "PNG cap" {
				controls.limits.png = 64
			}
			var output bytes.Buffer
			err := f.service.renderNativePDF(t.Context(), request, runtime, func(_ context.Context, r io.Reader, a RedactionArchive) error {
				sent = true
				require.Equal(t, review.SHA256, a.Receipt.ReviewSHA256)
				_, err := io.Copy(&output, r)
				return err
			}, controls)
			if scenario == "success" || scenario == "replaced PDF path" {
				require.NoError(t, err)
				require.True(t, verified)
				require.True(t, packaged)
				require.True(t, sent)
				archive, err := zip.NewReader(bytes.NewReader(output.Bytes()), int64(output.Len()))
				require.NoError(t, err)
				require.Len(t, archive.File, 3)
				require.Equal(t, []string{"redacted.pdf", "redacted.txt", "receipt.json"}, []string{archive.File[0].Name, archive.File[1].Name, archive.File[2].Name})
				pdfStream, err := archive.File[0].Open()
				require.NoError(t, err)
				pdfBytes, err := io.ReadAll(pdfStream)
				require.NoError(t, err)
				require.NoError(t, pdfStream.Close())
				require.Equal(t, sha256HexBytes(originalPDF), sha256HexBytes(pdfBytes))
				stream, err := archive.File[1].Open()
				require.NoError(t, err)
				text, err := io.ReadAll(stream)
				require.NoError(t, err)
				require.NoError(t, stream.Close())
				require.Equal(t, "[REDACTED] KEEP SECRET\f", string(text))
			} else {
				require.Error(t, err)
				require.False(t, sent)
				require.Equal(t, scenario == "ZIP cap" || scenario == "changed verified PDF", packaged)
				if scenario == "changed verified PDF" {
					require.ErrorIs(t, err, ErrRedactionPreparationIntegrity)
				}
				if scenario == "corrupt PDF" {
					require.ErrorIs(t, err, ErrRedactionPreparationIntegrity)
					require.False(t, verified)
				}
				if scenario == "PDF cap" || scenario == "PNG cap" || scenario == "ZIP cap" {
					require.ErrorIs(t, err, ErrRedactionPreparationLimit)
				}
			}
			entries, err := os.ReadDir(f.service.spoolDirectory)
			require.NoError(t, err)
			require.Empty(t, entries)
		})
	}
	// Every failed operation must relinquish admission, not only delete its files.
	mustResolveNativePDF(t, f.service, RedactionResolveRequest{Preparation: prep, Masks: masks}, runtime)
	// Shutdown after a completed transfer must not turn success into a transport failure.
	err := f.service.RenderNativePDF(t.Context(), request, runtime,
		func(_ context.Context, reader io.Reader, _ RedactionArchive) error {
			_, err := io.Copy(io.Discard, reader)
			require.NoError(t, err)
			f.service.Stop()
			return nil
		})
	require.NoError(t, err)
	require.NoError(t, f.service.Shutdown(t.Context()))
	entries, err := os.ReadDir(f.service.spoolDirectory)
	require.NoError(t, err)
	require.Empty(t, entries)
}

//nolint:paralleltest // Qualified PDFium accounts for process-wide RSS.
func TestRedactionOperationRenderCancellation(t *testing.T) {
	runtime := redactiontest.PageRuntime(t)
	f := newPreparationFixture(t, "SECRET KEEP SECRET")
	prep := mustPrepareNativePDF(t, f.service, f.request, runtime)
	masks := []RedactionMask{{ID: uuid.New(), Selector: redaction.Selector{Kind: "page", MapSHA256: prep.Map.SHA256, Pages: []int{1}}}}
	request := RedactionResolveRequest{Preparation: prep, Masks: masks}
	review := mustResolveNativePDF(t, f.service, request, runtime)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	entered := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- f.service.RenderNativePDF(ctx, RedactionRenderRequest{Preparation: prep, Masks: masks, ReviewSHA256: review.SHA256}, runtime, func(ctx context.Context, _ io.Reader, _ RedactionArchive) error {
			close(entered)
			<-ctx.Done()
			return ctx.Err()
		})
	}()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("render stopped before delivery: %v", err)
	}
	_, err := f.service.ResolveNativePDF(t.Context(), request, runtime)
	busy, ok := errors.AsType[*NativePDFBusyError](err)
	require.True(t, ok)
	require.Equal(t, "render", busy.Operation)
	_, err = f.service.PrepareNativePDF(t.Context(), f.request, runtime)
	require.ErrorIs(t, err, ErrRedactionPreparationBusy)
	require.NoError(t, f.service.gate.MaintainContext(t.Context(), func() error { return nil }), "capture must end before transmission")
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	mustResolveNativePDF(t, f.service, request, runtime)
	entries, err := os.ReadDir(f.service.spoolDirectory)
	require.NoError(t, err)
	require.Empty(t, entries)
}

//nolint:paralleltest // Qualified PDFium accounts for process-wide RSS.
func TestNativeRedactionWrappedHyphen(t *testing.T) {
	runtime := redactiontest.PageRuntime(t)
	f := newPreparationFixture(t, "Secret name. An exam-\nple well-known 555-1234.")
	prep := mustPrepareNativePDF(t, f.service, f.request, runtime)
	t.Run("mask ends after visible hyphen", func(t *testing.T) {
		span := redaction.Span{Start: int64(len("Secret name. An ")), End: int64(len("Secret name. An exam-"))}
		masks := []RedactionMask{{ID: uuid.New(), Selector: redaction.Selector{Kind: "text", MapSHA256: prep.Map.SHA256, Span: &span}}}
		mustResolveNativePDF(t, f.service, RedactionResolveRequest{Preparation: prep, Masks: masks}, runtime)
	})
	masks := []RedactionMask{{ID: uuid.New(), Selector: redaction.Selector{Kind: "text", MapSHA256: prep.Map.SHA256, Span: &redaction.Span{End: 6}}}}
	review := mustResolveNativePDF(t, f.service, RedactionResolveRequest{Preparation: prep, Masks: masks}, runtime)
	request := RedactionRenderRequest{Preparation: prep, Masks: masks, ReviewSHA256: review.SHA256}
	var output bytes.Buffer
	err := f.service.RenderNativePDF(t.Context(), request, runtime, func(_ context.Context, r io.Reader, _ RedactionArchive) error {
		_, err := io.Copy(&output, r)
		return err
	})
	require.NoError(t, err)
	archive, err := zip.NewReader(bytes.NewReader(output.Bytes()), int64(output.Len()))
	require.NoError(t, err)
	retained, err := fs.ReadFile(archive, "redacted.txt")
	require.NoError(t, err)
	require.Contains(t, string(retained), "exam-\nple")
	require.NotContains(t, string(retained), "Secret")
	t.Run("PDF reading order", func(t *testing.T) {
		if _, err := exec.LookPath("pdftotext"); err != nil {
			t.Skip("pdftotext unavailable")
		}
		pdf, err := fs.ReadFile(archive, "redacted.pdf")
		require.NoError(t, err)
		cmd := exec.CommandContext(t.Context(), "pdftotext", "-layout", "-", "-")
		cmd.Stdin = bytes.NewReader(pdf)
		text, err := cmd.Output()
		require.NoError(t, err)
		require.Contains(t, strings.Join(strings.Fields(string(text)), " "), "An exam- ple well-known 555-1234.")
	})
}
