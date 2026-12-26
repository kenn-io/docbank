package processing

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/document/openaicompat"
	"go.kenn.io/docbank/internal/store"
)

// docbank#2497: one rejected key stops setup before it sends another file.
func TestLocalTextSetupStopsAtRejectedKey(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		renderer := newWorkerProvider(t)
		renderer.textForSource = true
		fixture, original := newLocalTextBackfillFixture(t, renderer)
		for i := range 2 {
			written := mustWriteBlob(t, fixture.blobs, bytes.NewReader(append(mediatest.PDF(), []byte("\n% doc "+strconv.Itoa(i))...)))
			mustFile(t, fixture.catalog, fixture.catalog.RootID(), "f"+strconv.Itoa(i)+".pdf", written.Hash, written.Size,
				"application/pdf", processingBlobPhysical(t, written))
		}
		renderer.renderErr = workerProviderError(t, document.RenditionErrorAuthentication)
		saved := "previous"
		setup := newLocalTextMoveSetup(t, original.Service, &saved)
		move, err := setup.Plan(t.Context(), "local")
		require.NoError(t, err)
		_, err = setup.Apply(t.Context(), "local", move.Fingerprint)
		require.ErrorIs(t, err, ErrConversionKeyRejected)
		require.Equal(t, 1, renderer.calls)
		require.Equal(t, "previous", saved)
	})
}

func TestLocalTextMoveWithPendingProviderFailure(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var failing atomic.Bool
		var attempts atomic.Int64
		provider := &localTextEmbeddingProvider{descriptor: embeddingWorkerDescriptor(t), embed: func(context.Context) error {
			if failing.Load() {
				attempts.Add(1)
				return errors.New("synthetic pending-document provider outage")
			}
			return nil
		}}
		renderer := newWorkerProvider(t)
		renderer.textForSource = true
		fixture, original := newLocalTextBackfillFixture(t, renderer, provider)
		source := original.Service
		indexed := storeFile(t, fixture.catalog, fixture.blobs, "indexed.pdf", mediatest.PDF(), "application/pdf")
		selector := Selector{Profile: "pdf", NodeID: indexed.ID, ContentVersionID: indexed.CurrentVersionID}
		plan := mustPlan(t, source, selector)
		mustStart(t, source, StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true})
		request := SearchRequest{Profile: "pdf", Query: "synthetic", Mode: "semantic", Limit: 10, AllLive: &store.SearchOptions{}}
		before := mustSearch(t, source, request)
		require.Len(t, before.Results, 1)
		saved := "previous-profile"
		setup := newLocalTextMoveSetup(t, source, &saved)
		move, err := setup.Plan(t.Context(), "local")
		require.NoError(t, err)
		require.Contains(t, move.VectorEffect, "processes 2 documents before setup returns")
		pending := mustWriteBlob(t, fixture.blobs, bytes.NewReader(append(mediatest.PDF(), []byte("\n% pending document")...)))
		mustFile(t, fixture.catalog, fixture.catalog.RootID(), "pending.pdf", pending.Hash, pending.Size, "application/pdf", processingBlobPhysical(t, pending))
		failing.Store(true)
		_, err = setup.Apply(t.Context(), "local", move.Fingerprint)
		require.ErrorIs(t, err, ErrConsentSaved)
		require.ErrorContains(t, err, string(store.EmbeddingFailureProviderUnavailable))
		require.Equal(t, "previous-profile", saved)
		require.Positive(t, attempts.Load())
		failing.Store(false)
		after := mustSearch(t, source, request)
		require.Len(t, after.Results, 1)
		require.Equal(t, before.Results[0].Document, after.Results[0].Document)
	})
}

