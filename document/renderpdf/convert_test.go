package renderpdf

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-pdf/fpdf"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document/internal/formatdetect"
	"go.kenn.io/docbank/document/ocr"
)

const testRunnerIdentity = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

type recordingRunner struct {
	identity  string
	output    []byte
	pdf       []byte
	calls     []Request
	err       error
	failStage string
}

func (runner *recordingRunner) Identity() string { return runner.identity }

func (runner *recordingRunner) Run(_ context.Context, request Request) (StageResult, error) {
	runner.calls = append(runner.calls, request)
	if runner.err != nil && (runner.failStage == "" || runner.failStage == request.Stage) {
		return StageResult{}, runner.err
	}
	output := runner.output
	if request.Stage == "pdf" {
		output = runner.pdf
		if output == nil {
			output = testPDFBytes()
		}
	}
	return stageResult(request, output), nil
}

func TestConvertSafeDOCXAndReceiptSource(t *testing.T) {
	normalized := flatODF(FlatTextKind, "<text:p xmlns:text=\"urn:oasis:names:tc:opendocument:xmlns:text:1.0\">Hello</text:p>")
	runner := &recordingRunner{identity: testRunnerIdentity, output: normalized}
	policy := testPolicy(t, runner)
	original := zipDocument(t, "docx")
	source := testSource(t, original, docxMediaType)
	result, err := Convert(t.Context(), source, "docx", policy)
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Len(t, runner.calls, 2)
	assert.Equal(t, "normalize", runner.calls[0].Stage)
	assert.Equal(t, "pdf", runner.calls[1].Stage)
	assert.Equal(t, normalized, runner.calls[1].Input)
	receipt := result.Receipt()
	assert.Equal(t, "docx", receipt.SourceFormat)
	assert.Equal(t, digest(original), receipt.SourceSHA256)
	assert.Equal(t, digest(normalized), receipt.NormalizedSHA256)
	pdf := result.PDF()
	assert.Equal(t, digest(pdf), receipt.PDFSHA256)
	fresh, err := result.Source()
	require.NoError(t, err)
	defer func() { _ = fresh.Content.Close() }()
	assert.Equal(t, "application/pdf", fresh.MediaType)
	assert.Equal(t, int64(len(pdf)), fresh.Size)
	assert.Equal(t, receipt.PDFSHA256, fresh.SHA256)
	got, err := io.ReadAll(fresh.Content)
	require.NoError(t, err)
	assert.Equal(t, pdf, got)
	pdf[0] ^= 1
	assert.NotEqual(t, pdf[0], result.PDF()[0])
}

func TestTrustedWarmupFixturesArePinnedAndAdmitted(t *testing.T) {
	docx := trustedDOCXFixture()
	assert.Equal(t, trustedDOCXWarmupSHA256, digest(docx))
	reader, err := zip.NewReader(bytes.NewReader(docx), int64(len(docx)))
	require.NoError(t, err)
	fixedTime := reader.File[0].Modified
	fixedDate, fixedClock := reader.File[0].ModifiedDate, reader.File[0].ModifiedTime
	assert.Equal(t, []string{"[Content_Types].xml", "_rels/.rels", "word/document.xml", "word/styles.xml"}, func() []string {
		names := make([]string, 0, len(reader.File))
		for _, file := range reader.File {
			names = append(names, file.Name)
			assert.Equal(t, uint16(0), file.Flags)
			assert.Equal(t, zip.Store, file.Method)
			assert.Equal(t, fixedTime, file.Modified)
			assert.Equal(t, fixedDate, file.ModifiedDate)
			assert.Equal(t, fixedClock, file.ModifiedTime)
			assert.Equal(t, file.UncompressedSize64, file.CompressedSize64)
		}
		return names
	}())
	candidate, err := formatdetect.DetectFormat(bytes.NewReader(docx), int64(len(docx)), docxMediaType)
	require.NoError(t, err)
	assert.Equal(t, "docx", candidate.ID)
	fodt := []byte(trustedFODTFixture)
	assert.Equal(t, trustedFODTWarmupSHA256, digest(fodt))
	_, err = Scan(fodt, FlatTextKind, DefaultLimits())
	require.NoError(t, err)
	for _, kind := range []string{FlatPresKind, FlatCalcKind} {
		fixture := trustedWarmupFixture(kind)
		require.NotEmpty(t, fixture)
		assert.Equal(t, trustedWarmupDigest(kind), digest(fixture))
		_, err = Scan(fixture, kind, DefaultLimits())
		require.NoError(t, err)
	}
}