func TestLocalTextServerProbesMovedBinding(t *testing.T) {
	t.Parallel()
	descriptor := embeddingWorkerDescriptor(t)
	descriptor.ID, descriptor.Model, descriptor.Fingerprint = openaicompat.ProviderID, "model", ""
	descriptor = mustEmbeddingDescriptor(t, descriptor)
	retainedDescriptor := descriptor
	retainedDescriptor.ModelRevision, retainedDescriptor.Fingerprint = "retained", ""
	retainedDescriptor = mustEmbeddingDescriptor(t, retainedDescriptor)
	var movedCalls, retainedCalls atomic.Int64
	moved := localTextEmbeddingProvider{descriptor: descriptor, embed: func(context.Context) error {
		movedCalls.Add(1)
		return errors.New("synthetic target unavailable")
	}}
	retained := localTextEmbeddingProvider{descriptor: retainedDescriptor, embed: func(context.Context) error {
		retainedCalls.Add(1)
		return nil
	}}
	fixture, original := newLocalTextBackfillFixture(t, newWorkerProvider(t), moved)
	version := mustVersion(t, fixture.catalog, fixture.versionID)
	node := mustNode(t, fixture.catalog, version.NodeID)
	mustTrash(t, fixture.catalog, node.ID, node.Revision)
	target := LocalTextTarget{Server: "auto", EmbeddingServer: "http://server.example/v1", EmbeddingModel: "model", EmbeddingDimensions: 2}
	saved := false
	var consent []store.ProviderOperationAuthorizationRequest
	setup := &LocalTextSetup{Service: original.Service, Selected: "pdf"}
	setup.CandidateTarget = func(_ LocalTextTarget, name string) (*Service, []LocalTextRetained, error) {
		profile := original.Service.profiles[name]
		portable := profile.portable
		portable.Embeddings = append(portable.Embeddings[:0:0], portable.Embeddings...)
		portable.Embeddings[0].AuthorizationFingerprint = store.LengthPrefixedSHA256(target.EmbeddingServer, target.EmbeddingModel, strconv.Itoa(target.EmbeddingDimensions))
		media := portable.Embeddings[0]
		media.Name, media.InputKind = "aaa-media", document.EmbeddingInputOriginalFile
		media.Descriptor.Fingerprint = retainedDescriptor.Fingerprint
		media.AuthorizationFingerprint = workerHash("retained-auth")
		media.Chunk, media.MaxInputTokens = nil, 0
		portable.Embeddings = append(portable.Embeddings, media)
		service, err := NewService(t.Context(), ServiceConfig{Catalog: fixture.catalog, Blobs: fixture.blobs, Gate: newWorkerTestGate(), SpoolDirectory: t.TempDir(), Profiles: map[string]ProfileConfig{name: {Profile: portable, RenditionProvider: profile.provider, EmbeddingProviders: map[string]document.EmbeddingProvider{"chunk": moved, "aaa-media": retained}, Tokenizers: profile.tokenizers}}})
		if err == nil {
			consent = service.profileConsentRequests(service.profiles[name])
		}
		return service, nil, err
	}
	setup.SaveTarget = func([]string, LocalTextTarget) error { saved = true; return nil }
	plan, err := setup.PlanTarget(t.Context(), target)
	require.NoError(t, err)
	require.Contains(t, plan.VectorEffect, "0 documents")
	_, err = setup.ApplyTarget(t.Context(), target, plan.Fingerprint)
	require.ErrorIs(t, err, ErrEmbeddingRuntimeUnavailable)
	require.EqualValues(t, 1, movedCalls.Load())
	require.Zero(t, retainedCalls.Load())
	require.False(t, saved)
	for _, request := range consent {
		_, err = fixture.catalog.AuthorizeProviderOperation(t.Context(), request)
		require.ErrorIs(t, err, store.ErrProcessingConsentRequired)
	}
}

func TestLocalTextServerRejectsRebuildFailure(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		failure   error
		rendition bool
		probe     bool
		expected  string
	}{
		{"rendition", nil, true, false, ""},
		{"malformed", document.ErrEmbeddingInvalidResult, false, false, string(store.EmbeddingFailureInvalidResponse)},
		{"rejected", errors.New("synthetic document rejection"), false, false, string(store.EmbeddingFailureInputRejected)},
		{"probe", errors.New("synthetic probe failure"), false, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				renderer := newWorkerProvider(t)
				if tc.rendition {
					renderer.renderErr = workerProviderError(t, document.RenditionErrorAuthentication)
				}
				descriptor := embeddingWorkerDescriptor(t)
				descriptor.ID, descriptor.Model, descriptor.Fingerprint = openaicompat.ProviderID, "model", ""
				descriptor = mustEmbeddingDescriptor(t, descriptor)
				var calls atomic.Int64
				provider := localTextEmbeddingProvider{descriptor: descriptor, embed: func(context.Context) error {
					if calls.Add(1) > 1 || tc.probe {
						return tc.failure
					}
					return nil
				}}
				fixture, original := newLocalTextBackfillFixture(t, renderer, provider)
				written := mustWriteBlob(t, fixture.blobs, bytes.NewReader(mediatest.PDF()))
				version := mustVersion(t, fixture.catalog, fixture.versionID)
				node := mustNode(t, fixture.catalog, version.NodeID)
				mustReplace(t, fixture.catalog, node.ID, node.Revision, written.Hash, written.Size, "application/pdf", processingBlobPhysical(t, written))
				source := original.Service
				saved := false
				setup := &LocalTextSetup{Service: source, Selected: "pdf"}
				var consent []store.ProviderOperationAuthorizationRequest
				setup.CandidateTarget = func(target LocalTextTarget, name string) (*Service, []LocalTextRetained, error) {
					profile := source.profiles["pdf"]
					portable := profile.portable
					portable.Embeddings = append(portable.Embeddings[:0:0], portable.Embeddings...)
					portable.Embeddings[0].AuthorizationFingerprint = store.LengthPrefixedSHA256(target.EmbeddingServer, target.EmbeddingModel, strconv.Itoa(target.EmbeddingDimensions))
					service, err := NewService(t.Context(), ServiceConfig{Catalog: fixture.catalog, Blobs: fixture.blobs, Gate: newWorkerTestGate(), SpoolDirectory: t.TempDir(), Profiles: map[string]ProfileConfig{name: {Profile: portable, RenditionProvider: profile.provider, EmbeddingProviders: profile.embedders, Tokenizers: profile.tokenizers, EmbeddingClassifiers: map[string]func(error) (EmbeddingProviderFailure, time.Duration){"chunk": func(error) (EmbeddingProviderFailure, time.Duration) { return EmbeddingProviderPermanent, 0 }}}}})
					if err == nil {
						consent = service.profileConsentRequests(service.profiles[name])
					}
					return service, nil, err
				}
				setup.SaveTarget = func([]string, LocalTextTarget) error { saved = true; return nil }
				target := LocalTextTarget{Server: "auto", EmbeddingServer: "http://server.example/v1", EmbeddingModel: "model", EmbeddingDimensions: 2}
				plan, err := setup.PlanTarget(t.Context(), target)
				require.NoError(t, err)
				if tc.probe {
					for _, request := range consent {
						_, err = fixture.catalog.AuthorizeProviderOperation(t.Context(), request)
						require.ErrorIs(t, err, store.ErrProcessingConsentRequired)
					}
				}
				_, err = setup.ApplyTarget(t.Context(), target, plan.Fingerprint)
				if tc.probe {
					require.ErrorIs(t, err, ErrEmbeddingRuntimeUnavailable)
					require.NotErrorIs(t, err, ErrConsentSaved)
					for _, request := range consent {
						_, consentErr := fixture.catalog.AuthorizeProviderOperation(t.Context(), request)
						require.ErrorIs(t, consentErr, store.ErrProcessingConsentRequired)
					}
				} else if tc.rendition {
					require.ErrorIs(t, err, ErrRenditionFailed)
					require.ErrorIs(t, err, ErrConversionKeyRejected)
				} else {
					require.ErrorContains(t, err, tc.expected)
					require.Greater(t, calls.Load(), int64(1))
				}
				if !tc.probe {
					require.ErrorIs(t, err, ErrConsentSaved)
				}
				require.False(t, saved)
				if tc.rendition {
					// With the key corrected, the same setup converts the file.
					renderer.renderErr = nil
					plan, err = setup.PlanTarget(t.Context(), target)
					require.NoError(t, err)
					applied, err := setup.ApplyTarget(t.Context(), target, plan.Fingerprint)
					require.NoError(t, err)
					require.Empty(t, applied.Skipped)
					require.True(t, saved)
				}
			})
		})
	}
}