func TestRenderProfilesCoverRenderLane(t *testing.T) {
	want := []struct {
		id, kind, input, output, normalize, pdf, sourceWarmup string
	}{
		{"docx", FlatTextKind, "source.docx", "source.fodt", "OpenDocument Text Flat XML", "writer_pdf_Export", "docx"},
		{"doc", FlatTextKind, "source.doc", "source.fodt", "OpenDocument Text Flat XML", "writer_pdf_Export", FlatTextKind},
		{"odt", FlatTextKind, "source.odt", "source.fodt", "OpenDocument Text Flat XML", "writer_pdf_Export", FlatTextKind},
		{"rtf", FlatTextKind, "source.rtf", "source.fodt", "OpenDocument Text Flat XML", "writer_pdf_Export", FlatTextKind},
		{"ppt", FlatPresKind, "source.ppt", "source.fodp", "OpenDocument Presentation Flat XML", "impress_pdf_Export", FlatPresKind},
		{"xls", FlatCalcKind, "source.xls", "source.fods", "OpenDocument Spreadsheet Flat XML", "calc_pdf_Export", FlatCalcKind},
		{"ods", FlatCalcKind, "source.ods", "source.fods", "OpenDocument Spreadsheet Flat XML", "calc_pdf_Export", FlatCalcKind},
		{"xlsx", FlatCalcKind, "source.xlsx", "source.fods", "OpenDocument Spreadsheet Flat XML", "calc_pdf_Export", FlatCalcKind},
	}
	require.Len(t, renderProfiles, len(want))
	for index, expected := range want {
		profile := renderProfiles[index]
		assert.Equal(t, expected.id, profile.ID)
		assert.Equal(t, expected.kind, profile.kind)
		assert.Equal(t, expected.input, profile.inputName)
		assert.Equal(t, expected.output, profile.outputName)
		assert.Equal(t, expected.normalize, profile.normalizeMime)
		assert.Equal(t, expected.pdf, profile.pdfFilter)
		assert.Equal(t, expected.sourceWarmup, profile.sourceWarmup)
		assert.True(t, Supports(expected.id))
	}
	for _, id := range []string{"pdf", "pptx", "numbers", "csv", "txt"} {
		assert.False(t, Supports(id))
	}
}

func TestConvertRejectsUnsafeNormalizedOutputBeforePDFStage(t *testing.T) {
	tests := []struct {
		name       string
		normalized string
	}{
		{name: "external href", normalized: string(flatODF(FlatTextKind,
			"<draw:image xmlns:draw=\"urn:oasis:names:tc:opendocument:xmlns:drawing:1.0\" xmlns:xlink=\"http://www.w3.org/1999/xlink\" xlink:href=\"https://example.test/pixel.png\"/>"))},
		{name: "linked field", normalized: string(flatODF(FlatTextKind,
			"<f>WEBSERVICE(\"https://example.test\")</f>"))},
		{name: "opaque object", normalized: string(flatODF(FlatTextKind,
			"<draw:object xmlns:draw=\"urn:oasis:names:tc:opendocument:xmlns:drawing:1.0\"/>"))},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			runner := &recordingRunner{identity: testRunnerIdentity, output: []byte(testCase.normalized)}
			policy := testPolicy(t, runner)
			_, err := Convert(t.Context(), testSource(t, zipDocument(t, "docx"), docxMediaType), "docx", policy)
			require.ErrorIs(t, err, ErrSourceRejected)
			assert.Len(t, runner.calls, 1)
		})
	}
}

func TestConvertRejectsExternalNamedFormulaAfterApproval(t *testing.T) {
	const sheet = `<office:spreadsheet xmlns:table="urn:oasis:names:tc:opendocument:xmlns:table:1.0">
		<table:table table:name="Sheet1"><table:table-row><table:table-cell table:formula="of:=rate"/></table:table-row></table:table>
		<table:named-expressions><table:named-expression table:name="rate" table:expression="of:=['file:///rates.ods'#$Sheet1.A1]"/></table:named-expressions>
	</office:spreadsheet>`
	var original bytes.Buffer
	archive := zip.NewWriter(&original)
	mime := flatKindMIMETypes[FlatCalcKind]
	require.NoError(t, writeZip(archive, "mimetype", mime))
	require.NoError(t, writeZip(archive, "META-INF/manifest.xml", "<manifest/>"))
	require.NoError(t, writeZip(archive, "content.xml", `<office:document-content xmlns:office="urn:oasis:names:tc:opendocument:xmlns:office:1.0"><office:body>`+sheet+`</office:body></office:document-content>`))
	require.NoError(t, archive.Close())
	runner := &recordingRunner{identity: testRunnerIdentity, output: flatODF(FlatCalcKind, sheet)}
	approved, err := testPolicy(t, runner).WithOfficeExternalReferences(digest(original.Bytes()))
	require.NoError(t, err)
	_, err = Convert(t.Context(), testSource(t, original.Bytes(), mime), "ods", approved)
	require.ErrorContains(t, err, "external or linked formula")
	require.Len(t, runner.calls, 1)
}

func TestConvertExternalReferencesRequireReviewedSource(t *testing.T) {
	const image = `<draw:image xmlns:draw="urn:oasis:names:tc:opendocument:xmlns:drawing:1.0" xmlns:xlink="http://www.w3.org/1999/xlink" xlink:href="https://example.invalid/logo.png"/>`
	runner := &recordingRunner{identity: testRunnerIdentity, output: flatODF(FlatTextKind, image)}
	policy := testPolicy(t, runner)
	original := zipDocument(t, "docx")
	other, err := policy.WithOfficeExternalReferences(digest([]byte("another source")))
	require.NoError(t, err)
	for _, p := range []Policy{policy, other} {
		_, err := Convert(t.Context(), testSource(t, original, docxMediaType), "docx", p)
		require.ErrorIs(t, err, ErrOfficeExternalReference)
	}
	require.Len(t, runner.calls, 2)
	approved, err := policy.WithOfficeExternalReferences(digest(original))
	require.NoError(t, err)
	require.NotEqual(t, policy.Fingerprint(), approved.Fingerprint())
	result, err := Convert(t.Context(), testSource(t, original, docxMediaType), "docx", approved)
	require.NoError(t, err)
	require.Equal(t, approved.Fingerprint(), result.Receipt().PolicyFingerprint)
	require.Equal(t, runner.output, runner.calls[3].Input)
	runner.output = flatODF(FlatTextKind, image+`<office:event-listeners/>`)
	_, err = Convert(t.Context(), testSource(t, original, docxMediaType), "docx", approved)
	require.ErrorIs(t, err, ErrSourceRejected)
	require.NotErrorIs(t, err, ErrOfficeExternalReference)
	require.Len(t, runner.calls, 5)
}

func TestConvertRejectsSourceIdentityAndExtensionBeforeRunner(t *testing.T) {
	runner := &recordingRunner{identity: testRunnerIdentity, output: flatODF(FlatTextKind, "<text:p/>")}
	policy := testPolicy(t, runner)
	original := zipDocument(t, "docx")
	bad := testSource(t, original, docxMediaType)
	bad.SHA256 = strings.Repeat("0", sha256.Size*2)
	_, err := Convert(t.Context(), bad, "docx", policy)
	require.ErrorIs(t, err, ErrSourceRejected)
	assert.Empty(t, runner.calls)
	_, err = Convert(t.Context(), testSource(t, original, docxMediaType), "DOCX", policy)
	require.ErrorIs(t, err, ErrSourceRejected)
	assert.Empty(t, runner.calls)
}