func TestLocalTextSetupListsOfficeFilesOverCharacterLimit(t *testing.T) {
	t.Parallel()
	const docx = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	const odt = "application/vnd.oasis.opendocument.text"
	run := func(t *testing.T, formats ...string) []LocalTextSkipped {
		t.Helper()
		renderer := newWorkerProvider(t)
		descriptor := renderer.descriptor
		descriptor.Fingerprint = ""
		for _, mime := range formats {
			descriptor.SupportedFormats = append(descriptor.SupportedFormats, document.RenditionFormatCapability{
				MediaFamily: "word", MediaType: mime, InputKind: document.RenditionInputOriginalFile,
			})
		}
		renderer.descriptor = mustRenditionDescriptor(t, descriptor)
		fixture, original := newLocalTextBackfillFixture(t, renderer)
		limit := original.Service.profiles["pdf"].portable.EvidenceLexical.MaxDocumentChars
		text := strings.Repeat("a", limit+1)
		add := func(name, mime string, entries ...[2]string) {
			t.Helper()
			var source bytes.Buffer
			writer := zip.NewWriter(&source)
			for _, entry := range entries {
				file, err := writer.CreateHeader(&zip.FileHeader{Name: entry[0], Method: zip.Store})
				require.NoError(t, err)
				_, err = file.Write([]byte(entry[1]))
				require.NoError(t, err)
			}
			require.NoError(t, writer.Close())
			storeFile(t, fixture.catalog, fixture.blobs, name, source.Bytes(), mime)
		}
		add("report.docx", docx,
			[2]string{"[Content_Types].xml", `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Override PartName="/word/document.xml" ContentType="` + docx + `.main+xml"/></Types>`},
			[2]string{"word/document.xml", `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p><w:r><w:t>` + text + `</w:t></w:r></w:p></w:body></w:document>`})
		add("notes.odt", odt,
			[2]string{"mimetype", odt},
			[2]string{"META-INF/manifest.xml", `<manifest:manifest xmlns:manifest="urn:oasis:names:tc:opendocument:xmlns:manifest:1.0"/>`},
			[2]string{"content.xml", `<office:document-content xmlns:office="urn:oasis:names:tc:opendocument:xmlns:office:1.0" xmlns:text="urn:oasis:names:tc:opendocument:xmlns:text:1.0"><office:body><office:text><text:p>` + text + `</text:p></office:text></office:body></office:document-content>`})

		saved := "previous"
		setup := newLocalTextMoveSetup(t, original.Service, &saved)
		plan, err := setup.Plan(t.Context(), "local")
		require.NoError(t, err)
		applied, err := setup.Apply(t.Context(), "local", plan.Fingerprint)
		require.NoError(t, err)
		require.Equal(t, "pdf", saved)
		require.Zero(t, renderer.calls)
		return applied.Skipped
	}
	t.Run("supported", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			require.Equal(t, []LocalTextSkipped{
				{Path: "/notes.odt", Code: "document_chars_exceeded"},
				{Path: "/report.docx", Code: "document_chars_exceeded"},
			}, run(t, docx, odt))
		})
	})
	t.Run("PDF only", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			require.Empty(t, run(t))
		})
	})
}

// A file the provider refuses is listed, and setup still finishes.
func TestLocalTextSetupListsRefusedFile(t *testing.T) {
	t.Parallel()
	for _, server := range []bool{false, true} {
		t.Run("server="+strconv.FormatBool(server), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				renderer := newWorkerProvider(t)
				renderer.renderErr = workerProviderError(t, document.RenditionErrorUnsupportedInput)
				descriptor := embeddingWorkerDescriptor(t)
				descriptor.ID, descriptor.Model, descriptor.Fingerprint = openaicompat.ProviderID, "model", ""
				descriptor = mustEmbeddingDescriptor(t, descriptor)
				fixture, original := newLocalTextBackfillFixture(t, renderer,
					localTextEmbeddingProvider{descriptor: descriptor})
				source := original.Service
				content := append(mediatest.PDF(), []byte("\n% refused")...)
				refused := storeFile(t, fixture.catalog, fixture.blobs, "refused.pdf", content, "application/pdf")
				copied := storeFile(t, fixture.catalog, fixture.blobs, "copy.pdf", content, "application/pdf")
				saved := "previous-profile"
				setup := newLocalTextMoveSetup(t, source, &saved)
				var applied LocalTextPlan
				if server {
					setup.CandidateTarget = func(target LocalTextTarget, name string) (*Service, []LocalTextRetained, error) {
						profile := source.profiles[name]
						portable := profile.portable
						portable.Embeddings = append(portable.Embeddings[:0:0], portable.Embeddings...)
						portable.Embeddings[0].AuthorizationFingerprint = store.LengthPrefixedSHA256(target.EmbeddingServer, target.EmbeddingModel, strconv.Itoa(target.EmbeddingDimensions))
						service, err := NewService(t.Context(), ServiceConfig{Catalog: fixture.catalog, Blobs: fixture.blobs, Gate: newWorkerTestGate(), SpoolDirectory: t.TempDir(), Profiles: map[string]ProfileConfig{name: {Profile: portable, RenditionProvider: profile.provider, EmbeddingProviders: profile.embedders, Tokenizers: profile.tokenizers}}})
						return service, nil, err
					}
					setup.SaveTarget = func([]string, LocalTextTarget) error { saved = "server"; return nil }
					target := LocalTextTarget{Server: "auto", EmbeddingServer: "http://server.example/v1", EmbeddingModel: "model", EmbeddingDimensions: 2}
					plan, err := setup.PlanTarget(t.Context(), target)
					require.NoError(t, err)
					applied, err = setup.ApplyTarget(t.Context(), target, plan.Fingerprint)
					require.NoError(t, err)
				} else {
					plan, err := setup.Plan(t.Context(), "local")
					require.NoError(t, err)
					applied, err = setup.Apply(t.Context(), "local", plan.Fingerprint)
					require.NoError(t, err)
				}
				require.NotEqual(t, "previous-profile", saved)
				require.Contains(t, applied.Skipped,
					LocalTextSkipped{Path: "/" + refused.Name, Code: "unsupported_input"})
				require.Contains(t, applied.Skipped,
					LocalTextSkipped{Path: "/" + copied.Name, Code: "unsupported_input"})
			})
		})
	}
}