func TestConvertDistinguishesSourceAndOutputLimits(t *testing.T) {
	for _, limit := range []string{"source", "work", "output"} {
		t.Run(limit, func(t *testing.T) {
			limits := DefaultLimits()
			want := ErrSourceTooLarge
			switch limit {
			case "source":
				limits.MaxSourceBytes = 1
			case "work":
				limits.MaxWorkBytes = 1
			case "output":
				limits.MaxWorkBytes = 1024
				want = ErrOutputTooLarge
			}
			runner := &recordingRunner{identity: testRunnerIdentity, output: flatODF(FlatTextKind, strings.Repeat("x", 2048))}
			policy := testPolicyWithLimits(t, runner, limits)
			_, err := Convert(t.Context(), testSource(t, zipDocument(t, "docx"), docxMediaType), "docx", policy)
			require.ErrorIs(t, err, want)
			if errors.Is(want, ErrSourceTooLarge) {
				require.NotErrorIs(t, err, ErrOutputTooLarge)
			} else {
				require.NotErrorIs(t, err, ErrSourceTooLarge)
			}
		})
	}
}

func TestConvertRejectsStageAttestationMismatch(t *testing.T) {
	runner := &recordingRunner{identity: testRunnerIdentity, output: flatODF(FlatTextKind, "<text:p/>")}
	runner.err = nil
	policy := testPolicy(t, runner)
	original := zipDocument(t, "docx")
	result, err := Convert(t.Context(), testSource(t, original, docxMediaType), "docx", policy)
	require.NoError(t, err)
	require.NotNil(t, result)

	badRunner := &mismatchedRunner{recordingRunner{identity: testRunnerIdentity, output: flatODF(FlatTextKind, "<text:p/>")}}
	badPolicy := testPolicy(t, badRunner)
	_, err = Convert(t.Context(), testSource(t, original, docxMediaType), "docx", badPolicy)
	require.ErrorContains(t, err, "attestation")
}

func TestConvertCloseFailureDiscardsResult(t *testing.T) {
	runner := &recordingRunner{identity: testRunnerIdentity, output: flatODF(FlatTextKind, "<text:p/>")}
	policy := testPolicy(t, runner)
	original := zipDocument(t, "docx")
	closeErr := errors.New("synthetic close failure")
	content := &closeErrorReader{Reader: bytes.NewReader(original), err: closeErr}
	digestValue := digest(original)
	source, err := ocr.NewSource(content, docxMediaType, int64(len(original)), digestValue)
	require.NoError(t, err)
	result, err := Convert(t.Context(), source, "docx", policy)
	assert.Nil(t, result)
	require.ErrorContains(t, err, "close render PDF source")
	require.ErrorIs(t, err, closeErr)
}

func TestConvertPreservesStageFailureCause(t *testing.T) {
	for _, stage := range []string{"normalize", "pdf"} {
		t.Run(stage, func(t *testing.T) {
			cause := errors.New("synthetic runner failure")
			runner := &recordingRunner{identity: testRunnerIdentity,
				output: flatODF(FlatTextKind, "<text:p/>"), err: cause, failStage: stage}
			policy := testPolicy(t, runner)
			result, err := Convert(t.Context(), testSource(t, zipDocument(t, "docx"), docxMediaType), "docx", policy)
			assert.Nil(t, result)
			require.ErrorIs(t, err, cause)
		})
	}
}

func TestStageErrorPreservesDeadline(t *testing.T) {
	ctx, cancel := context.WithDeadline(t.Context(), time.Time{})
	defer cancel()
	require.ErrorIs(t, stageError(ctx, "normalize", context.DeadlineExceeded), context.DeadlineExceeded)
}

func testPolicy(t *testing.T, runner Runner) Policy {
	t.Helper()
	return testPolicyWithLimits(t, runner, DefaultLimits())
}

func testPolicyWithLimits(t *testing.T, runner Runner, limits Limits) Policy {
	t.Helper()
	executable, err := os.Executable()
	require.NoError(t, err)
	content, err := os.ReadFile(executable)
	require.NoError(t, err)
	runtimeFile := RuntimeFile{SourcePath: executable, GuestPath: "/usr/bin/test-runner", SHA256: digest(content), Executable: true}
	runtimeIdentity, err := runtimeIdentityForManifest([]RuntimeFile{runtimeFile}, nil)
	require.NoError(t, err)
	policy, err := NewPolicy(Renderer{
		Executable: executable, ExecutableSHA256: digest(content),
		Runtime: []RuntimeFile{runtimeFile}, RuntimeIdentity: runtimeIdentity, Runner: runner,
	}, limits)
	require.NoError(t, err)
	return policy
}

//nolint:unparam // the helper keeps the source contract explicit for future profiles.
func testSource(t *testing.T, content []byte, mediaType string) ocr.Source {
	t.Helper()
	source, err := ocr.NewSource(io.NopCloser(bytes.NewReader(content)), mediaType,
		int64(len(content)), digest(content))
	require.NoError(t, err)
	return source
}

func stageResult(request Request, output []byte) StageResult {
	return StageResult{
		Output: bytes.Clone(output),
		Attestation: Attestation{
			RunnerIdentity: testRunnerIdentity, PolicyFingerprint: request.PolicyFingerprint,
			ExecutableSHA256: request.ExecutableSHA256, InputSHA256: request.InputSHA256,
			OutputSHA256: digest(output), NetworkDisabled: true,
			ProcessTreeContained: true, DigestVerifiedLaunch: true, FilesystemIsolated: true,
			FilesystemMode: "private-root-v1", PrivateRootInstalled: true,
			RuntimeIdentity: request.RuntimeIdentity, UnixIPCAllowed: true,
		},
	}
}

//nolint:unparam // the helper retains the format argument for fixture readability.
func zipDocument(t *testing.T, format string) []byte {
	t.Helper()
	var buffer bytes.Buffer
	archive := zip.NewWriter(&buffer)
	_ = format
	require.NoError(t, writeZip(archive, "[Content_Types].xml", `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Override PartName="/word/document.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.document.main+xml"/></Types>`))
	require.NoError(t, writeZip(archive, "word/document.xml", `<document/>`))
	require.NoError(t, archive.Close())
	return buffer.Bytes()
}

func writeZip(archive *zip.Writer, name, content string) error {
	file, err := archive.Create(name)
	if err != nil {
		return fmt.Errorf("create zip entry: %w", err)
	}
	_, err = io.WriteString(file, content)
	return err
}

func flatODF(kind, body string) []byte {
	mimeType := flatKindMIMETypes[kind]
	return []byte(`<?xml version="1.0" encoding="UTF-8"?><office:document xmlns:office="urn:oasis:names:tc:opendocument:xmlns:office:1.0" office:mimetype="` + mimeType + `"><office:body>` + body + `</office:body></office:document>`)
}

func testPDFBytes() []byte {
	return testPDFBytesPages(1)
}

func testPDFBytesPages(pages int) []byte {
	pdf := fpdf.New("P", "pt", "A4", "")
	for range pages {
		pdf.AddPage()
		pdf.SetFont("Arial", "", 12)
		pdf.Cell(40, 10, "synthetic")
	}
	var output bytes.Buffer
	if err := pdf.Output(&output); err != nil {
		return nil
	}
	return output.Bytes()
}

type closeErrorReader struct {
	io.Reader

	err error
}

func (reader *closeErrorReader) Close() error { return reader.err }

type mismatchedRunner struct {
	recordingRunner
}

func (runner *mismatchedRunner) Run(_ context.Context, request Request) (StageResult, error) {
	runner.calls = append(runner.calls, request)
	output := runner.output
	if request.Stage == "pdf" {
		output = testPDFBytes()
	}
	result := stageResult(request, output)
	result.Attestation.OutputSHA256 = strings.Repeat("0", sha256.Size*2)
	return result, nil
}

// cancelAfterPDFRunner returns a valid PDF, then cancels the caller as the
// converter starts verifying it.
type cancelAfterPDFRunner struct {
	recordingRunner

	cancel context.CancelFunc
}

func (runner *cancelAfterPDFRunner) Run(ctx context.Context, request Request) (StageResult, error) {
	result, err := runner.recordingRunner.Run(ctx, request)
	if request.Stage == "pdf" {
		runner.cancel()
	}
	return result, err
}

func TestConvertReportsCancellationDuringPDFVerification(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	normalized := flatODF(FlatTextKind, "<text:p xmlns:text=\"urn:oasis:names:tc:opendocument:xmlns:text:1.0\">Hello</text:p>")
	runner := &cancelAfterPDFRunner{identity: testRunnerIdentity, output: normalized, cancel: cancel}
	source := testSource(t, zipDocument(t, "docx"), docxMediaType)

	_, err := Convert(ctx, source, "docx", testPolicy(t, runner))

	require.ErrorIs(t, err, context.Canceled)
	assert.NotContains(t, err.Error(), "not a valid PDF")
}