// Copies with one name share a conversion, so a later success for one copy
// converts them all and leaves nothing to report.
func TestLocalTextSetupOmitsConvertedCopy(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		renderer := newWorkerProvider(t)
		renderer.textForSource = true
		renderer.renderErr = workerProviderError(t, document.RenditionErrorUnsupportedInput)
		fixture, original := newLocalTextBackfillFixture(t, &failsFirstProvider{renderer})
		content := append(mediatest.PDF(), []byte("\n% twice")...)
		storeFile(t, fixture.catalog, fixture.blobs, "report.pdf", content, "application/pdf")
		folder, err := fixture.catalog.Mkdir(t.Context(), fixture.catalog.RootID(), "copies")
		require.NoError(t, err)
		written := mustWriteBlob(t, fixture.blobs, bytes.NewReader(content))
		mustFile(t, fixture.catalog, folder.ID, "report.pdf", written.Hash, written.Size,
			"application/pdf", processingBlobPhysical(t, written))
		saved := "previous-profile"
		setup := newLocalTextMoveSetup(t, original.Service, &saved)
		plan, err := setup.Plan(t.Context(), "local")
		require.NoError(t, err)
		applied, err := setup.Apply(t.Context(), "local", plan.Fingerprint)
		require.NoError(t, err)
		require.Empty(t, applied.Skipped)
	})
}

type failsFirstProvider struct{ *workerProvider }

func (provider *failsFirstProvider) Render(
	ctx context.Context, upload document.AuthorizedUpload, authorization document.RenditionAuthorization,
) (document.RenditionResult, error) {
	result, err := provider.workerProvider.Render(ctx, upload, authorization)
	provider.renderErr = nil
	return result, err
}

// A conversion whose result is unknown waits for an operator. Setup lists the
// file and finishes, on the first run and every later one. A changed copy is a
// new conversion.
func TestLocalTextSetupListsUnresolvedFile(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		renderer := newWorkerProvider(t)
		renderer.renderErr = workerProviderError(t, document.RenditionErrorAmbiguousSubmission)
		fixture, original := newLocalTextBackfillFixture(t, renderer)
		file := storeFile(t, fixture.catalog, fixture.blobs, "unresolved.pdf",
			append(mediatest.PDF(), []byte("\n% unresolved")...), "application/pdf")
		saved := "previous-profile"
		setup := newLocalTextMoveSetup(t, original.Service, &saved)
		for run := range 2 {
			plan, err := setup.Plan(t.Context(), "local")
			require.NoError(t, err)
			applied, err := setup.Apply(t.Context(), "local", plan.Fingerprint)
			require.NoError(t, err, run)
			require.Contains(t, applied.Skipped,
				LocalTextSkipped{Path: "/" + file.Name, Code: "operator_required"}, run)
		}
		renderer.renderErr, renderer.textForSource = nil, true
		storeFile(t, fixture.catalog, fixture.blobs, "exported-again.pdf",
			append(mediatest.PDF(), []byte("\n% exported again")...), "application/pdf")
		plan, err := setup.Plan(t.Context(), "local")
		require.NoError(t, err)
		applied, err := setup.Apply(t.Context(), "local", plan.Fingerprint)
		require.NoError(t, err)
		require.Equal(t, []LocalTextSkipped{{Path: "/" + file.Name, Code: "operator_required"}}, applied.Skipped)
	})
}

func TestWriteLocalTextResultNamesUnconvertedFiles(t *testing.T) {
	t.Parallel()
	var output bytes.Buffer
	require.NoError(t, WriteLocalTextResult(&output, "Switched to the embedding server.",
		[]LocalTextSkipped{{Path: "/docs/field.markdown", Code: "unsupported_input"},
			{Path: "/docs/scan.pdf", Code: "operator_required"},
			{Path: "/docs/call.mp3", Code: "provider_task_failed"},
			{Path: "/docs/long.pdf", Code: "document_chars_exceeded"}}))
	require.Equal(t, "Switched to the embedding server.\nNot converted: /docs/field.markdown (unsupported input)\n"+
		"Not converted: /docs/scan.pdf (Docbank couldn't finish converting this file and won't send it again; check the daemon log, then add a re-exported copy to convert it)\n"+
		"Not converted: /docs/call.mp3 (the worker couldn't process this file; check the worker's backend key and make sure Docling is running; if you change the key, restart the worker with the same job storage directory; then run setup again)\n"+
		"Not converted: /docs/long.pdf (the text is longer than this profile's character limit; raise max_document_chars (audio and video must also fit max_transcript_chars), then run docbank daemon restart; if it prints fingerprints, copy them into the rendition profile it names and repeat until it starts; then run `docbank processing build` on this file with that profile, `--plan-fingerprint` from `docbank processing plan`, and `--consent`)\n", output.String())
}

func TestStartReportsDocumentCharacterLimit(t *testing.T) {
	t.Parallel()
	renderer := newWorkerProvider(t)
	renderer.text = strings.Repeat("x", 100_001)
	fixture, setup := newLocalTextBackfillFixture(t, renderer)
	node := storeFile(t, fixture.catalog, fixture.blobs, "large.pdf", mediatest.PDF(), "application/pdf")
	selector := Selector{Profile: "pdf", NodeID: node.ID, ContentVersionID: node.CurrentVersionID}
	_, err := setup.Service.Start(t.Context(), StartRequest{Selector: selector, PlanFingerprint: mustPlan(t, setup.Service, selector).Fingerprint, Consent: true})
	var failed *store.RenditionJobFailedError
	require.ErrorAs(t, err, &failed)
	require.Equal(t, 100_001, failed.Characters)
	require.Equal(t, 100_000, failed.CharacterLimit)
}

// docbank#2497: a file that failed under a wrong key converts once the key is
// fixed and someone builds it again.
func TestFailedConversionRunsAgainOnRequest(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		renderer := newWorkerProvider(t)
		renderer.renderErr = workerProviderError(t, document.RenditionErrorAuthentication)
		fixture, original := newLocalTextBackfillFixture(t, renderer,
			&localTextEmbeddingProvider{descriptor: embeddingWorkerDescriptor(t)})
		source := original.Service
		var logged bytes.Buffer
		source.logger = slog.New(slog.NewTextHandler(&logged, nil))
		node := storeFile(t, fixture.catalog, fixture.blobs, "wrongkey.pdf", mediatest.PDF(), "application/pdf")
		selector := Selector{Profile: "pdf", NodeID: node.ID, ContentVersionID: node.CurrentVersionID}
		request := StartRequest{Selector: selector, PlanFingerprint: mustPlan(t, source, selector).Fingerprint, Consent: true}
		_, err := source.Start(t.Context(), request)
		require.ErrorIs(t, err, ErrRenditionFailed)
		require.ErrorContains(t, err, string(store.RenditionFailureProviderAuthentication))
		require.Equal(t, 1, renderer.calls)
		require.Contains(t, logged.String(), "document conversion failed")
		renderer.renderErr = nil

		background := request
		background.runOptions = processingRunOptions{noTaskWait: true}
		_, err = source.Start(t.Context(), background)
		require.ErrorIs(t, err, ErrRenditionFailed)
		require.Equal(t, 1, renderer.calls, "a background lane must not send a failed file again")

		mustStart(t, source, request)
		require.Equal(t, 2, renderer.calls)
	})
}
