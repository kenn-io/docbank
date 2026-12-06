package docbank_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	docbank "go.kenn.io/docbank/docbank"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/document/mediatranscript"
	"go.kenn.io/docbank/document/plaintext"
	"go.kenn.io/docbank/document/suppliedtranscript"
	"go.kenn.io/docbank/internal/store"
	docsqlite "go.kenn.io/docbank/sqlite"
)

func TestVaultFormatCoverage(t *testing.T) {
	t.Parallel()
	vault, err := docbank.New(t.Context(), docbank.Config{Root: t.TempDir()})
	require.NoError(t, err)

	coverage, err := vault.FormatCoverage(t.Context())
	require.NoError(t, err)
	require.NoError(t, document.ValidateFormatCoverageV1(coverage))
	require.Len(t, coverage.Formats, len(document.FormatMetadataCatalog()))

	lookup, err := vault.LookupFormat(t.Context(), "wpd")
	require.NoError(t, err)
	assert.Equal(t, document.FormatLookupPending, lookup.Match)

	xlsx, err := vault.LookupFormat(t.Context(), "xlsx")
	require.NoError(t, err)
	require.NotNil(t, xlsx.Format)
	assert.Equal(t, document.CapabilityQualified,
		xlsx.Format.Capabilities[document.CapabilityMetadata].State)

	original := coverage.Formats[0].Capabilities[document.CapabilityDetect]
	coverage.Formats[0].Capabilities[document.CapabilityDetect] = document.CapabilityStateV1{
		State: document.CapabilityUnsupported,
	}
	again, err := vault.FormatCoverage(t.Context())
	require.NoError(t, err)
	assert.Equal(t, original, again.Formats[0].Capabilities[document.CapabilityDetect])

	require.NoError(t, vault.Close())
	_, err = vault.FormatCoverage(t.Context())
	require.ErrorIs(t, err, docbank.ErrClosed)
	_, err = vault.LookupFormat(t.Context(), "wpd")
	require.ErrorIs(t, err, docbank.ErrClosed)
}

func TestVaultFormatCoverageCapturesConstructedProviders(t *testing.T) {
	t.Parallel()
	provider, err := plaintext.New(plaintext.Profile{MaxDocumentBytes: 1 << 20})
	require.NoError(t, err)
	descriptor := provider.Descriptor()
	vault, err := docbank.New(t.Context(), docbank.Config{
		Root: t.TempDir(),
		Processing: docbank.ProcessingOptions{Profiles: map[string]docbank.ProcessingProfileConfig{
			"local": {
				Profile: embeddedProcessingProfile(t, descriptor), RenditionProvider: provider,
			},
		}},
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, vault.Close()) })

	coverage, err := vault.FormatCoverage(t.Context())
	require.NoError(t, err)
	assert.Contains(t, coverage.GeneratedBy.BoundProviders, descriptor.Fingerprint)
}

func TestRootPackageRecoversInterruptedProcessingSpool(t *testing.T) {
	t.Parallel()
	for _, custom := range []bool{false, true} {
		name := "default"
		if custom {
			name = "custom"
		}
		t.Run(name, func(t *testing.T) {
			config := docbank.Config{Root: t.TempDir()}
			spool := filepath.Join(config.Root, "blobs", "tmp")
			if custom {
				spool = t.TempDir()
				config.Processing.SpoolDirectory = spool
			}
			vault, err := docbank.New(t.Context(), config)
			require.NoError(t, err)
			require.NoError(t, vault.Close())

			stale := filepath.Join(spool, ".docbank-upload-synthetic")
			require.NoError(t, os.Mkdir(stale, 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(stale, "source"), []byte("partial upload"), 0o600))
			native := filepath.Join(spool, "native-pdf-abandoned")
			require.NoError(t, os.Mkdir(native, 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(native, "source.pdf"), []byte("partial PDF"), 0o600))
			loose := filepath.Join(config.Root, "blobs", "tmp", "partial-blob")
			require.NoError(t, os.WriteFile(loose, []byte("partial blob"), 0o600))
			unrelated := filepath.Join(spool, "keep", "source")
			if custom {
				require.NoError(t, os.Mkdir(filepath.Dir(unrelated), 0o700))
				require.NoError(t, os.WriteFile(unrelated, []byte("keep"), 0o600))
			}

			vault, err = docbank.New(t.Context(), config)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, vault.Close()) })
			_, err = os.Stat(stale)
			require.ErrorIs(t, err, os.ErrNotExist)
			_, err = os.Stat(native)
			require.ErrorIs(t, err, os.ErrNotExist)
			_, err = os.Stat(loose)
			require.ErrorIs(t, err, os.ErrNotExist)
			if custom {
				content, err := os.ReadFile(unrelated)
				require.NoError(t, err)
				require.Equal(t, "keep", string(content))
			}
		})
	}
}

func TestRootPackageOwnsProcessingSpoolUntilClose(t *testing.T) {
	t.Parallel()
	for _, custom := range []bool{false, true} {
		name := "default"
		if custom {
			name = "custom"
		}
		t.Run(name, func(t *testing.T) {
			config := docbank.Config{Root: t.TempDir()}
			spool := filepath.Join(config.Root, "blobs", "tmp")
			if custom {
				spool = t.TempDir()
				config.Processing.SpoolDirectory = spool
			}
			first, err := docbank.New(t.Context(), config)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, first.Close()) })
			active := filepath.Join(spool, ".docbank-upload-active")
			require.NoError(t, os.Mkdir(active, 0o700))
			source := filepath.Join(active, "source")
			require.NoError(t, os.WriteFile(source, []byte("active upload"), 0o600))
			native := filepath.Join(spool, "native-pdf-active")
			require.NoError(t, os.Mkdir(native, 0o700))
			nativeSource := filepath.Join(native, "source.pdf")
			require.NoError(t, os.WriteFile(nativeSource, []byte("active PDF"), 0o600))

			otherConfig := docbank.Config{Root: t.TempDir(),
				Processing: docbank.ProcessingOptions{SpoolDirectory: spool}}
			other, err := docbank.New(t.Context(), otherConfig)
			if other != nil {
				t.Cleanup(func() { require.NoError(t, other.Close()) })
			}
			require.ErrorIs(t, err, docbank.ErrProcessingSpoolLocked)
			content, err := os.ReadFile(source)
			require.NoError(t, err)
			require.Equal(t, "active upload", string(content))
			content, err = os.ReadFile(nativeSource)
			require.NoError(t, err)
			require.Equal(t, "active PDF", string(content))

			require.NoError(t, first.Close())
			other, err = docbank.New(t.Context(), otherConfig)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, other.Close()) })
			_, err = os.Stat(active)
			require.ErrorIs(t, err, os.ErrNotExist)
			_, err = os.Stat(native)
			require.ErrorIs(t, err, os.ErrNotExist)
		})
	}
}

func TestRootPackageReleasesProcessingSpoolAfterOpenFailure(t *testing.T) {
	t.Parallel()
	config := docbank.Config{Root: t.TempDir(), Processing: docbank.ProcessingOptions{
		SpoolDirectory: t.TempDir(), Profiles: map[string]docbank.ProcessingProfileConfig{"invalid": {}},
	}}
	_, err := docbank.New(t.Context(), config)
	require.Error(t, err)
	config.Processing.Profiles = nil
	vault, err := docbank.New(t.Context(), config)
	require.NoError(t, err)
	require.NoError(t, vault.Close())
}

func TestEmbeddedProcessingReportsIneligibleSource(t *testing.T) {
	t.Parallel()
	provider, err := plaintext.New(plaintext.Profile{MaxDocumentBytes: 1 << 20})
	require.NoError(t, err)
	vault, err := docbank.New(t.Context(), docbank.Config{Root: t.TempDir(),
		Processing: docbank.ProcessingOptions{Profiles: map[string]docbank.ProcessingProfileConfig{
			"private": {Profile: embeddedProcessingProfile(t, provider.Descriptor()), RenditionProvider: provider},
		}}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, vault.Close()) })
	for _, test := range []struct {
		path, mediaType, body, reason string
	}{
		{"/report.docx", "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
			"synthetic document", "unbounded_media_family"},
		{"/oversized.txt", "text/plain", strings.Repeat("a", 1<<20+1), "source_bytes_exceeded"},
		{"/empty.txt", "text/plain", "", "empty_source"},
	} {
		t.Run(test.reason, func(t *testing.T) {
			receipt, err := vault.Put(t.Context(), test.path, strings.NewReader(test.body),
				docbank.PutOptions{MediaType: test.mediaType})
			require.NoError(t, err)
			selector := docbank.ProcessingSelector{NodeID: receipt.Node.ID,
				ContentVersionID: receipt.Version.ID, Profile: "private"}
			plan, err := vault.PlanProcessing(t.Context(), docbank.ProcessingPlanRequest{Selector: selector})
			require.NoError(t, err)
			require.Equal(t, test.reason, plan.RenditionIneligibleReason)
			_, err = vault.StartProcessing(t.Context(), docbank.StartProcessingRequest{
				PlanRequest:     docbank.ProcessingPlanRequest{Selector: selector},
				PlanFingerprint: plan.Fingerprint, Consent: true,
			})
			require.ErrorIs(t, err, docbank.ErrRenditionSourceIneligible)
		})
	}
}

func TestEmbeddedProcessingPlanRunReadAndSearch(t *testing.T) {
	t.Parallel()
	provider, err := plaintext.New(plaintext.Profile{MaxDocumentBytes: 1 << 20})
	require.NoError(t, err)
	profile := embeddedProcessingProfile(t, provider.Descriptor())
	vault, err := docbank.New(t.Context(), docbank.Config{Root: t.TempDir(),
		Processing: docbank.ProcessingOptions{Profiles: map[string]docbank.ProcessingProfileConfig{
			"private": {Profile: profile, RenditionProvider: provider},
		}}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, vault.Close()) })
	_, err = vault.Put(t.Context(), "/needle-outside-fence.txt", strings.NewReader("outside"),
		docbank.PutOptions{MediaType: "text/plain"})
	require.NoError(t, err)
	receipt, err := vault.Put(t.Context(), "/private.txt",
		strings.NewReader("# Private note\n\nA source-fenced needle.\n"),
		docbank.PutOptions{MediaType: "text/plain"})
	require.NoError(t, err)
	selector := docbank.ProcessingSelector{NodeID: receipt.Node.ID,
		ContentVersionID: receipt.Version.ID, Profile: "private"}
	plan, err := vault.PlanProcessing(t.Context(), docbank.ProcessingPlanRequest{Selector: selector})
	require.NoError(t, err)
	require.NotEmpty(t, plan.Fingerprint)
	require.Equal(t, "local_process", plan.Flow[0].TrustBoundary)
	encodedPlan, err := json.Marshal(plan)
	require.NoError(t, err)
	var planWire map[string]any
	require.NoError(t, json.Unmarshal(encodedPlan, &planWire))
	flow, ok := planWire["flow"].([]any)
	require.True(t, ok)
	hop, ok := flow[0].(map[string]any)
	require.True(t, ok)
	runtime, ok := hop["runtime_disclosure"].(map[string]any)
	require.True(t, ok, "embedded plans must expose the same runtime disclosure as HTTP plans")
	require.Equal(t, "in-process", runtime["endpoint"])
	require.Contains(t, plan.RetainedClasses, "sanitized_markdown")
	require.True(t, plan.ConsentRequired)

	job, err := vault.StartProcessing(t.Context(), docbank.StartProcessingRequest{
		PlanRequest:     docbank.ProcessingPlanRequest{Selector: selector},
		PlanFingerprint: plan.Fingerprint, Consent: true,
	})
	require.NoError(t, err)
	status, err := vault.ProcessingStatus(t.Context(), docbank.ProcessingStatusRequest{JobID: job.ID})
	require.NoError(t, err)
	require.Equalf(t, "completed", status.State, "status: %+v", status)
	repeated, err := vault.StartProcessing(t.Context(), docbank.StartProcessingRequest{
		PlanRequest:     docbank.ProcessingPlanRequest{Selector: selector},
		PlanFingerprint: plan.Fingerprint, Consent: true,
	})
	require.NoError(t, err)
	require.Equal(t, job.RenditionJobID, repeated.RenditionJobID)

	rendition, err := vault.Rendition(t.Context(), docbank.RenditionRequest{Selector: selector})
	require.NoError(t, err)
	body, err := io.ReadAll(rendition.Reader)
	require.NoError(t, err)
	require.NoError(t, rendition.Reader.Close())
	require.True(t, bytes.HasPrefix(body, []byte("---\ndocbank:\n  contract: \"docbank-sanitized-markdown/v1\"\n")))
	require.Contains(t, string(body), "    format: \"txt\"")
	require.Contains(t, string(body), "needle")

	fence := docbank.DocumentSourceFence{VaultUID: vault.ID(), ContentVersionIDs: []string{receipt.Version.ID}}
	report, err := vault.SearchDocuments(t.Context(), docbank.DocumentSearchRequest{
		Query: "needle", Mode: docbank.DocumentSearchLexical, Profile: "private", Fence: fence,
	})
	require.NoError(t, err)
	require.Len(t, report.Results, 1)
	require.Equal(t, receipt.Version.ID, report.Results[0].ContentVersionID)
	require.NotContains(t, report.Results[0].Excerpt, "docbank-sanitized-markdown")

	metadataOnly, err := vault.SearchDocuments(t.Context(), docbank.DocumentSearchRequest{
		Query: "sanitized-markdown", Mode: docbank.DocumentSearchLexical, Profile: "private", Fence: fence,
	})
	require.NoError(t, err)
	require.Empty(t, metadataOnly.Results)
}

func TestEmbeddedProcessingRejectsForeignFenceAndClosedVault(t *testing.T) {
	t.Parallel()
	provider, err := plaintext.New(plaintext.Profile{MaxDocumentBytes: 1 << 20})
	require.NoError(t, err)
	vault, err := docbank.New(t.Context(), docbank.Config{Root: t.TempDir(),
		Processing: docbank.ProcessingOptions{Profiles: map[string]docbank.ProcessingProfileConfig{
			"private": {Profile: embeddedProcessingProfile(t, provider.Descriptor()), RenditionProvider: provider},
		}}})
	require.NoError(t, err)
	_, err = vault.SearchDocuments(t.Context(), docbank.DocumentSearchRequest{Query: "value",
		Mode: docbank.DocumentSearchLexical, Profile: "private", Fence: docbank.DocumentSourceFence{
			VaultUID:          "00000000-0000-4000-8000-000000000000",
			ContentVersionIDs: []string{"00000000-0000-4000-8000-000000000001"},
		}})
	require.ErrorIs(t, err, docbank.ErrForeignVault)
	require.NoError(t, vault.Close())
	_, err = vault.PlanProcessing(t.Context(), docbank.ProcessingPlanRequest{})
	require.ErrorIs(t, err, docbank.ErrClosed)
}

func TestEmbeddedProcessingWaitsForSharedRenditionAndHonorsCancellation(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		plaintextProvider, err := plaintext.New(plaintext.Profile{MaxDocumentBytes: 1 << 20})
		require.NoError(t, err)
		provider := &waitingRenditionProvider{RenditionProvider: plaintextProvider,
			started: make(chan struct{}), release: make(chan struct{})}
		release := sync.OnceFunc(func() { close(provider.release) })
		vault, err := docbank.New(t.Context(), docbank.Config{Root: t.TempDir(),
			Processing: docbank.ProcessingOptions{Profiles: map[string]docbank.ProcessingProfileConfig{
				"shared": {Profile: embeddedProcessingProfile(t, provider.Descriptor()), RenditionProvider: provider},
			}}})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, vault.Close()) })
		requests := make([]docbank.StartProcessingRequest, 2)
		for index := range requests {
			receipt, err := vault.Put(t.Context(), fmt.Sprintf("/shared-%d.txt", index),
				strings.NewReader("shared rendition source"), docbank.PutOptions{MediaType: "text/plain"})
			require.NoError(t, err)
			request := docbank.ProcessingPlanRequest{Selector: docbank.ProcessingSelector{
				NodeID: receipt.Node.ID, ContentVersionID: receipt.Version.ID, Profile: "shared"}}
			plan, err := vault.PlanProcessing(t.Context(), request)
			require.NoError(t, err)
			requests[index] = docbank.StartProcessingRequest{PlanRequest: request, PlanFingerprint: plan.Fingerprint, Consent: true}
		}
		var first docbank.ProcessingJob
		var firstErr error
		done := make(chan struct{})
		go func() {
			defer close(done)
			first, firstErr = vault.StartProcessing(t.Context(), requests[0])
		}()
		t.Cleanup(func() { release(); <-done })
		select {
		case <-provider.started:
		case <-done:
			t.Fatalf("first processing request returned before rendering: %v", firstErr)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		_, err = vault.StartProcessing(ctx, requests[1])
		require.ErrorIs(t, err, context.DeadlineExceeded, "joining a live rendition must wait without failing its lease")
		release()
		<-done
		require.NoError(t, firstErr)
		joined, err := vault.StartProcessing(t.Context(), requests[1])
		require.NoError(t, err)
		require.Equal(t, first.RenditionJobID, joined.RenditionJobID)
		require.Equal(t, int32(1), provider.calls.Load(), "both versions must share one provider execution")
		status, err := vault.ProcessingStatus(t.Context(), docbank.ProcessingStatusRequest{JobID: joined.ID})
		require.NoError(t, err)
		require.Equal(t, "completed", status.State)
	})
}

func TestEmbeddedProcessingRenewalDuringRenditionKeepsEmbeddingStatus(t *testing.T) {
	t.Parallel()
	plain, err := plaintext.New(plaintext.Profile{MaxDocumentBytes: 1 << 20})
	require.NoError(t, err)
	renderer := &waitingRenditionProvider{RenditionProvider: plain,
		started: make(chan struct{}), release: make(chan struct{})}
	release := sync.OnceFunc(func() { close(renderer.release) })
	embedder := newSyntheticEmbeddingProvider(t)
	profile := embeddedProcessingProfile(t, renderer.Descriptor())
	profile.Embeddings = []document.EmbeddingBindingV1{syntheticChunkEmbeddingBinding(embedder.descriptor)}
	vault, err := docbank.New(t.Context(), docbank.Config{Root: t.TempDir(),
		Processing: docbank.ProcessingOptions{Profiles: map[string]docbank.ProcessingProfileConfig{
			"renewal": {Profile: profile, RenditionProvider: renderer,
				EmbeddingProviders: map[string]document.EmbeddingProvider{"chunks": embedder},
				Tokenizers:         map[string]document.Tokenizer{"chunks": syntheticRuneTokenizer{}}},
		}}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, vault.Close()) })
	receipt, err := vault.Put(t.Context(), "/renewal.txt",
		strings.NewReader("renewal during rendition semantic needle"),
		docbank.PutOptions{MediaType: "text/plain"})
	require.NoError(t, err)
	planRequest := docbank.ProcessingPlanRequest{Selector: docbank.ProcessingSelector{
		NodeID: receipt.Node.ID, ContentVersionID: receipt.Version.ID, Profile: "renewal",
	}}
	plan, err := vault.PlanProcessing(t.Context(), planRequest)
	require.NoError(t, err)
	_, err = vault.GrantProcessingPlanConsent(t.Context(), docbank.ProcessingConsentGrantRequest{
		PlanRequest: planRequest, PlanFingerprint: plan.Fingerprint,
	})
	require.NoError(t, err)

	var job docbank.ProcessingJob
	var startErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		job, startErr = vault.StartProcessing(t.Context(), docbank.StartProcessingRequest{
			PlanRequest: planRequest, PlanFingerprint: plan.Fingerprint,
		})
	}()
	t.Cleanup(func() { release(); <-done })
	select {
	case <-renderer.started:
	case <-done:
		t.Fatalf("processing returned before held rendition: %v", startErr)
	}
	_, err = vault.GrantProcessingPlanConsent(t.Context(), docbank.ProcessingConsentGrantRequest{
		PlanRequest: planRequest, PlanFingerprint: plan.Fingerprint,
	})
	require.NoError(t, err)
	release()
	<-done
	require.NoError(t, startErr)
	require.Len(t, job.EmbeddingJobIDs, 1)
	status, err := vault.ProcessingStatus(t.Context(),
		docbank.ProcessingStatusRequest{JobID: job.ID})
	require.NoError(t, err)
	require.Equal(t, "completed", status.State, "%+v", status)
	require.Equal(t, job.EmbeddingJobIDs, status.EmbeddingJobIDs)
	require.Equal(t, 1, status.CompletedBindings, "%+v", status)
}

func TestEmbeddedProcessingRequiresOwnRenditionPublication(t *testing.T) {
	t.Parallel()
	for _, chunks := range []bool{false, true} {
		for _, trash := range []bool{false, true} {
			t.Run(fmt.Sprintf("chunks=%t/trash=%t", chunks, trash), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					base, err := plaintext.New(plaintext.Profile{MaxDocumentBytes: 1 << 20})
					require.NoError(t, err)
					provider := &waitingRenditionProvider{RenditionProvider: base, started: make(chan struct{}), release: make(chan struct{})}
					release := sync.OnceFunc(func() { close(provider.release) })
					embedding := newSyntheticEmbeddingProvider(t)
					config := docbank.ProcessingProfileConfig{Profile: embeddedProcessingProfile(t, provider.Descriptor()), RenditionProvider: provider}
					if chunks {
						config.Profile.Embeddings = []document.EmbeddingBindingV1{syntheticChunkEmbeddingBinding(embedding.descriptor)}
						config.EmbeddingProviders = map[string]document.EmbeddingProvider{"chunks": embedding}
						config.Tokenizers = map[string]document.Tokenizer{"chunks": syntheticRuneTokenizer{}}
					}
					root := t.TempDir()
					vault, err := docbank.New(t.Context(), docbank.Config{Root: root, Processing: docbank.ProcessingOptions{Profiles: map[string]docbank.ProcessingProfileConfig{"test": config}}})
					require.NoError(t, err)
					t.Cleanup(func() { require.NoError(t, vault.Close()) })
					requests := make([]docbank.StartProcessingRequest, 2)
					for i := range requests {
						receipt, err := vault.Put(t.Context(), fmt.Sprintf("/source-%d.txt", i), strings.NewReader("synthetic shared source"), docbank.PutOptions{MediaType: "text/plain"})
						require.NoError(t, err)
						request := docbank.ProcessingPlanRequest{Selector: docbank.ProcessingSelector{NodeID: receipt.Node.ID, ContentVersionID: receipt.Version.ID, Profile: "test"}}
						plan, err := vault.PlanProcessing(t.Context(), request)
						require.NoError(t, err)
						requests[i] = docbank.StartProcessingRequest{PlanRequest: request, PlanFingerprint: plan.Fingerprint, Consent: true}
					}
					db, err := store.DefaultSQLiteDriver().Open(filepath.Join(root, "docbank.db"), docsqlite.OpenOptions{Access: docsqlite.ReadWriteExisting, TransactionMode: docsqlite.Deferred})
					require.NoError(t, err)
					t.Cleanup(func() { require.NoError(t, db.Close()) })
					ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
					jobs := make([]docbank.ProcessingJob, 2)
					errs := make([]error, 2)
					dones := []chan struct{}{make(chan struct{}), make(chan struct{})}
					go func() {
						defer close(dones[0])
						jobs[0], errs[0] = vault.StartProcessing(ctx, requests[0])
					}()
					t.Cleanup(func() { release(); cancel(); <-dones[0] })
					select {
					case <-provider.started:
					case <-dones[0]:
						t.Fatalf("first returned: %v", errs[0])
					}
					go func() {
						defer close(dones[1])
						jobs[1], errs[1] = vault.StartProcessing(ctx, requests[1])
					}()
					t.Cleanup(func() { release(); cancel(); <-dones[1] })
					require.Eventually(t, func() bool {
						var n int
						return db.QueryRowContext(ctx, "SELECT COUNT(*) FROM rendition_job_waiters WHERE state='waiting'").Scan(&n) == nil && n == 2
					}, 10*time.Second, 10*time.Millisecond)
					if trash {
						_, err = vault.TrashPath(ctx, "/source-1.txt", docbank.RevisionOptions{})
						require.NoError(t, err)
					}
					release()
					<-dones[0]
					<-dones[1]
					require.NoError(t, errs[0])
					var shared, waiterID, waiterState, code string
					require.NoError(t, db.QueryRowContext(ctx, "SELECT j.state,w.waiter_id,w.state,COALESCE(w.failure_code,'') FROM rendition_job_waiters w JOIN rendition_jobs j ON w.job_id=j.job_id WHERE w.content_version_id=?", requests[1].PlanRequest.Selector.ContentVersionID).Scan(&shared, &waiterID, &waiterState, &code))
					status, err := vault.ProcessingStatus(ctx, docbank.ProcessingStatusRequest{JobID: waiterID})
					require.NoError(t, err)
					var embeddingJobs int
					require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM embedding_jobs WHERE content_version_id=?", requests[1].PlanRequest.Selector.ContentVersionID).Scan(&embeddingJobs))
					require.Equal(t, "completed", shared)
					require.Equal(t, int32(1), provider.calls.Load(), "both requests share one provider execution")
					if trash {
						require.Equal(t, "rejected", waiterState)
						require.Equal(t, "stale_authority", code)
						require.ErrorIs(t, errs[1], docbank.ErrProcessingPlanChanged)
						require.Empty(t, jobs[1].ID)
						require.Zero(t, embeddingJobs, "rejected requests must not enqueue embeddings")
					} else {
						require.NoError(t, errs[1])
						require.Equal(t, "published", waiterState)
						require.Equal(t, "completed", status.State)
						// Repeated starts also exercise the already-completed path.
						repeated, err := vault.StartProcessing(ctx, requests[1])
						require.NoError(t, err)
						require.NotEqual(t, jobs[1].ID, repeated.ID, "fresh consent has its own waiter")
						require.Equal(t, jobs[1].RenditionJobID, repeated.RenditionJobID)
						require.Equal(t, jobs[1].AttachmentID, repeated.AttachmentID)
						require.NotEmpty(t, repeated.AttachmentID)
						require.Equal(t, jobs[1].ProfileFingerprint, repeated.ProfileFingerprint)
						require.Equal(t, jobs[1].ContentVersionID, repeated.ContentVersionID)
						if chunks {
							require.Len(t, repeated.EmbeddingJobIDs, 1)
							require.NotEqual(t, jobs[1].EmbeddingJobIDs, repeated.EmbeddingJobIDs,
								"fresh consent has its own embedding authority")
						} else {
							require.Empty(t, repeated.EmbeddingJobIDs)
						}
						repeatedStatus, err := vault.ProcessingStatus(ctx,
							docbank.ProcessingStatusRequest{JobID: repeated.ID})
						require.NoError(t, err)
						require.Equal(t, "completed", repeatedStatus.State)
						require.Equal(t, int32(1), provider.calls.Load())
					}
				})
			})
		}
	}
}

type waitingRenditionProvider struct {
	document.RenditionProvider

	started, release chan struct{}
	calls            atomic.Int32
	filenames        []string
}

func TestEmbeddedProcessingWaitsForRenditionOutcome(t *testing.T) {
	t.Parallel()
	for _, chunks := range []bool{false, true} {
		for _, test := range []struct {
			name string
			code document.RenditionErrorCode
			want error
		}{
			{"retry", document.RenditionErrorRateLimited, nil},
			{"failed", document.RenditionErrorUnsupportedInput, docbank.ErrRenditionFailed},
			{"operator required", document.RenditionErrorAmbiguousSubmission, docbank.ErrRenditionOperatorRequired},
		} {
			t.Run(fmt.Sprintf("%s/chunks=%t", test.name, chunks), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					plain, err := plaintext.New(plaintext.Profile{MaxDocumentBytes: 1 << 20})
					require.NoError(t, err)
					delay := time.Duration(0)
					if test.want == nil {
						delay = 20 * time.Millisecond
					}
					failure, err := document.NewRenditionProviderError(test.code, delay, nil)
					require.NoError(t, err)
					provider := &outcomeRenditionProvider{RenditionProvider: plain, failure: failure}
					embedding := newSyntheticEmbeddingProvider(t)
					config := docbank.ProcessingProfileConfig{Profile: embeddedProcessingProfile(t, provider.Descriptor()), RenditionProvider: provider}
					if chunks {
						config.Profile.Embeddings = []document.EmbeddingBindingV1{syntheticChunkEmbeddingBinding(embedding.descriptor)}
						config.EmbeddingProviders = map[string]document.EmbeddingProvider{"chunks": embedding}
						config.Tokenizers = map[string]document.Tokenizer{"chunks": syntheticRuneTokenizer{}}
					}
					vault, err := docbank.New(t.Context(), docbank.Config{Root: t.TempDir(), Processing: docbank.ProcessingOptions{
						Profiles: map[string]docbank.ProcessingProfileConfig{"test": config}}})
					require.NoError(t, err)
					t.Cleanup(func() { require.NoError(t, vault.Close()) })
					receipt, err := vault.Put(t.Context(), "/source.txt", strings.NewReader("synthetic chunk semantic needle"), docbank.PutOptions{MediaType: "text/plain"})
					require.NoError(t, err)
					request := docbank.ProcessingPlanRequest{Selector: docbank.ProcessingSelector{NodeID: receipt.Node.ID, ContentVersionID: receipt.Version.ID, Profile: "test"}}
					plan, err := vault.PlanProcessing(t.Context(), request)
					require.NoError(t, err)
					start := docbank.StartProcessingRequest{PlanRequest: request, PlanFingerprint: plan.Fingerprint, Consent: true}
					job, err := vault.StartProcessing(t.Context(), start)
					if test.want != nil {
						require.ErrorIs(t, err, test.want)
						require.Zero(t, embedding.calls.Load())
						_, err = vault.StartProcessing(t.Context(), start)
						require.ErrorIs(t, err, test.want)
						require.Equal(t, int32(1), provider.calls.Load(), "terminal work must not be retried")
						return
					}
					require.NoError(t, err)
					status, err := vault.ProcessingStatus(t.Context(), docbank.ProcessingStatusRequest{JobID: job.ID})
					require.NoError(t, err)
					require.Equal(t, "completed", status.State)
					require.Equal(t, int32(2), provider.calls.Load())
					if chunks {
						require.Len(t, job.EmbeddingJobIDs, 1)
						require.Equal(t, 1, status.CompletedBindings)
						require.Equal(t, int32(1), embedding.calls.Load())
					}
				})
			})
		}
	}
}

func TestEmbeddedProcessingCancelsRenditionBackoff(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		plain, err := plaintext.New(plaintext.Profile{MaxDocumentBytes: 1 << 20})
		require.NoError(t, err)
		failure, err := document.NewRenditionProviderError(document.RenditionErrorRateLimited, 10*time.Minute, nil)
		require.NoError(t, err)
		provider := &outcomeRenditionProvider{RenditionProvider: plain, failure: failure}
		embedding := newSyntheticEmbeddingProvider(t)
		profile := embeddedProcessingProfile(t, provider.Descriptor())
		profile.Embeddings = []document.EmbeddingBindingV1{syntheticChunkEmbeddingBinding(embedding.descriptor)}
		root := t.TempDir()
		vault, err := docbank.New(t.Context(), docbank.Config{Root: root, Processing: docbank.ProcessingOptions{
			Profiles: map[string]docbank.ProcessingProfileConfig{"test": {Profile: profile, RenditionProvider: provider,
				EmbeddingProviders: map[string]document.EmbeddingProvider{"chunks": embedding},
				Tokenizers:         map[string]document.Tokenizer{"chunks": syntheticRuneTokenizer{}}}}}})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, vault.Close()) })
		receipt, err := vault.Put(t.Context(), "/source.txt", strings.NewReader("synthetic chunk semantic needle"), docbank.PutOptions{MediaType: "text/plain"})
		require.NoError(t, err)
		request := docbank.ProcessingPlanRequest{Selector: docbank.ProcessingSelector{NodeID: receipt.Node.ID, ContentVersionID: receipt.Version.ID, Profile: "test"}}
		plan, err := vault.PlanProcessing(t.Context(), request)
		require.NoError(t, err)
		// Observe the committed retry state before canceling, without timing the provider.
		db, err := store.DefaultSQLiteDriver().Open(filepath.Join(root, "docbank.db"), docsqlite.OpenOptions{
			Access: docsqlite.ReadWriteExisting, TransactionMode: docsqlite.Deferred})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, db.Close()) })
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		var runErr error
		go func() {
			defer close(done)
			_, runErr = vault.StartProcessing(ctx, docbank.StartProcessingRequest{PlanRequest: request, PlanFingerprint: plan.Fingerprint, Consent: true})
		}()
		t.Cleanup(func() { cancel(); <-done })
		require.Eventually(t, func() bool {
			var state string
			return db.QueryRowContext(t.Context(), "SELECT state FROM rendition_jobs").Scan(&state) == nil && state == "retry_wait"
		}, 10*time.Second, 10*time.Millisecond)
		cancel()
		<-done
		require.ErrorIs(t, runErr, context.Canceled)
		require.Equal(t, int32(1), provider.calls.Load(), "cancellation must not bypass the retry delay")
		require.Zero(t, embedding.calls.Load())
	})
}

type outcomeRenditionProvider struct {
	document.RenditionProvider

	failure error
	calls   atomic.Int32
}

func (provider *outcomeRenditionProvider) Render(ctx context.Context, upload document.AuthorizedUpload,
	authorization document.RenditionAuthorization,
) (document.RenditionResult, error) {
	if provider.calls.Add(1) == 1 {
		return document.RenditionResult{}, provider.failure
	}
	return provider.RenditionProvider.Render(ctx, upload, authorization)
}

func (provider *waitingRenditionProvider) Render(ctx context.Context, upload document.AuthorizedUpload,
	authorization document.RenditionAuthorization,
) (document.RenditionResult, error) {
	provider.filenames = append(provider.filenames, upload.Metadata().Filename)
	if provider.calls.Add(1) == 1 {
		close(provider.started)
	}
	select {
	case <-ctx.Done():
		return document.RenditionResult{}, ctx.Err()
	case <-provider.release:
		return provider.RenditionProvider.Render(ctx, upload, authorization)
	}
}

func TestEmbeddedProcessingRunsDirectEmbeddingsAndSemanticSearch(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		renditionProvider, err := plaintext.New(plaintext.Profile{MaxDocumentBytes: 1 << 20})
		require.NoError(t, err)
		embeddingProvider := newSyntheticEmbeddingProvider(t)
		profile := embeddedProcessingProfile(t, renditionProvider.Descriptor())
		profile.Embeddings = []document.EmbeddingBindingV1{syntheticEmbeddingBinding(embeddingProvider.descriptor)}
		root := t.TempDir()
		vault, err := docbank.New(t.Context(), docbank.Config{Root: root,
			Processing: docbank.ProcessingOptions{Profiles: map[string]docbank.ProcessingProfileConfig{
				"private": {Profile: profile, RenditionProvider: renditionProvider,
					EmbeddingProviders: map[string]document.EmbeddingProvider{"direct": embeddingProvider}},
			}}})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, vault.Close()) })
		receipt, err := vault.Put(t.Context(), "/private.txt", strings.NewReader("semantic needle"),
			docbank.PutOptions{MediaType: "text/plain"})
		require.NoError(t, err)
		selector := docbank.ProcessingSelector{NodeID: receipt.Node.ID,
			ContentVersionID: receipt.Version.ID, Profile: "private"}
		plan, err := vault.PlanProcessing(t.Context(), docbank.ProcessingPlanRequest{Selector: selector})
		require.NoError(t, err)
		job, err := vault.StartProcessing(t.Context(), docbank.StartProcessingRequest{
			PlanRequest: docbank.ProcessingPlanRequest{Selector: selector}, PlanFingerprint: plan.Fingerprint, Consent: true})
		require.NoError(t, err)
		require.Len(t, job.EmbeddingJobIDs, 1)
		require.Equal(t, []string{""}, embeddingProvider.filenames)
		aggregate, err := vault.ProcessingStatus(t.Context(), docbank.ProcessingStatusRequest{JobID: job.ID})
		require.NoError(t, err)
		require.Equal(t, "completed", aggregate.State)
		require.Equal(t, 1, aggregate.CompletedBindings)
		require.Equal(t, job.EmbeddingJobIDs, aggregate.EmbeddingJobIDs)
		embeddingStatus, err := vault.ProcessingStatus(t.Context(),
			docbank.ProcessingStatusRequest{JobID: job.EmbeddingJobIDs[0]})
		require.NoError(t, err)
		require.Equal(t, "completed", embeddingStatus.State)

		fence := docbank.DocumentSourceFence{VaultUID: vault.ID(), ContentVersionIDs: []string{receipt.Version.ID}}
		coverage, err := vault.DocumentCoverage(t.Context(), docbank.CoverageRequest{Profile: "private", Fence: fence})
		require.NoError(t, err)
		require.Len(t, coverage.Embeddings, 1)
		require.Equal(t, "complete", coverage.Embeddings[0].State)
		require.Zero(t, coverage.Embeddings[0].Rebuilding)
		require.Zero(t, coverage.Embeddings[0].PreviousGenerationServing)
		report, err := vault.SearchDocuments(t.Context(), docbank.DocumentSearchRequest{
			Query: "needle", Mode: docbank.DocumentSearchSemantic, Profile: "private", BindingID: "direct", Fence: fence})
		require.NoError(t, err)
		require.Equal(t, docbank.DocumentSearchSemantic, report.ActualMode)
		require.Len(t, report.Results, 1)
		require.Equal(t, receipt.Version.ID, report.Results[0].ContentVersionID)
		db, err := store.DefaultSQLiteDriver().Open(filepath.Join(root, "docbank.db"), docsqlite.OpenOptions{Access: docsqlite.ReadWriteExisting, TransactionMode: docsqlite.Deferred})
		require.NoError(t, err)
		defer func() { require.NoError(t, db.Close()) }()
		_, err = db.ExecContext(t.Context(), `DELETE FROM vector_index_heads`)
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			var count int
			return db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM vector_index_heads`).Scan(&count) == nil && count == 1
		}, 10*time.Second, 25*time.Millisecond)
		report, err = vault.SearchDocuments(t.Context(), docbank.DocumentSearchRequest{
			Query: "needle", Mode: docbank.DocumentSearchSemantic, Profile: "private", BindingID: "direct", Fence: fence})
		require.NoError(t, err)
		require.Len(t, report.Results, 1)
	})
}

func TestEmbeddedProcessingReturnsStatusWhenOptionalEmbeddingFails(t *testing.T) {
	t.Parallel()
	provider := newSyntheticEmbeddingProvider(t)
	provider.failure = errors.New("synthetic provider failure")
	profile := embeddedProcessingProfile(t, plaintextDescriptorForProfile(t))
	profile.Rendition = nil
	profile.RetentionDisclosure.RetainSanitizedMarkdown = false
	binding := syntheticEmbeddingBinding(provider.descriptor)
	binding.Activation = document.EmbeddingOptional
	profile.Embeddings = []document.EmbeddingBindingV1{binding}
	root := t.TempDir()
	vault, err := docbank.New(t.Context(), docbank.Config{Root: root,
		Processing: docbank.ProcessingOptions{Profiles: map[string]docbank.ProcessingProfileConfig{
			"optional": {Profile: profile, EmbeddingProviders: map[string]document.EmbeddingProvider{"direct": provider},
				EmbeddingClassifiers: map[string]docbank.EmbeddingErrorClassifier{
					"direct": func(error) (docbank.EmbeddingFailureClass, time.Duration) {
						return docbank.EmbeddingFailurePermanent, 0
					},
				}},
		}}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, vault.Close()) })
	receipt, err := vault.Put(t.Context(), "/document.txt", strings.NewReader("synthetic document"),
		docbank.PutOptions{MediaType: "text/plain"})
	require.NoError(t, err)
	request := docbank.ProcessingPlanRequest{Selector: docbank.ProcessingSelector{
		NodeID: receipt.Node.ID, ContentVersionID: receipt.Version.ID, Profile: "optional"}}
	plan, err := vault.PlanProcessing(t.Context(), request)
	require.NoError(t, err)
	job, err := vault.StartProcessing(t.Context(), docbank.StartProcessingRequest{
		PlanRequest: request, PlanFingerprint: plan.Fingerprint, Consent: true})
	require.NoError(t, err)
	status, err := vault.ProcessingStatus(t.Context(), docbank.ProcessingStatusRequest{JobID: job.ID})
	require.NoError(t, err)
	require.Equal(t, "partial", status.State)
	require.NotEmpty(t, status.FailureCode)
	require.NoError(t, vault.Close())
	vault, err = docbank.New(t.Context(), docbank.Config{Root: root})
	require.NoError(t, err)
	reopened, err := vault.ProcessingStatus(t.Context(), docbank.ProcessingStatusRequest{JobID: job.ID})
	require.NoError(t, err)
	require.Equal(t, status, reopened, "status must use the stored profile when providers are no longer configured")
}

func TestEmbeddedProcessingJoinsRunningEmbedding(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		provider := newSyntheticEmbeddingProvider(t)
		provider.started, provider.release = make(chan struct{}), make(chan struct{})
		release := sync.OnceFunc(func() { close(provider.release) })
		profile := embeddedProcessingProfile(t, plaintextDescriptorForProfile(t))
		profile.Rendition = nil
		profile.RetentionDisclosure.RetainSanitizedMarkdown = false
		profile.Embeddings = []document.EmbeddingBindingV1{syntheticEmbeddingBinding(provider.descriptor)}
		vault, err := docbank.New(t.Context(), docbank.Config{Root: t.TempDir(),
			Processing: docbank.ProcessingOptions{Profiles: map[string]docbank.ProcessingProfileConfig{
				"shared": {Profile: profile, EmbeddingProviders: map[string]document.EmbeddingProvider{"direct": provider}},
			}}})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, vault.Close()) })
		receipt, err := vault.Put(t.Context(), "/shared.txt", strings.NewReader("shared embedding needle"),
			docbank.PutOptions{MediaType: "text/plain"})
		require.NoError(t, err)
		planRequest := docbank.ProcessingPlanRequest{Selector: docbank.ProcessingSelector{
			NodeID: receipt.Node.ID, ContentVersionID: receipt.Version.ID, Profile: "shared"}}
		plan, err := vault.PlanProcessing(t.Context(), planRequest)
		require.NoError(t, err)
		_, err = vault.GrantProcessingPlanConsent(t.Context(), docbank.ProcessingConsentGrantRequest{
			PlanRequest: planRequest, PlanFingerprint: plan.Fingerprint,
		})
		require.NoError(t, err)
		request := docbank.StartProcessingRequest{PlanRequest: planRequest, PlanFingerprint: plan.Fingerprint}
		type result struct {
			job docbank.ProcessingJob
			err error
		}
		first, joined := make(chan result, 1), make(chan result, 1)
		var callers sync.WaitGroup
		callers.Go(func() { job, err := vault.StartProcessing(t.Context(), request); first <- result{job, err} })
		t.Cleanup(func() { release(); callers.Wait() })
		select {
		case <-provider.started:
		case result := <-first:
			t.Fatalf("processing returned before embedding: %v", result.err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		_, err = vault.StartProcessing(ctx, request)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		callers.Go(func() { job, err := vault.StartProcessing(t.Context(), request); joined <- result{job, err} })
		// Let the joining caller poll on fake time, then check it is still waiting.
		time.Sleep(time.Second)
		synctest.Wait()
		select {
		case result := <-joined:
			t.Fatalf("joining caller returned before shared embedding finished: %v", result.err)
		default:
		}
		release()
		owner, waiter := <-first, <-joined
		require.NoError(t, owner.err)
		require.NoError(t, waiter.err)
		require.Equal(t, owner.job.ID, waiter.job.ID)
		require.Equal(t, int32(1), provider.calls.Load())
		status, err := vault.ProcessingStatus(t.Context(), docbank.ProcessingStatusRequest{JobID: waiter.job.ID})
		require.NoError(t, err)
		require.Equal(t, "completed", status.State)
	})
}

func TestEmbeddedProcessingRejectsSourceChangesDuringEmbedding(t *testing.T) {
	t.Parallel()
	for _, chunks := range []bool{false, true} {
		for _, mutation := range []string{"unchanged", "replace", "trash"} {
			t.Run(fmt.Sprintf("chunks=%t/%s", chunks, mutation), func(t *testing.T) {
				provider := newSyntheticEmbeddingProvider(t)
				provider.started, provider.release = make(chan struct{}), make(chan struct{})
				release := sync.OnceFunc(func() { close(provider.release) })
				profile := embeddedProcessingProfile(t, plaintextDescriptorForProfile(t))
				profile.Rendition = nil
				profile.RetentionDisclosure.RetainSanitizedMarkdown = false
				binding := syntheticEmbeddingBinding(provider.descriptor)
				config := docbank.ProcessingProfileConfig{Profile: profile}
				if chunks {
					plain, err := plaintext.New(plaintext.Profile{MaxDocumentBytes: 1 << 20})
					require.NoError(t, err)
					config.Profile = embeddedProcessingProfile(t, plain.Descriptor())
					config.RenditionProvider = plain
					binding = syntheticChunkEmbeddingBinding(provider.descriptor)
					config.Tokenizers = map[string]document.Tokenizer{binding.Name: syntheticRuneTokenizer{}}
				}
				config.Profile.Embeddings = []document.EmbeddingBindingV1{binding}
				config.EmbeddingProviders = map[string]document.EmbeddingProvider{binding.Name: provider}
				root := t.TempDir()
				vault, err := docbank.New(t.Context(), docbank.Config{Root: root, Processing: docbank.ProcessingOptions{Profiles: map[string]docbank.ProcessingProfileConfig{"test": config}}})
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, vault.Close()) })
				receipt, err := vault.Put(t.Context(), "/source.txt", strings.NewReader("synthetic source needle"), docbank.PutOptions{MediaType: "text/plain"})
				require.NoError(t, err)
				request := docbank.ProcessingPlanRequest{Selector: docbank.ProcessingSelector{NodeID: receipt.Node.ID, ContentVersionID: receipt.Version.ID, Profile: "test"}}
				plan, err := vault.PlanProcessing(t.Context(), request)
				require.NoError(t, err)
				ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
				done := make(chan struct{})
				var job docbank.ProcessingJob
				var runErr error
				go func() {
					defer close(done)
					job, runErr = vault.StartProcessing(ctx, docbank.StartProcessingRequest{PlanRequest: request, PlanFingerprint: plan.Fingerprint, Consent: true})
				}()
				t.Cleanup(func() { release(); cancel(); <-done })
				select {
				case <-provider.started:
				case <-done:
					t.Fatalf("processing returned before embedding: %v", runErr)
				}
				switch mutation {
				case "replace":
					_, err = vault.Put(ctx, "/source.txt", strings.NewReader("synthetic replacement"), docbank.PutOptions{MediaType: "text/plain"})
				case "trash":
					_, err = vault.TrashPath(ctx, "/source.txt", docbank.RevisionOptions{})
				}
				require.NoError(t, err)
				release()
				<-done
				db, err := store.DefaultSQLiteDriver().Open(filepath.Join(root, "docbank.db"), docsqlite.OpenOptions{Access: docsqlite.ReadWriteExisting, TransactionMode: docsqlite.Deferred})
				require.NoError(t, err)
				defer func() { require.NoError(t, db.Close()) }()
				var state string
				require.NoError(t, db.QueryRowContext(ctx, "SELECT state FROM embedding_jobs WHERE content_version_id=?", receipt.Version.ID).Scan(&state))
				if mutation == "unchanged" {
					require.NoError(t, runErr)
					require.NotEmpty(t, job.ID)
					require.Equal(t, "completed", state)
				} else {
					require.Equal(t, "abandoned", state)
					require.ErrorIs(t, runErr, docbank.ErrProcessingPlanChanged)
					require.Empty(t, job.ID)
				}
			})
		}
	}
}

func TestEmbeddedProcessingUsesEachBindingClassifier(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		provider := newSyntheticEmbeddingProvider(t)
		provider.failure = errors.New("synthetic provider failure")
		profiles := make(map[string]docbank.ProcessingProfileConfig)
		classifications := []docbank.EmbeddingFailureClass{docbank.EmbeddingFailurePermanent, docbank.EmbeddingFailureTransient}
		for index, classification := range classifications {
			profile := embeddedProcessingProfile(t, plaintextDescriptorForProfile(t))
			profile.Rendition = nil
			profile.RetentionDisclosure.RetainSanitizedMarkdown = false
			profile.Retrieval.LexicalLimit = index + 1
			profile.Embeddings = []document.EmbeddingBindingV1{syntheticEmbeddingBinding(provider.descriptor)}
			profiles[fmt.Sprintf("profile-%d", index)] = docbank.ProcessingProfileConfig{Profile: profile,
				EmbeddingProviders: map[string]document.EmbeddingProvider{"direct": provider},
				EmbeddingClassifiers: map[string]docbank.EmbeddingErrorClassifier{
					"direct": func(error) (docbank.EmbeddingFailureClass, time.Duration) { return classification, 0 },
				}}
		}
		root := t.TempDir()
		vault, err := docbank.New(t.Context(), docbank.Config{Root: root, Processing: docbank.ProcessingOptions{Profiles: profiles}})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, vault.Close()) })
		db, err := store.DefaultSQLiteDriver().Open(filepath.Join(root, "docbank.db"),
			docsqlite.OpenOptions{Access: docsqlite.ReadWriteExisting, TransactionMode: docsqlite.Deferred})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, db.Close()) })
		receipt, err := vault.Put(t.Context(), "/classifiers.txt", strings.NewReader("classifier source"), docbank.PutOptions{MediaType: "text/plain"})
		require.NoError(t, err)
		for index, classification := range classifications {
			request := docbank.ProcessingPlanRequest{Selector: docbank.ProcessingSelector{NodeID: receipt.Node.ID,
				ContentVersionID: receipt.Version.ID, Profile: fmt.Sprintf("profile-%d", index)}}
			plan, err := vault.PlanProcessing(t.Context(), request)
			require.NoError(t, err)
			if classification == docbank.EmbeddingFailureTransient {
				ctx, cancel := context.WithCancel(t.Context())
				done := make(chan error, 1)
				go func() {
					_, startErr := vault.StartProcessing(ctx, docbank.StartProcessingRequest{
						PlanRequest: request, PlanFingerprint: plan.Fingerprint, Consent: true,
					})
					done <- startErr
				}()
				joined := false
				defer func() {
					cancel()
					if !joined {
						t.Logf("StartProcessing returned %v after the wait failed", <-done)
					}
				}()
				var jobID string
				require.Eventually(t, func() bool {
					err := db.QueryRowContext(t.Context(), `SELECT job_id FROM embedding_jobs
						WHERE content_version_id=? AND profile_fingerprint=?`,
						receipt.Version.ID, plan.ProfileFingerprint).Scan(&jobID)
					if err != nil {
						return false
					}
					status, err := vault.ProcessingStatus(t.Context(),
						docbank.ProcessingStatusRequest{JobID: jobID})
					return err == nil && status.State == "retry_wait" && status.FailureCode == "provider_unavailable"
				}, 10*time.Second, 10*time.Millisecond)
				cancel()
				startErr := <-done
				joined = true
				require.ErrorIs(t, startErr, context.Canceled)
				continue
			}
			job, err := vault.StartProcessing(t.Context(), docbank.StartProcessingRequest{PlanRequest: request, PlanFingerprint: plan.Fingerprint, Consent: true})
			require.NoError(t, err)
			status, err := vault.ProcessingStatus(t.Context(), docbank.ProcessingStatusRequest{JobID: job.ID})
			require.NoError(t, err)
			require.Equal(t, "input_rejected", status.FailureCode)
		}
	})
}

func TestEmbeddedProcessingIndexesConcurrentDocuments(t *testing.T) {
	t.Parallel()
	provider := newSyntheticEmbeddingProvider(t)
	profile := embeddedProcessingProfile(t, plaintextDescriptorForProfile(t))
	profile.Rendition = nil
	profile.RetentionDisclosure.RetainSanitizedMarkdown = false
	profile.Embeddings = []document.EmbeddingBindingV1{syntheticEmbeddingBinding(provider.descriptor)}
	vault, err := docbank.New(t.Context(), docbank.Config{Root: t.TempDir(),
		Processing: docbank.ProcessingOptions{Profiles: map[string]docbank.ProcessingProfileConfig{
			"concurrent": {Profile: profile, EmbeddingProviders: map[string]document.EmbeddingProvider{"direct": provider}},
		}}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, vault.Close()) })
	var versions []string
	var requests []docbank.StartProcessingRequest
	for index := range 4 {
		receipt, err := vault.Put(t.Context(), fmt.Sprintf("/concurrent-%d.txt", index), strings.NewReader("concurrent needle"),
			docbank.PutOptions{MediaType: "text/plain"})
		require.NoError(t, err)
		request := docbank.ProcessingPlanRequest{Selector: docbank.ProcessingSelector{
			NodeID: receipt.Node.ID, ContentVersionID: receipt.Version.ID, Profile: "concurrent"}}
		plan, err := vault.PlanProcessing(t.Context(), request)
		require.NoError(t, err)
		requests = append(requests, docbank.StartProcessingRequest{PlanRequest: request, PlanFingerprint: plan.Fingerprint})
		versions = append(versions, receipt.Version.ID)
	}
	// Consent covers the profile across documents. Renewing it in each caller
	// lets the background worker enqueue competing jobs for earlier documents.
	_, err = vault.GrantProcessingPlanConsent(t.Context(), docbank.ProcessingConsentGrantRequest{
		PlanRequest: requests[0].PlanRequest, PlanFingerprint: requests[0].PlanFingerprint,
	})
	require.NoError(t, err)
	start := make(chan struct{})
	results := make(chan error, len(requests))
	var callers sync.WaitGroup
	for _, request := range requests {
		callers.Go(func() {
			<-start
			_, err := vault.StartProcessing(t.Context(), request)
			results <- err
		})
	}
	close(start)
	callers.Wait()
	for range requests {
		require.NoError(t, <-results)
	}
	report, err := vault.SearchDocuments(t.Context(), docbank.DocumentSearchRequest{Query: "needle", Profile: "concurrent",
		Mode: docbank.DocumentSearchSemantic, Fence: docbank.DocumentSourceFence{VaultUID: vault.ID(), ContentVersionIDs: versions}})
	require.NoError(t, err)
	require.Len(t, report.Results, len(requests))
}

func TestEmbeddedProcessingEnforcesProfileSearchLimits(t *testing.T) {
	t.Parallel()
	provider := newSyntheticEmbeddingProvider(t)
	profile := embeddedProcessingProfile(t, plaintextDescriptorForProfile(t))
	profile.Rendition = nil
	profile.RetentionDisclosure.RetainSanitizedMarkdown = false
	profile.Embeddings = []document.EmbeddingBindingV1{syntheticEmbeddingBinding(provider.descriptor)}
	profile.Retrieval = document.RetrievalPolicyV1{LexicalLimit: 1, VectorLimit: 2}
	vault, err := docbank.New(t.Context(), docbank.Config{Root: t.TempDir(),
		Processing: docbank.ProcessingOptions{Profiles: map[string]docbank.ProcessingProfileConfig{
			"bounded": {Profile: profile, EmbeddingProviders: map[string]document.EmbeddingProvider{"direct": provider}},
		}}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, vault.Close()) })
	var versions []string
	for index := range 3 {
		receipt, err := vault.Put(t.Context(), fmt.Sprintf("/needle-%d.txt", index), strings.NewReader("semantic needle"),
			docbank.PutOptions{MediaType: "text/plain"})
		require.NoError(t, err)
		request := docbank.ProcessingPlanRequest{Selector: docbank.ProcessingSelector{NodeID: receipt.Node.ID,
			ContentVersionID: receipt.Version.ID, Profile: "bounded"}}
		plan, err := vault.PlanProcessing(t.Context(), request)
		require.NoError(t, err)
		_, err = vault.StartProcessing(t.Context(), docbank.StartProcessingRequest{PlanRequest: request, PlanFingerprint: plan.Fingerprint, Consent: true})
		require.NoError(t, err)
		versions = append(versions, receipt.Version.ID)
	}
	for _, test := range []struct {
		mode        docbank.DocumentSearchMode
		limit, want int
	}{
		{docbank.DocumentSearchLexical, 10, 1},
		{docbank.DocumentSearchSemantic, 10, 2},
		{docbank.DocumentSearchHybrid, 1, 1},
	} {
		t.Run(string(test.mode), func(t *testing.T) {
			report, err := vault.SearchDocuments(t.Context(), docbank.DocumentSearchRequest{Query: "needle", Profile: "bounded",
				Mode: test.mode, Limit: test.limit, Fence: docbank.DocumentSourceFence{VaultUID: vault.ID(), ContentVersionIDs: versions}})
			require.NoError(t, err)
			require.Len(t, report.Results, test.want)
			require.True(t, report.Truncated)
		})
	}
}

func TestEmbeddedProcessingBuildsChunkEmbeddingsFromNormalizedEvidence(t *testing.T) {
	t.Parallel()
	renditionProvider, err := plaintext.New(plaintext.Profile{MaxDocumentBytes: 1 << 20})
	require.NoError(t, err)
	embeddingProvider := newSyntheticEmbeddingProvider(t)
	profile := embeddedProcessingProfile(t, renditionProvider.Descriptor())
	profile.Embeddings = []document.EmbeddingBindingV1{syntheticChunkEmbeddingBinding(embeddingProvider.descriptor)}
	vault, err := docbank.New(t.Context(), docbank.Config{Root: t.TempDir(),
		Processing: docbank.ProcessingOptions{Profiles: map[string]docbank.ProcessingProfileConfig{
			"private": {Profile: profile, RenditionProvider: renditionProvider,
				EmbeddingProviders: map[string]document.EmbeddingProvider{"chunks": embeddingProvider},
				Tokenizers:         map[string]document.Tokenizer{"chunks": syntheticRuneTokenizer{}}},
		}}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, vault.Close()) })
	receipt, err := vault.Put(t.Context(), "/private.txt", strings.NewReader("chunk semantic needle"),
		docbank.PutOptions{MediaType: "text/plain"})
	require.NoError(t, err)
	selector := docbank.ProcessingSelector{NodeID: receipt.Node.ID,
		ContentVersionID: receipt.Version.ID, Profile: "private"}
	plan, err := vault.PlanProcessing(t.Context(), docbank.ProcessingPlanRequest{Selector: selector})
	require.NoError(t, err)
	_, err = vault.StartProcessing(t.Context(), docbank.StartProcessingRequest{
		PlanRequest: docbank.ProcessingPlanRequest{Selector: selector}, PlanFingerprint: plan.Fingerprint, Consent: true})
	require.NoError(t, err)
	fence := docbank.DocumentSourceFence{VaultUID: vault.ID(), ContentVersionIDs: []string{receipt.Version.ID}}
	report, err := vault.SearchDocuments(t.Context(), docbank.DocumentSearchRequest{
		Query: "needle", Mode: docbank.DocumentSearchSemantic, Profile: "private", BindingID: "chunks", Fence: fence})
	require.NoError(t, err)
	require.Len(t, report.Results, 1)
	require.Equal(t, receipt.Version.ID, report.Results[0].ContentVersionID)
	require.Equal(t, "rendition_chunk", report.Results[0].Evidence[0].InputKind)
}

func TestEmbeddedProcessingPreservesTimedEvidenceAcrossSearchLanes(t *testing.T) {
	t.Parallel()
	renditionProvider := newTimedTranscriptRenditionProvider(t)
	embeddingProvider := newSyntheticEmbeddingProvider(t)
	profile := embeddedProcessingProfile(t, renditionProvider.Descriptor())
	profile.Rendition.AdapterContract = "timed-transcript.in-process/v1"
	profile.Rendition.Name = "timed-transcript"
	profile.Rendition.RequestedArtifacts = []document.EvidenceArtifactRole{document.EvidenceArtifactTranscript}
	profile.RetentionDisclosure.RetainTypedArtifacts = true
	profile.Embeddings = []document.EmbeddingBindingV1{syntheticChunkEmbeddingBinding(embeddingProvider.descriptor)}
	vault, err := docbank.New(t.Context(), docbank.Config{Root: t.TempDir(),
		Processing: docbank.ProcessingOptions{Profiles: map[string]docbank.ProcessingProfileConfig{
			"timed": {Profile: profile, RenditionProvider: renditionProvider,
				EmbeddingProviders: map[string]document.EmbeddingProvider{"chunks": embeddingProvider},
				Tokenizers:         map[string]document.Tokenizer{"chunks": syntheticRuneTokenizer{}}},
		}}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, vault.Close()) })

	process := func(path, body string) docbank.PutReceipt {
		t.Helper()
		receipt, putErr := vault.Put(t.Context(), path, bytes.NewReader(syntheticWAV(body)),
			docbank.PutOptions{MediaType: "audio/wav"})
		require.NoError(t, putErr)
		selector := docbank.ProcessingSelector{NodeID: receipt.Node.ID,
			ContentVersionID: receipt.Version.ID, Profile: "timed"}
		plan, planErr := vault.PlanProcessing(t.Context(), docbank.ProcessingPlanRequest{Selector: selector})
		require.NoError(t, planErr)
		_, startErr := vault.StartProcessing(t.Context(), docbank.StartProcessingRequest{
			PlanRequest:     docbank.ProcessingPlanRequest{Selector: selector},
			PlanFingerprint: plan.Fingerprint, Consent: true,
		})
		require.NoError(t, startErr)
		return receipt
	}
	timed := process("/timed.wav", "timed source")
	untimed := process("/untimed.wav", "untimed source")
	stale := process("/stale.wav", "timed stale source")

	assertSpan := func(reference docbank.DocumentEvidenceReference, start, end int64) {
		t.Helper()
		require.NotNil(t, reference.TimeSpan)
		require.Equal(t, start, reference.TimeSpan.StartMS)
		require.Equal(t, end, reference.TimeSpan.EndMS)
		require.NotEmpty(t, reference.BuildID)
		raw, marshalErr := json.Marshal(reference, json.Deterministic(true))
		require.NoError(t, marshalErr)
		require.Contains(t, string(raw), `"time_span":{`)
		require.Contains(t, string(raw), fmt.Sprintf(`"start_ms":%d`, start))
		require.Contains(t, string(raw), fmt.Sprintf(`"end_ms":%d`, end))
	}
	timedFence := docbank.DocumentSourceFence{VaultUID: vault.ID(), ContentVersionIDs: []string{timed.Version.ID}}
	for _, mode := range []docbank.DocumentSearchMode{docbank.DocumentSearchLexical,
		docbank.DocumentSearchSemantic, docbank.DocumentSearchHybrid} {
		report, searchErr := vault.SearchDocuments(t.Context(), docbank.DocumentSearchRequest{
			Query: "needle", Mode: mode, Profile: "timed", BindingID: "chunks", Fence: timedFence,
		})
		require.NoError(t, searchErr)
		require.Len(t, report.Results, 1)
		require.Equal(t, timed.Version.ID, report.Results[0].ContentVersionID)
		for _, reference := range report.Results[0].Evidence {
			assertSpan(reference, 0, 1000)
		}
	}

	vectorOnly, err := vault.SearchDocuments(t.Context(), docbank.DocumentSearchRequest{
		Query: "semantic-only", Mode: docbank.DocumentSearchSemantic, Profile: "timed",
		BindingID: "chunks", Fence: timedFence,
	})
	require.NoError(t, err)
	require.Len(t, vectorOnly.Results, 1)
	require.NotContains(t, vectorOnly.Results[0].Excerpt, "semantic-only")
	assertSpan(vectorOnly.Results[0].Evidence[0], 7000, 9500)

	untimedReport, err := vault.SearchDocuments(t.Context(), docbank.DocumentSearchRequest{
		Query: "untimed", Mode: docbank.DocumentSearchLexical, Profile: "timed",
		Fence: docbank.DocumentSourceFence{VaultUID: vault.ID(), ContentVersionIDs: []string{untimed.Version.ID}},
	})
	require.NoError(t, err)
	require.Len(t, untimedReport.Results, 1)
	require.Nil(t, untimedReport.Results[0].Evidence[0].TimeSpan)
	untimedJSON, err := json.Marshal(untimedReport.Results[0].Evidence[0], json.Deterministic(true))
	require.NoError(t, err)
	require.NotContains(t, string(untimedJSON), `"time_span"`)

	replacement, err := vault.Put(t.Context(), "/stale.wav", bytes.NewReader(syntheticWAV("replacement source")),
		docbank.PutOptions{MediaType: "audio/wav", IfRevision: stale.Node.Revision})
	require.NoError(t, err)
	require.NotEqual(t, stale.Version.ID, replacement.Version.ID)
	staleReport, err := vault.SearchDocuments(t.Context(), docbank.DocumentSearchRequest{
		Query: "needle", Mode: docbank.DocumentSearchLexical, Profile: "timed", BindingID: "chunks",
		Fence: docbank.DocumentSourceFence{VaultUID: vault.ID(), ContentVersionIDs: []string{stale.Version.ID}},
	})
	require.NoError(t, err)
	require.Empty(t, staleReport.Results)
}

type syntheticTranscriptSource struct{}

func (syntheticTranscriptSource) Transcript(context.Context, string) (document.SuppliedTranscript, error) {
	return document.SuppliedTranscript{Provider: "synthetic", Text: "async media semantic needle\n"}, nil
}

type largeTranscriptSource struct{}

func (largeTranscriptSource) Transcript(context.Context, string) (document.SuppliedTranscript, error) {
	return document.SuppliedTranscript{Provider: "synthetic", Text: strings.Repeat("a", (16<<20)+1)}, nil
}

func TestEmbeddedLargeSuppliedTranscriptRead(t *testing.T) {
	t.Parallel()
	renderer, err := suppliedtranscript.New(suppliedtranscript.Profile{
		Source: largeTranscriptSource{}, SourceBinding: embeddedHash("large-media-source"), MaxDocumentChars: 18 << 20,
	})
	require.NoError(t, err)
	result := testEmbeddedTranscriptRead(t, renderer, "ready")
	require.Len(t, result.Transcript.Units[0].Text, (16<<20)+1)
}

func TestEmbeddedUnboundSuppliedTimedTranscriptRead(t *testing.T) {
	t.Parallel()
	renderer := newTimedTranscriptRenditionProvider(t)
	renderer.origin = "supplied"
	result := testEmbeddedTranscriptRead(t, renderer, "ready")
	require.Equal(t, "generated", result.Transcript.Origin)
	require.Empty(t, result.Transcript.SuppliedInputID)
	require.Equal(t, "partial", result.Transcript.SpeechState)
	require.Equal(t, "en", result.Transcript.Language)
	require.Equal(t, "needle first phrase", result.Transcript.Units[0].Text)
	t.Run("custom stored contract", func(t *testing.T) {
		result := testEmbeddedTranscriptRead(t, customTranscriptProvider{newTimedTranscriptRenditionProvider(t)}, "unavailable")
		require.Nil(t, result.Transcript)
		require.Equal(t, "transcribed", result.CoverageState)
	})
	t.Run("transformed supplied transcript", func(t *testing.T) {
		provider, err := suppliedtranscript.New(suppliedtranscript.Profile{Source: syntheticTranscriptSource{}, SourceBinding: embeddedHash("transformed-source"), MaxDocumentChars: 1 << 20})
		require.NoError(t, err)
		result := testEmbeddedTranscriptRead(t, transformedTranscriptProvider{provider}, "ready")
		require.Empty(t, result.Transcript.SuppliedInputID)
		require.Equal(t, "transformed media semantic needle\n", result.Transcript.Units[0].Text)
		policy, err := document.NewEvidencePolicy(1 << 20)
		require.NoError(t, err)
		source, artifact, err := document.BuildTranscriptSourceEvidenceV1(document.SuppliedTranscript{Provider: "synthetic", Text: "async media semantic needle\n"}, policy)
		require.NoError(t, err)
		require.Equal(t, artifact.SHA256, result.Transcript.ArtifactSHA256)
		source.Units[0].Text = "transformed media semantic needle\n"
		normalized, err := document.NormalizeEvidenceV1(source, policy)
		require.NoError(t, err)
		require.Equal(t, normalized.Checksum, result.Transcript.EvidenceChecksum)
	})
}

type customTranscriptProvider struct{ document.RenditionProvider }

func (provider customTranscriptProvider) Render(ctx context.Context, upload document.AuthorizedUpload, authorization document.RenditionAuthorization) (document.RenditionResult, error) {
	result, err := provider.RenditionProvider.Render(ctx, upload, authorization)
	if err == nil {
		payload := []byte(`{"contract_version":"custom-transcript/v1","text":"original"}`)
		result.Artifacts[0].Payload = payload
		result.Artifacts[0].SHA256 = embeddedHash(string(payload))
		result.Evidence.Artifacts[0].SHA256 = result.Artifacts[0].SHA256
	}
	return result, err
}

type transformedTranscriptProvider struct{ document.RenditionProvider }

func (provider transformedTranscriptProvider) Render(ctx context.Context, upload document.AuthorizedUpload, authorization document.RenditionAuthorization) (document.RenditionResult, error) {
	result, err := provider.RenditionProvider.Render(ctx, upload, authorization)
	if err == nil {
		result.Evidence.Units[0].Text = "transformed media semantic needle\n"
	}
	return result, err
}

func testEmbeddedTranscriptRead(t *testing.T, renderer document.RenditionProvider, expectedState string) docbank.MediaTranscript {
	t.Helper()
	var result docbank.MediaTranscript
	synctest.Test(t, func(t *testing.T) {
		profile := embeddedProcessingProfile(t, renderer.Descriptor())
		profile.Rendition.Name = "large-transcript"
		profile.Rendition.MaxResponseBytes = 64 << 20
		profile.Rendition.RequestedArtifacts = []document.EvidenceArtifactRole{document.EvidenceArtifactTranscript}
		profile.EvidenceLexical.MaxDocumentChars = 18 << 20
		profile.EvidenceLexical.MaxUnitRunes = 18 << 20
		profile.RetentionDisclosure.RetainTypedArtifacts = true
		vault, err := docbank.New(t.Context(), docbank.Config{Root: t.TempDir(), Processing: docbank.ProcessingOptions{
			Profiles: map[string]docbank.ProcessingProfileConfig{"large": {Profile: profile, RenditionProvider: renderer}},
		}})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, vault.Close()) })
		wav := mediatest.WAV()
		digest := sha256.Sum256(wav)
		digestHex := hex.EncodeToString(digest[:])
		receipt, err := vault.SubmitSuppliedMedia(t.Context(), docbank.SuppliedMediaRequest{
			OperationID: "00000000-0000-4000-8000-000000000481", Content: bytes.NewReader(wav),
			Filename: "large.wav", MediaType: "audio/wav", SHA256: digestHex, ByteLength: int64(len(wav)),
			Occurrence: docbank.MediaOccurrenceInput{Ref: "large-call", Revision: "1"},
		})
		require.NoError(t, err)
		node, err := vault.Stat(t.Context(), "/media/"+digestHex[:2]+"/"+digestHex+".wav")
		require.NoError(t, err)
		request := docbank.ProcessingPlanRequest{Selector: docbank.ProcessingSelector{NodeID: node.ID, ContentVersionID: receipt.ContentVersionID, Profile: "large"}}
		plan, err := vault.PlanProcessing(t.Context(), request)
		require.NoError(t, err)
		_, err = vault.GrantProcessingPlanConsent(t.Context(), docbank.ProcessingConsentGrantRequest{PlanRequest: request, PlanFingerprint: plan.Fingerprint})
		require.NoError(t, err)
		queued, err := vault.RetryMedia(t.Context(), "00000000-0000-4000-8000-000000000482", receipt.SourceID, docbank.MediaProcessingRequest{Profile: "large"})
		require.NoError(t, err)
		require.EventuallyWithT(t, func(collect *assert.CollectT) {
			status, statusErr := vault.ProcessingStatus(t.Context(), docbank.ProcessingStatusRequest{JobID: queued.JobID})
			require.NoError(collect, statusErr)
			require.Equal(collect, "completed", status.State, "%+v", status)
		}, 2*time.Minute, 100*time.Millisecond)
		result, err = vault.MediaTranscript(t.Context(), docbank.MediaTranscriptRequest{SourceID: receipt.SourceID, SourceVersionID: receipt.SourceVersionID, ContentVersionID: receipt.ContentVersionID})
		require.NoError(t, err)
		require.Equal(t, expectedState, result.EvidenceState)
	})
	return result
}

func TestVaultRemoteRecordingReceiptReadsSavedSubmission(t *testing.T) {
	t.Parallel()
	vault, err := docbank.New(t.Context(), docbank.Config{Root: t.TempDir()})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, vault.Close()) })
	operationID := "00000000-0000-4000-8000-000000000461"
	submitted, err := vault.SubmitRemoteRecording(t.Context(), docbank.RemoteRecordingRequest{
		OperationID:  operationID,
		ReferenceURL: "https://recordings.invalid/private?token=SYNTHETIC-SECRET",
		CanonicalURL: "https://recordings.invalid/receipt",
		Occurrence:   docbank.MediaOccurrenceInput{Ref: "receipt-call", Revision: "1", Filename: "receipt.wav"},
	})
	require.NoError(t, err)
	read, err := vault.RemoteRecordingReceipt(t.Context(), operationID)
	require.NoError(t, err)
	require.Equal(t, submitted, read)
	_, err = vault.RemoteRecordingReceipt(t.Context(), "00000000-0000-4000-8000-000000000462")
	require.ErrorIs(t, err, docbank.ErrNotFound)
}

func TestEmbeddedMediaEmbeddingContinuationSeparatesReplacementConsentAcrossRestart(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		renderer, err := suppliedtranscript.New(suppliedtranscript.Profile{
			Source: syntheticTranscriptSource{}, SourceBinding: embeddedHash("async-media-source"),
			MaxDocumentChars: 1 << 20,
		})
		require.NoError(t, err)
		embedder := newSyntheticEmbeddingProvider(t)
		embedder.started = make(chan struct{})
		embedder.failure = errors.New("synthetic transient embedding failure")
		profile := embeddedProcessingProfile(t, renderer.Descriptor())
		profile.Rendition.Name = "synthetic-transcript"
		profile.Rendition.RequestedArtifacts = []document.EvidenceArtifactRole{document.EvidenceArtifactTranscript}
		profile.RetentionDisclosure.RetainTypedArtifacts = true
		profile.Embeddings = []document.EmbeddingBindingV1{syntheticChunkEmbeddingBinding(embedder.descriptor)}
		config := docbank.Config{Root: t.TempDir(), Processing: docbank.ProcessingOptions{
			Profiles: map[string]docbank.ProcessingProfileConfig{"media-semantic": {
				Profile: profile, RenditionProvider: renderer,
				EmbeddingProviders: map[string]document.EmbeddingProvider{"chunks": embedder},
				Tokenizers:         map[string]document.Tokenizer{"chunks": syntheticRuneTokenizer{}},
				EmbeddingClassifiers: map[string]docbank.EmbeddingErrorClassifier{"chunks": func(error) (docbank.EmbeddingFailureClass, time.Duration) {
					return docbank.EmbeddingFailureTransient, time.Second
				}},
			}},
		}}
		vault, err := docbank.New(t.Context(), config)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, vault.Close()) })
		wav := mediatest.WAV()
		digest := sha256.Sum256(wav)
		digestHex := hex.EncodeToString(digest[:])
		receipt, err := vault.SubmitSuppliedMedia(t.Context(), docbank.SuppliedMediaRequest{
			OperationID: "00000000-0000-4000-8000-000000000451", Content: bytes.NewReader(wav),
			Filename: "semantic.wav", MediaType: "audio/wav", SHA256: digestHex,
			ByteLength: int64(len(wav)), Occurrence: docbank.MediaOccurrenceInput{
				Ref: "semantic-call", Revision: "1", Filename: "semantic.wav",
			},
		})
		require.NoError(t, err)
		node, err := vault.Stat(t.Context(), "/media/"+digestHex[:2]+"/"+digestHex+".wav")
		require.NoError(t, err)
		selector := docbank.ProcessingSelector{NodeID: node.ID,
			ContentVersionID: receipt.ContentVersionID, Profile: "media-semantic"}
		planRequest := docbank.ProcessingPlanRequest{Selector: selector}
		plan, err := vault.PlanProcessing(t.Context(), planRequest)
		require.NoError(t, err)
		_, err = vault.GrantProcessingPlanConsent(t.Context(), docbank.ProcessingConsentGrantRequest{
			PlanRequest: planRequest, PlanFingerprint: plan.Fingerprint,
		})
		require.NoError(t, err)
		queued, err := vault.RetryMedia(t.Context(),
			"00000000-0000-4000-8000-000000000452", receipt.SourceID,
			docbank.MediaProcessingRequest{Profile: "media-semantic"})
		require.NoError(t, err)
		select {
		case <-embedder.started:
		case <-time.After(10 * time.Second):
			t.Fatal("embedding continuation did not reach provider")
		}
		_, err = vault.RevokeProcessingPlanConsent(t.Context())
		require.NoError(t, err)
		embedder.failure = nil
		require.EventuallyWithT(t, func(collect *assert.CollectT) {
			status, statusErr := vault.ProcessingStatus(t.Context(),
				docbank.ProcessingStatusRequest{JobID: queued.JobID})
			require.NoError(collect, statusErr)
			require.Equal(collect, "failed", status.State, "%+v", status)
			require.Equal(collect, "authorization", status.FailureCode, "%+v", status)
		}, 10*time.Second, 20*time.Millisecond)
		require.NoError(t, vault.Close())
		vault, err = docbank.New(t.Context(), config)
		require.NoError(t, err)
		db, err := store.DefaultSQLiteDriver().Open(filepath.Join(config.Root, "docbank.db"),
			docsqlite.OpenOptions{Access: docsqlite.ReadWriteExisting, TransactionMode: docsqlite.Deferred})
		require.NoError(t, err)
		var unauthorizedEmbeddingState, unauthorizedEmbeddingFailure string
		require.NoError(t, db.QueryRowContext(t.Context(),
			"SELECT state,COALESCE(failure_code,'') FROM embedding_jobs LIMIT 1").Scan(
			&unauthorizedEmbeddingState, &unauthorizedEmbeddingFailure))
		require.NoError(t, db.Close())
		require.Equal(t, "failed", unauthorizedEmbeddingState)
		require.Equal(t, "authorization", unauthorizedEmbeddingFailure)
		// Restart with an embedding call in flight, not before a worker claims it.
		embedder.release = make(chan struct{})
		beforeRestartCalls := embedder.calls.Load()
		plan, err = vault.PlanProcessing(t.Context(), planRequest)
		require.NoError(t, err)
		_, err = vault.GrantProcessingPlanConsent(t.Context(), docbank.ProcessingConsentGrantRequest{
			PlanRequest: planRequest, PlanFingerprint: plan.Fingerprint,
		})
		require.NoError(t, err)
		retried, err := vault.RetryMedia(t.Context(),
			"00000000-0000-4000-8000-000000000453", receipt.SourceID,
			docbank.MediaProcessingRequest{Profile: "media-semantic"})
		require.NoError(t, err)
		require.Eventually(t, func() bool { return embedder.calls.Load() > beforeRestartCalls },
			10*time.Second, time.Millisecond)
		require.NoError(t, vault.Close())
		close(embedder.release)
		vault, err = docbank.New(t.Context(), config)
		require.NoError(t, err)
		require.EventuallyWithT(t, func(collect *assert.CollectT) {
			status, statusErr := vault.ProcessingStatus(t.Context(),
				docbank.ProcessingStatusRequest{JobID: retried.JobID})
			require.NoError(collect, statusErr)
			require.Equal(collect, "completed", status.State, "%+v", status)
			require.Equal(collect, 1, status.CompletedBindings, "%+v", status)
		}, 10*time.Second, 20*time.Millisecond)
		oldStatus, err := vault.ProcessingStatus(t.Context(),
			docbank.ProcessingStatusRequest{JobID: queued.JobID})
		require.NoError(t, err)
		require.Equal(t, "failed", oldStatus.State)
		require.Equal(t, "authorization", oldStatus.FailureCode)
		require.Zero(t, oldStatus.CompletedBindings)
		require.EventuallyWithT(t, func(collect *assert.CollectT) {
			status, statusErr := vault.MediaStatus(t.Context(), receipt.SourceID)
			require.NoError(collect, statusErr)
			require.Equal(collect, "succeeded", status.OperationState)
		}, 10*time.Second, 20*time.Millisecond)
		// Replaying a retry reads its receipt, whose state comes from the bound job.
		operationState := func(operationID string) string {
			replayed, replayErr := vault.RetryMedia(t.Context(), operationID, receipt.SourceID,
				docbank.MediaProcessingRequest{Profile: "media-semantic"})
			require.NoError(t, replayErr)
			return replayed.OperationState
		}
		require.Equal(t, "succeeded", operationState("00000000-0000-4000-8000-000000000453"))
		providerCalls := embedder.calls.Load()
		_, err = vault.RevokeProcessingPlanConsent(t.Context())
		require.NoError(t, err)
		plan, err = vault.PlanProcessing(t.Context(), planRequest)
		require.NoError(t, err)
		_, err = vault.GrantProcessingPlanConsent(t.Context(), docbank.ProcessingConsentGrantRequest{
			PlanRequest: planRequest, PlanFingerprint: plan.Fingerprint,
		})
		require.NoError(t, err)
		reused, err := vault.RetryMedia(t.Context(),
			"00000000-0000-4000-8000-000000000454", receipt.SourceID,
			docbank.MediaProcessingRequest{Profile: "media-semantic"})
		require.NoError(t, err)
		require.EventuallyWithT(t, func(collect *assert.CollectT) {
			status, statusErr := vault.ProcessingStatus(t.Context(),
				docbank.ProcessingStatusRequest{JobID: reused.JobID})
			require.NoError(collect, statusErr)
			require.Equal(collect, "completed", status.State, "%+v", status)
			require.Equal(collect, 1, status.CompletedBindings, "%+v", status)
		}, 10*time.Second, 20*time.Millisecond)
		require.Equal(t, providerCalls, embedder.calls.Load(),
			"fresh authority must reuse the already published vector generation")
		require.Equal(t, "failed", operationState("00000000-0000-4000-8000-000000000452"))
		require.Equal(t, "succeeded", operationState("00000000-0000-4000-8000-000000000453"))
		// The backfill records the outcome after the embedding job and index rebuild finish.
		require.EventuallyWithT(t, func(collect *assert.CollectT) {
			replayed, replayErr := vault.RetryMedia(t.Context(), "00000000-0000-4000-8000-000000000454",
				receipt.SourceID, docbank.MediaProcessingRequest{Profile: "media-semantic"})
			require.NoError(collect, replayErr)
			require.Equal(collect, "succeeded", replayed.OperationState)
		}, 10*time.Second, 20*time.Millisecond)
		require.NoError(t, vault.Close())
		db, err = store.DefaultSQLiteDriver().Open(filepath.Join(config.Root, "docbank.db"),
			docsqlite.OpenOptions{Access: docsqlite.ReadWriteExisting, TransactionMode: docsqlite.Deferred})
		require.NoError(t, err)
		defer func() { require.NoError(t, db.Close()) }()
		var failedJobs, completedJobs, vectorSets int
		require.NoError(t, db.QueryRowContext(t.Context(), `SELECT
			COUNT(*) FILTER (WHERE state='failed'),COUNT(*) FILTER (WHERE state='completed')
			FROM embedding_jobs`).Scan(&failedJobs, &completedJobs))
		require.NoError(t, db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM embedding_sets`).Scan(&vectorSets))
		require.Equal(t, 1, failedJobs)
		require.Equal(t, 2, completedJobs)
		require.Equal(t, 1, vectorSets, "fresh authority must reuse the immutable vector generation")
	})
}

func TestEmbeddedMediaExpiredEmbeddingConsentAllowsFreshSameFenceOperation(t *testing.T) {
	t.Parallel()
	synctest.Test(t, testEmbeddedMediaExpiredEmbeddingConsentAllowsFreshSameFenceOperation)
}

func testEmbeddedMediaExpiredEmbeddingConsentAllowsFreshSameFenceOperation(t *testing.T) {
	renderer, err := suppliedtranscript.New(suppliedtranscript.Profile{
		Source: syntheticTranscriptSource{}, SourceBinding: embeddedHash("expired-media-source"),
		MaxDocumentChars: 1 << 20,
	})
	require.NoError(t, err)
	embedder := newSyntheticEmbeddingProvider(t)
	embedder.started = make(chan struct{})
	embedder.release = make(chan struct{})
	released := false
	t.Cleanup(func() {
		if !released {
			close(embedder.release)
		}
	})
	profile := embeddedProcessingProfile(t, renderer.Descriptor())
	profile.Rendition.Name = "synthetic-transcript"
	profile.Rendition.RequestedArtifacts = []document.EvidenceArtifactRole{document.EvidenceArtifactTranscript}
	profile.RetentionDisclosure.RetainTypedArtifacts = true
	profile.Embeddings = []document.EmbeddingBindingV1{syntheticChunkEmbeddingBinding(embedder.descriptor)}
	vault, err := docbank.New(t.Context(), docbank.Config{Root: t.TempDir(),
		Processing: docbank.ProcessingOptions{Profiles: map[string]docbank.ProcessingProfileConfig{
			"expired-media": {Profile: profile, RenditionProvider: renderer,
				EmbeddingProviders: map[string]document.EmbeddingProvider{"chunks": embedder},
				Tokenizers:         map[string]document.Tokenizer{"chunks": syntheticRuneTokenizer{}}},
		}}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, vault.Close()) })
	wav := mediatest.WAV()
	digest := sha256.Sum256(wav)
	digestHex := hex.EncodeToString(digest[:])
	receipt, err := vault.SubmitSuppliedMedia(t.Context(), docbank.SuppliedMediaRequest{
		OperationID: "00000000-0000-4000-8000-000000000471", Content: bytes.NewReader(wav),
		Filename: "expired-semantic.wav", MediaType: "audio/wav", SHA256: digestHex,
		ByteLength: int64(len(wav)), Occurrence: docbank.MediaOccurrenceInput{
			Ref: "expired-semantic-call", Revision: "1", Filename: "expired-semantic.wav",
		},
	})
	require.NoError(t, err)
	node, err := vault.Stat(t.Context(), "/media/"+digestHex[:2]+"/"+digestHex+".wav")
	require.NoError(t, err)
	planRequest := docbank.ProcessingPlanRequest{Selector: docbank.ProcessingSelector{
		NodeID: node.ID, ContentVersionID: receipt.ContentVersionID, Profile: "expired-media",
	}}
	plan, err := vault.PlanProcessing(t.Context(), planRequest)
	require.NoError(t, err)
	expiresAt := time.Now().Add(2 * time.Second)
	_, err = vault.GrantProcessingPlanConsent(t.Context(), docbank.ProcessingConsentGrantRequest{
		PlanRequest: planRequest, PlanFingerprint: plan.Fingerprint, ExpiresAt: &expiresAt,
	})
	require.NoError(t, err)
	expired, err := vault.RetryMedia(t.Context(),
		"00000000-0000-4000-8000-000000000472", receipt.SourceID,
		docbank.MediaProcessingRequest{Profile: "expired-media"})
	require.NoError(t, err)
	select {
	case <-embedder.started:
	case <-time.After(10 * time.Second):
		t.Fatal("embedding did not reach provider before consent expiry")
	}
	time.Sleep(time.Until(expiresAt))
	close(embedder.release)
	released = true
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		status, statusErr := vault.ProcessingStatus(t.Context(),
			docbank.ProcessingStatusRequest{JobID: expired.JobID})
		require.NoError(collect, statusErr)
		require.Equal(collect, "failed", status.State, "%+v", status)
		require.Equal(collect, "authorization", status.FailureCode, "%+v", status)
		require.Zero(collect, status.CompletedBindings, "%+v", status)
	}, 10*time.Second, 20*time.Millisecond)

	plan, err = vault.PlanProcessing(t.Context(), planRequest)
	require.NoError(t, err)
	_, err = vault.GrantProcessingPlanConsent(t.Context(), docbank.ProcessingConsentGrantRequest{
		PlanRequest: planRequest, PlanFingerprint: plan.Fingerprint,
	})
	require.NoError(t, err)
	fresh, err := vault.RetryMedia(t.Context(),
		"00000000-0000-4000-8000-000000000473", receipt.SourceID,
		docbank.MediaProcessingRequest{Profile: "expired-media"})
	require.NoError(t, err)
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		status, statusErr := vault.ProcessingStatus(t.Context(),
			docbank.ProcessingStatusRequest{JobID: fresh.JobID})
		require.NoError(collect, statusErr)
		require.Equal(collect, "completed", status.State, "%+v", status)
		require.Equal(collect, 1, status.CompletedBindings, "%+v", status)
	}, 10*time.Second, 20*time.Millisecond)
	oldStatus, err := vault.ProcessingStatus(t.Context(),
		docbank.ProcessingStatusRequest{JobID: expired.JobID})
	require.NoError(t, err)
	require.Equal(t, "failed", oldStatus.State)
	require.Equal(t, "authorization", oldStatus.FailureCode)
	require.Zero(t, oldStatus.CompletedBindings)
}

func TestEmbeddedProcessingSameFenceConsentRenewalCountsBindingOnce(t *testing.T) {
	t.Parallel()
	embedder := newSyntheticEmbeddingProvider(t)
	profile := embeddedProcessingProfile(t, plaintextDescriptorForProfile(t))
	profile.Rendition = nil
	profile.RetentionDisclosure.RetainSanitizedMarkdown = false
	profile.Embeddings = []document.EmbeddingBindingV1{syntheticEmbeddingBinding(embedder.descriptor)}
	vault, err := docbank.New(t.Context(), docbank.Config{Root: t.TempDir(),
		Processing: docbank.ProcessingOptions{Profiles: map[string]docbank.ProcessingProfileConfig{
			"same-fence": {Profile: profile,
				EmbeddingProviders: map[string]document.EmbeddingProvider{"direct": embedder}},
		}}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, vault.Close()) })
	receipt, err := vault.Put(t.Context(), "/same-fence.txt", strings.NewReader("same-fence needle"),
		docbank.PutOptions{MediaType: "text/plain"})
	require.NoError(t, err)
	planRequest := docbank.ProcessingPlanRequest{Selector: docbank.ProcessingSelector{
		NodeID: receipt.Node.ID, ContentVersionID: receipt.Version.ID, Profile: "same-fence",
	}}
	plan, err := vault.PlanProcessing(t.Context(), planRequest)
	require.NoError(t, err)
	_, err = vault.GrantProcessingPlanConsent(t.Context(), docbank.ProcessingConsentGrantRequest{
		PlanRequest: planRequest, PlanFingerprint: plan.Fingerprint,
	})
	require.NoError(t, err)
	first, err := vault.StartProcessing(t.Context(), docbank.StartProcessingRequest{
		PlanRequest: planRequest, PlanFingerprint: plan.Fingerprint,
	})
	require.NoError(t, err)
	firstCalls := embedder.calls.Load()

	_, err = vault.GrantProcessingPlanConsent(t.Context(), docbank.ProcessingConsentGrantRequest{
		PlanRequest: planRequest, PlanFingerprint: plan.Fingerprint,
	})
	require.NoError(t, err)
	renewed, err := vault.StartProcessing(t.Context(), docbank.StartProcessingRequest{
		PlanRequest: planRequest, PlanFingerprint: plan.Fingerprint,
	})
	require.NoError(t, err)
	require.NotEqual(t, first.ID, renewed.ID)
	for _, jobID := range []string{first.ID, renewed.ID} {
		status, statusErr := vault.ProcessingStatus(t.Context(),
			docbank.ProcessingStatusRequest{JobID: jobID})
		require.NoError(t, statusErr)
		require.Equal(t, "completed", status.State, "%+v", status)
		require.Equal(t, 1, status.CompletedBindings, "%+v", status)
	}
	require.Equal(t, firstCalls, embedder.calls.Load(),
		"renewed authority must reuse the already published vector generation")
}

func TestEmbeddedMediaEmbeddingContinuationCompletesAcrossRestart(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		renderer, err := suppliedtranscript.New(suppliedtranscript.Profile{
			Source: syntheticTranscriptSource{}, SourceBinding: embeddedHash("async-media-success-source"),
			MaxDocumentChars: 1 << 20,
		})
		require.NoError(t, err)
		embedder := newSyntheticEmbeddingProvider(t)
		embedder.started = make(chan struct{})
		embedder.failure = errors.New("synthetic transient embedding interruption")
		profile := embeddedProcessingProfile(t, renderer.Descriptor())
		profile.Rendition.Name = "synthetic-transcript"
		profile.Rendition.RequestedArtifacts = []document.EvidenceArtifactRole{document.EvidenceArtifactTranscript}
		profile.RetentionDisclosure.RetainTypedArtifacts = true
		profile.Embeddings = []document.EmbeddingBindingV1{syntheticChunkEmbeddingBinding(embedder.descriptor)}
		config := docbank.Config{Root: t.TempDir(), Processing: docbank.ProcessingOptions{
			Profiles: map[string]docbank.ProcessingProfileConfig{"media-semantic-success": {
				Profile: profile, RenditionProvider: renderer,
				EmbeddingProviders: map[string]document.EmbeddingProvider{"chunks": embedder},
				Tokenizers:         map[string]document.Tokenizer{"chunks": syntheticRuneTokenizer{}},
				EmbeddingClassifiers: map[string]docbank.EmbeddingErrorClassifier{"chunks": func(error) (docbank.EmbeddingFailureClass, time.Duration) {
					return docbank.EmbeddingFailureTransient, 2 * time.Second
				}},
			}},
		}}
		vault, err := docbank.New(t.Context(), config)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, vault.Close()) })
		wav := mediatest.WAV()
		digest := sha256.Sum256(wav)
		digestHex := hex.EncodeToString(digest[:])
		receipt, err := vault.SubmitSuppliedMedia(t.Context(), docbank.SuppliedMediaRequest{
			OperationID: "00000000-0000-4000-8000-000000000461", Content: bytes.NewReader(wav),
			Filename: "semantic-success.wav", MediaType: "audio/wav", SHA256: digestHex,
			ByteLength: int64(len(wav)), Occurrence: docbank.MediaOccurrenceInput{
				Ref: "semantic-success-call", Revision: "1", Filename: "semantic-success.wav",
			},
		})
		require.NoError(t, err)
		node, err := vault.Stat(t.Context(), "/media/"+digestHex[:2]+"/"+digestHex+".wav")
		require.NoError(t, err)
		selector := docbank.ProcessingSelector{NodeID: node.ID,
			ContentVersionID: receipt.ContentVersionID, Profile: "media-semantic-success"}
		planRequest := docbank.ProcessingPlanRequest{Selector: selector}
		plan, err := vault.PlanProcessing(t.Context(), planRequest)
		require.NoError(t, err)
		_, err = vault.GrantProcessingPlanConsent(t.Context(), docbank.ProcessingConsentGrantRequest{
			PlanRequest: planRequest, PlanFingerprint: plan.Fingerprint,
		})
		require.NoError(t, err)
		queued, err := vault.RetryMedia(t.Context(),
			"00000000-0000-4000-8000-000000000462", receipt.SourceID,
			docbank.MediaProcessingRequest{Profile: "media-semantic-success"})
		require.NoError(t, err)
		select {
		case <-embedder.started:
		case <-time.After(10 * time.Second):
			t.Fatal("successful embedding continuation did not reach provider")
		}
		require.EventuallyWithT(t, func(collect *assert.CollectT) {
			status, statusErr := vault.ProcessingStatus(t.Context(),
				docbank.ProcessingStatusRequest{JobID: queued.JobID})
			require.NoError(collect, statusErr)
			require.Equal(collect, "retry_wait", status.State, "%+v", status)
			require.Equal(collect, "embedding", status.Phase, "%+v", status)
		}, 10*time.Second, 20*time.Millisecond)
		embedder.failure = nil
		require.NoError(t, vault.Close())
		db, err := store.DefaultSQLiteDriver().Open(filepath.Join(config.Root, "docbank.db"),
			docsqlite.OpenOptions{Access: docsqlite.ReadWriteExisting, TransactionMode: docsqlite.Deferred})
		require.NoError(t, err)
		_, err = db.ExecContext(t.Context(), `UPDATE embedding_jobs
			SET available_at='1970-01-01T00:00:00.000000000Z' WHERE state='retry_wait'`)
		require.NoError(t, err)
		require.NoError(t, db.Close())
		vault, err = docbank.New(t.Context(), config)
		require.NoError(t, err)
		require.EventuallyWithT(t, func(collect *assert.CollectT) {
			status, statusErr := vault.ProcessingStatus(t.Context(),
				docbank.ProcessingStatusRequest{JobID: queued.JobID})
			require.NoError(collect, statusErr)
			require.Equal(collect, "completed", status.State, "%+v", status)
			require.Equal(collect, 1, status.CompletedBindings, "%+v", status)
		}, 15*time.Second, 20*time.Millisecond)
		require.EventuallyWithT(t, func(collect *assert.CollectT) {
			status, statusErr := vault.MediaStatus(t.Context(), receipt.SourceID)
			require.NoError(collect, statusErr)
			require.Equal(collect, "succeeded", status.OperationState, "%+v", status)
			require.Equal(collect, "transcribed", status.CoverageState, "%+v", status)
		}, 10*time.Second, 20*time.Millisecond)
		result, err := vault.SearchDocuments(t.Context(), docbank.DocumentSearchRequest{
			Query: "needle", Mode: docbank.DocumentSearchSemantic,
			Profile: "media-semantic-success", BindingID: "chunks", Limit: 10,
			Fence: docbank.DocumentSourceFence{VaultUID: vault.ID(), ContentVersionIDs: []string{receipt.ContentVersionID}},
		})
		require.NoError(t, err)
		require.Len(t, result.Results, 1)
		require.Equal(t, receipt.ContentVersionID, result.Results[0].ContentVersionID)
		require.Equal(t, "rendition_chunk", result.Results[0].Evidence[0].InputKind)
	})
}

func TestEmbeddedProcessingSupportsDirectEmbeddingWithoutRenditionProvider(t *testing.T) {
	t.Parallel()
	embeddingProvider := newSyntheticEmbeddingProvider(t)
	profile := embeddedProcessingProfile(t, plaintextDescriptorForProfile(t))
	profile.Rendition = nil
	profile.RetentionDisclosure.RetainSanitizedMarkdown = false
	profile.Embeddings = []document.EmbeddingBindingV1{syntheticEmbeddingBinding(embeddingProvider.descriptor)}
	vault, err := docbank.New(t.Context(), docbank.Config{Root: t.TempDir(),
		Processing: docbank.ProcessingOptions{Profiles: map[string]docbank.ProcessingProfileConfig{
			"direct": {Profile: profile,
				EmbeddingProviders: map[string]document.EmbeddingProvider{"direct": embeddingProvider}},
		}}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, vault.Close()) })
	receipt, err := vault.Put(t.Context(), "/private.txt", strings.NewReader("direct-only needle"),
		docbank.PutOptions{MediaType: "text/plain"})
	require.NoError(t, err)
	selector := docbank.ProcessingSelector{NodeID: receipt.Node.ID,
		ContentVersionID: receipt.Version.ID, Profile: "direct"}
	plan, err := vault.PlanProcessing(t.Context(), docbank.ProcessingPlanRequest{Selector: selector})
	require.NoError(t, err)
	require.Len(t, plan.Flow, 2)
	require.Equal(t, "embedding", plan.Flow[0].Capability)
	require.Contains(t, plan.DisclosedClasses, "query_text")
	require.NotContains(t, plan.RetainedClasses, "normalized_evidence")
	job, err := vault.StartProcessing(t.Context(), docbank.StartProcessingRequest{
		PlanRequest: docbank.ProcessingPlanRequest{Selector: selector}, PlanFingerprint: plan.Fingerprint, Consent: true})
	require.NoError(t, err)
	require.Empty(t, job.RenditionJobID)
	require.Equal(t, job.EmbeddingJobIDs[0], job.ID)
	status, err := vault.ProcessingStatus(t.Context(), docbank.ProcessingStatusRequest{JobID: job.ID})
	require.NoError(t, err)
	require.Equal(t, "completed", status.State)
	require.Equal(t, 1, status.CompletedBindings)
	fence := docbank.DocumentSourceFence{VaultUID: vault.ID(), ContentVersionIDs: []string{receipt.Version.ID}}
	report, err := vault.SearchDocuments(t.Context(), docbank.DocumentSearchRequest{
		Query: "needle", Mode: docbank.DocumentSearchSemantic, Profile: "direct", BindingID: "direct", Fence: fence})
	require.NoError(t, err)
	require.Len(t, report.Results, 1)
	require.Nil(t, report.Results[0].Evidence[0].TimeSpan)
}

func TestEmbeddedProcessingRejectsConflictingProvidersForOneDescriptor(t *testing.T) {
	t.Parallel()
	renditionProvider, err := plaintext.New(plaintext.Profile{MaxDocumentBytes: 1 << 20})
	require.NoError(t, err)
	first := newSyntheticEmbeddingProvider(t)
	second := newSyntheticEmbeddingProvider(t)
	require.Equal(t, first.descriptor.Fingerprint, second.descriptor.Fingerprint)
	profile := embeddedProcessingProfile(t, renditionProvider.Descriptor())
	profile.Embeddings = []document.EmbeddingBindingV1{syntheticEmbeddingBinding(first.descriptor)}
	config := func(provider document.EmbeddingProvider) docbank.Config {
		return docbank.Config{Root: t.TempDir(), Processing: docbank.ProcessingOptions{
			Profiles: map[string]docbank.ProcessingProfileConfig{
				"one": {Profile: profile, RenditionProvider: renditionProvider,
					EmbeddingProviders: map[string]document.EmbeddingProvider{"direct": first}},
				"two": {Profile: profile, RenditionProvider: renditionProvider,
					EmbeddingProviders: map[string]document.EmbeddingProvider{"direct": provider}},
			}}}
	}
	_, err = docbank.New(t.Context(), config(second))
	require.ErrorContains(t, err, "conflicts with another profile's provider")

	vault, err := docbank.New(t.Context(), config(first))
	require.NoError(t, err)
	require.NoError(t, vault.Close())

	conflictingClassifiers := config(first)
	for name, classification := range map[string]docbank.EmbeddingFailureClass{
		"one": docbank.EmbeddingFailurePermanent, "two": docbank.EmbeddingFailureTransient,
	} {
		configured := conflictingClassifiers.Processing.Profiles[name]
		configured.EmbeddingClassifiers = map[string]docbank.EmbeddingErrorClassifier{
			"direct": func(error) (docbank.EmbeddingFailureClass, time.Duration) { return classification, 0 },
		}
		conflictingClassifiers.Processing.Profiles[name] = configured
	}
	_, err = docbank.New(t.Context(), conflictingClassifiers)
	require.ErrorContains(t, err, "conflicts with another profile's classifier")
}

type timedTranscriptRenditionProvider struct {
	descriptor document.RenditionDescriptor
	policy     document.EvidencePolicy
	origin     string
}

func syntheticWAV(label string) []byte {
	payload := []byte(label)
	if len(payload)%2 != 0 {
		payload = append(payload, 0)
	}
	result := make([]byte, 44+len(payload))
	copy(result[0:4], "RIFF")
	binary.LittleEndian.PutUint32(result[4:8], uint32(len(result)-8))
	copy(result[8:12], "WAVE")
	copy(result[12:16], "fmt ")
	binary.LittleEndian.PutUint32(result[16:20], 16)
	binary.LittleEndian.PutUint16(result[20:22], 1)
	binary.LittleEndian.PutUint16(result[22:24], 1)
	binary.LittleEndian.PutUint32(result[24:28], 8000)
	binary.LittleEndian.PutUint32(result[28:32], 8000)
	binary.LittleEndian.PutUint16(result[32:34], 1)
	binary.LittleEndian.PutUint16(result[34:36], 8)
	copy(result[36:40], "data")
	binary.LittleEndian.PutUint32(result[40:44], uint32(len(payload)))
	copy(result[44:], payload)
	return result
}

func newTimedTranscriptRenditionProvider(t *testing.T) *timedTranscriptRenditionProvider {
	t.Helper()
	descriptor, err := document.NewRenditionDescriptor(document.RenditionDescriptor{
		ID: "timed-transcript.synthetic-v1", ContractVersion: document.RenditionProviderContractVersion,
		PolicyFingerprint: embeddedHash("timed-transcript-policy"),
		TrustBoundary:     document.RenditionTrustLocalProcess,
		SupportedFormats: []document.RenditionFormatCapability{{
			MediaFamily: "audio", MediaType: "audio/wav", InputKind: document.RenditionInputOriginalFile,
		}},
		ReturnsStructured: true,
		ArtifactRoles:     []document.EvidenceArtifactRole{document.EvidenceArtifactTranscript},
	})
	require.NoError(t, err)
	policy, err := document.NewEvidencePolicy(1_000_000)
	require.NoError(t, err)
	return &timedTranscriptRenditionProvider{descriptor: descriptor, policy: policy, origin: "generated"}
}

func (provider *timedTranscriptRenditionProvider) Descriptor() document.RenditionDescriptor {
	return provider.descriptor
}

func (provider *timedTranscriptRenditionProvider) Render(
	ctx context.Context, upload document.AuthorizedUpload, authorization document.RenditionAuthorization,
) (document.RenditionResult, error) {
	startedAt := time.Now().UTC()
	data, err := io.ReadAll(upload)
	if err != nil {
		return document.RenditionResult{}, err
	}
	var evidence document.SourceEvidenceV1
	var artifact document.RenditionArtifact
	if strings.Contains(string(data), "untimed") {
		evidence, artifact, err = document.BuildTranscriptSourceEvidenceV1(document.SuppliedTranscript{
			Provider: "synthetic", Text: "untimed supplied evidence",
		}, provider.policy)
	} else {
		evidence, artifact, err = mediatranscript.Build(mediatranscript.ArtifactV1{
			ContractVersion: "media-transcript/v1", Origin: provider.origin, Provider: "synthetic", Language: "en",
			Segments: []mediatranscript.Segment{
				{Order: 0, StartMS: 0, EndMS: 1000, Speaker: "Speaker 1", Text: "needle first phrase"},
				{Order: 1, StartMS: 7000, EndMS: 9500, Speaker: "Speaker 2", Text: "second vector phrase"},
			},
		}, authorization.MediaFamily, provider.policy)
	}
	if err != nil {
		return document.RenditionResult{}, err
	}
	authorizationFingerprint, err := authorization.Fingerprint()
	if err != nil {
		return document.RenditionResult{}, err
	}
	completedAt := time.Now().UTC()
	const timestampForm = "2006-01-02T15:04:05.000000000Z"
	return document.RenditionResult{
		Evidence: evidence, Artifacts: []document.RenditionArtifact{artifact},
		Receipt: document.RenditionReceipt{
			ProviderID: provider.descriptor.ID, DescriptorFingerprint: provider.descriptor.Fingerprint,
			PolicyFingerprint:           authorization.PolicyFingerprint,
			RenditionRequestFingerprint: authorization.RenditionRequestFingerprint,
			AuthorizationFingerprint:    authorizationFingerprint, SourceSHA256: authorization.SourceSHA256,
			OperationID: "timed-" + authorization.RenditionRequestFingerprint,
			StartedAt:   startedAt.Format(timestampForm), CompletedAt: completedAt.Format(timestampForm),
			Warnings: []string{"degraded_provenance"},
			Usage: document.RenditionUsage{Requests: 1, InputBytes: int64(len(data)),
				OutputBytes: int64(len(artifact.Payload)), Units: int64(len(evidence.Units))},
		},
	}, nil
}

func plaintextDescriptorForProfile(t *testing.T) document.RenditionDescriptor {
	t.Helper()
	provider, err := plaintext.New(plaintext.Profile{MaxDocumentBytes: 1 << 20})
	require.NoError(t, err)
	return provider.Descriptor()
}

type syntheticEmbeddingProvider struct {
	descriptor       document.EmbeddingDescriptor
	filenames        []string
	filenamesMu      sync.Mutex
	failure          error
	started, release chan struct{}
	calls            atomic.Int32
}

func newSyntheticEmbeddingProvider(t *testing.T) *syntheticEmbeddingProvider {
	t.Helper()
	contract, err := document.NewModelInputContract(document.ModelInputContractConfig{
		Profile: document.ModelInputProfileCustom, CompatibilityID: "synthetic-direct/v1",
		Document: document.ModelInputEncoder{Mode: document.ModelInputModeText, Template: "document: {{content}}"},
		Query:    document.ModelInputEncoder{Mode: document.ModelInputModeText, Template: "query: {{content}}"},
	})
	require.NoError(t, err)
	descriptor, err := document.NewEmbeddingDescriptor(document.EmbeddingDescriptor{
		ID: "synthetic-direct", ContractVersion: document.EmbeddingProviderContractVersion,
		PolicyFingerprint: embeddedHash("synthetic-embedding-policy"),
		TrustBoundary:     document.EmbeddingTrustLocalProcess, Model: "synthetic", ModelRevision: "v1",
		Dimension: 2, Metric: document.VectorMetricCosine,
		Normalization: document.VectorNormalizationUnitLength, ScalarEncoding: "float32",
		DocumentFormatter: "document/v1", QueryFormatter: "query/v1",
		InputKinds: []document.EmbeddingInputKind{document.EmbeddingInputOriginalFile,
			document.EmbeddingInputRenditionChunk},
		CompatibilityID: contract.CompatibilityID, SupportsTextQuery: true, ModelInput: contract,
		SupportedRequestModes: []document.ModelInputMode{document.ModelInputModeText},
	})
	require.NoError(t, err)
	return &syntheticEmbeddingProvider{descriptor: descriptor}
}

func (provider *syntheticEmbeddingProvider) Descriptor() document.EmbeddingDescriptor {
	return provider.descriptor
}

func (provider *syntheticEmbeddingProvider) Embed(ctx context.Context, inputs []document.EmbeddingInput,
	_ document.EmbeddingAuthorization,
) (document.EmbeddingResult, error) {
	if provider.calls.Add(1) == 1 && provider.started != nil {
		close(provider.started)
	}
	if provider.release != nil {
		select {
		case <-ctx.Done():
			return document.EmbeddingResult{}, ctx.Err()
		case <-provider.release:
		}
	}
	if provider.failure != nil {
		return document.EmbeddingResult{}, provider.failure
	}
	vectors := make([]document.EmbeddingVector, len(inputs))
	for index, input := range inputs {
		text := input.Text
		if input.Source != nil {
			provider.filenamesMu.Lock()
			provider.filenames = append(provider.filenames, input.Source.Metadata().Filename)
			provider.filenamesMu.Unlock()
			body, err := io.ReadAll(input.Source)
			if err != nil {
				return document.EmbeddingResult{}, err
			}
			text = string(body)
		}
		vector := []float32{0, 1}
		if strings.Contains(text, "needle") {
			vector = []float32{1, 0}
		}
		vectors[index] = document.EmbeddingVector{Key: input.Key, Values: vector}
	}
	return document.EmbeddingResult{Vectors: vectors}, nil
}

func syntheticEmbeddingBinding(descriptor document.EmbeddingDescriptor) document.EmbeddingBindingV1 {
	return document.EmbeddingBindingV1{Activation: document.EmbeddingRequired,
		AuthorizationFingerprint: embeddedHash("embedding-authorization"),
		CompatibilityID:          descriptor.CompatibilityID, CredentialBinding: "credential:none",
		Descriptor: document.ProviderDescriptorV1{ID: descriptor.ID, Fingerprint: descriptor.Fingerprint},
		Dimensions: descriptor.Dimension, DisclosureFingerprint: embeddedHash("embedding-disclosure"),
		DocumentFormatter: descriptor.DocumentFormatter, InputKind: document.EmbeddingInputOriginalFile,
		MaxBatchItems: 8, MaxInputBytes: 1 << 20, MaxResponseBytes: 1 << 20,
		Metric: descriptor.Metric, ModelInput: descriptor.ModelInput, Model: descriptor.Model, Name: "direct",
		Normalization: descriptor.Normalization, QueryFormatter: descriptor.QueryFormatter,
		ScalarEncoding: descriptor.ScalarEncoding, TrustBoundary: string(descriptor.TrustBoundary)}
}

func syntheticChunkEmbeddingBinding(descriptor document.EmbeddingDescriptor) document.EmbeddingBindingV1 {
	binding := syntheticEmbeddingBinding(descriptor)
	binding.Name = "chunks"
	binding.InputKind = document.EmbeddingInputRenditionChunk
	binding.MaxInputTokens = 1_000_000
	binding.Chunk = &document.EmbeddingChunkPolicyV1{ContextFingerprint: embeddedHash("chunk-context"),
		Formatter: "rendition-chunk/v1", MaxTokens: 64, OverlapTokens: 8,
		Tokenizer: "synthetic-runes", TokenizerRevision: "v1", TruncationPolicy: document.TruncationPolicyReject}
	return binding
}

type syntheticRuneTokenizer struct{}

func (syntheticRuneTokenizer) Identity() document.TokenizerIdentity {
	return document.TokenizerIdentity{Name: "synthetic-runes", Revision: "v1"}
}

func (syntheticRuneTokenizer) PrefixTokenCountsMonotonic() bool { return true }

func (syntheticRuneTokenizer) Tokenize(text string, limit int) ([]document.TokenBoundary, error) {
	runes := []rune(text)
	if len(runes) > limit {
		return nil, document.ErrTokenizerLimit
	}
	result := make([]document.TokenBoundary, len(runes))
	for index := range runes {
		result[index] = document.TokenBoundary{Start: index, End: index + 1}
	}
	return result, nil
}

func embeddedHash(value string) string {
	digest := sha256.Sum256([]byte(value))
	return hex.EncodeToString(digest[:])
}

func embeddedProcessingProfile(t *testing.T, descriptor document.RenditionDescriptor) document.ProcessingProfileV1 {
	t.Helper()
	hash := func(value string) string {
		digest := sha256.Sum256([]byte(value))
		return hex.EncodeToString(digest[:])
	}
	return document.ProcessingProfileV1{
		ContractVersion: document.ProcessingProfileContractV1,
		Rendition: &document.RenditionBindingV1{
			AdapterContract: "plaintext.in-process/v1", AuthorizationFingerprint: hash("authorization"),
			CredentialBinding: "credential:none", DeploymentFingerprint: hash("deployment"),
			Descriptor:            document.ProviderDescriptorV1{ID: descriptor.ID, Fingerprint: descriptor.Fingerprint},
			DisclosureFingerprint: hash("rendition-disclosure"), MaxDocumentBytes: 1 << 20,
			MaxResponseBytes: 1 << 20, MaxUnits: 1000, Name: "plaintext",
			RequestedArtifacts: []document.EvidenceArtifactRole{document.EvidenceArtifactStructured},
			TrustBoundary:      string(descriptor.TrustBoundary), UploadOptionsFingerprint: hash("upload"),
		},
		EvidenceLexical: document.EvidenceLexicalPolicyV1{
			CompletenessFingerprint: hash("completeness"), LexicalSegmenterFingerprint: hash("segments"),
			MaxDocumentChars: 1_000_000, MaxSegmentRunes: 1000, MaxUnitRunes: 100_000,
			NormalizedEvidenceContract: document.NormalizedEvidenceContractV1,
			NormalizerFingerprint:      hash("normalizer"), RenditionContract: document.RenditionContractV1,
			SanitizerFingerprint: hash("sanitizer"), SourceEvidenceContract: document.SourceEvidenceContractV1,
		},
		RetentionDisclosure: document.RetentionDisclosurePolicyV1{
			AttachmentPolicyFingerprint: hash("attachment"), ConsentFingerprint: hash("consent"),
			RetainSanitizedMarkdown: true, TrustBoundary: string(descriptor.TrustBoundary),
		},
		Retrieval: document.RetrievalPolicyV1{LexicalLimit: 50, VectorLimit: 50},
	}
}

func createRangeFixture(
	t *testing.T, vault *docbank.Vault, virtualPath string, content []byte,
) docbank.PutReceipt {
	t.Helper()
	sum := sha256.Sum256(content)
	receipt, err := vault.Create(
		t.Context(), virtualPath, bytes.NewReader(content),
		docbank.CreateOptions{
			MediaType: "application/octet-stream",
			Expected: docbank.ContentIdentity{
				SHA256: hex.EncodeToString(sum[:]),
				Size:   int64(len(content)),
			},
		},
	)
	require.NoError(t, err)
	return receipt
}

func TestOpenVersionContentRangeRejectsInvalidSlices(t *testing.T) {
	t.Parallel()
	vault, err := docbank.New(t.Context(), docbank.Config{Root: t.TempDir()})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, vault.Close()) })
	receipt := createRangeFixture(
		t, vault, "/ranges/value.bin", []byte("0123456789"),
	)

	cases := []docbank.ContentRangeOptions{
		{Offset: -1, Length: 1},
		{Offset: 0, Length: 0},
		{Offset: 0, Length: -1},
		{Offset: 10, Length: 1},
		{Offset: 9, Length: 2},
		{Offset: math.MaxInt64, Length: math.MaxInt64},
	}
	for _, opts := range cases {
		_, err := vault.OpenVersionContentRange(t.Context(), receipt.Version.ID, opts)
		require.ErrorIs(t, err, docbank.ErrInvalidContentRange)
	}
}

func TestOpenVersionContentRangeMissingVersion(t *testing.T) {
	t.Parallel()
	vault, err := docbank.New(t.Context(), docbank.Config{Root: t.TempDir()})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, vault.Close()) })

	_, err = vault.OpenVersionContentRange(
		t.Context(), "00000000-0000-4000-8000-000000000000",
		docbank.ContentRangeOptions{Offset: 0, Length: 1},
	)
	require.ErrorIs(t, err, docbank.ErrNotFound)
}

func TestOpenVersionContentRangeRawLoose(t *testing.T) {
	t.Parallel()
	vault, err := docbank.New(t.Context(), docbank.Config{Root: t.TempDir()})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, vault.Close()) })
	receipt := createRangeFixture(
		t, vault, "/ranges/raw.bin", []byte("0123456789"),
	)

	got, err := vault.OpenVersionContentRange(
		t.Context(), receipt.Version.ID,
		docbank.ContentRangeOptions{Offset: 2, Length: 4},
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, got.Reader.Close()) })
	body, err := io.ReadAll(got.Reader)
	require.NoError(t, err)
	require.Equal(t, []byte("2345"), body)
	require.Equal(t, receipt.Version, got.Version)
	require.Equal(t, int64(2), got.Offset)
	require.Equal(t, int64(4), got.Length)
}

func TestOpenVersionContentRangeHistoricalVersion(t *testing.T) {
	t.Parallel()
	vault, err := docbank.New(t.Context(), docbank.Config{Root: t.TempDir()})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, vault.Close()) })
	path := "/ranges/history.bin"
	first := createRangeFixture(t, vault, path, []byte("abcdefghij"))
	_, err = vault.Put(
		t.Context(), path, bytes.NewReader([]byte("ABCDEFGHIJ")),
		docbank.PutOptions{MediaType: "application/octet-stream"},
	)
	require.NoError(t, err)

	got, err := vault.OpenVersionContentRange(
		t.Context(), first.Version.ID,
		docbank.ContentRangeOptions{Offset: 1, Length: 3},
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, got.Reader.Close()) })
	body, err := io.ReadAll(got.Reader)
	require.NoError(t, err)
	require.Equal(t, []byte("bcd"), body)
	require.Equal(t, first.Version.ID, got.Version.ID)
}

func TestOpenVersionContentRangeCompressedLoose(t *testing.T) {
	t.Parallel()
	vault, err := docbank.New(t.Context(), docbank.Config{
		Root: t.TempDir(),
		LooseCompression: docbank.LooseCompressionOptions{
			Enabled: true, MinBytes: 1, MinSavingsPercent: 0,
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, vault.Close()) })
	content := []byte(strings.Repeat("compressed logical range\n", 128))
	receipt := createRangeFixture(t, vault, "/ranges/compressed.bin", content)
	require.Equal(t, "loose", receipt.Physical.Kind)
	require.Equal(t, "zstd", receipt.Physical.Encoding)

	got, err := vault.OpenVersionContentRange(
		t.Context(), receipt.Version.ID,
		docbank.ContentRangeOptions{Offset: 11, Length: 17},
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, got.Reader.Close()) })
	body, err := io.ReadAll(got.Reader)
	require.NoError(t, err)
	require.Equal(t, content[11:28], body)
}

func TestOpenVersionContentRangePacked(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	vault, err := docbank.New(t.Context(), docbank.Config{Root: root})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, vault.Close()) })
	content := []byte("packed logical range content")
	receipt := createRangeFixture(t, vault, "/ranges/packed.bin", content)
	report, err := vault.Pack(t.Context(), docbank.PackOptions{})
	require.NoError(t, err)
	require.Equal(t, 1, report.BlobsPacked)
	require.NoFileExists(t, looseBlobPath(root, receipt.Computed.SHA256))

	got, err := vault.OpenVersionContentRange(
		t.Context(), receipt.Version.ID,
		docbank.ContentRangeOptions{Offset: 7, Length: 7},
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, got.Reader.Close()) })
	body, err := io.ReadAll(got.Reader)
	require.NoError(t, err)
	require.Equal(t, content[7:14], body)
}

func TestOpenVersionContentRangeUnavailable(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		corrupt func(*testing.T, string)
	}{
		{
			name: "missing authority",
			corrupt: func(t *testing.T, path string) {
				t.Helper()
				require.NoError(t, os.Remove(path))
			},
		},
		{
			name: "physical size mismatch",
			corrupt: func(t *testing.T, path string) {
				t.Helper()
				require.NoError(t, os.WriteFile(path, []byte("short"), 0o600))
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			vault, err := docbank.New(t.Context(), docbank.Config{Root: root})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, vault.Close()) })
			content := []byte("physical authority bytes")
			receipt := createRangeFixture(t, vault, "/ranges/unavailable.bin", content)
			test.corrupt(t, looseBlobPath(root, receipt.Computed.SHA256))

			_, err = vault.OpenVersionContentRange(
				t.Context(), receipt.Version.ID,
				docbank.ContentRangeOptions{Offset: 0, Length: 1},
			)
			require.ErrorIs(t, err, docbank.ErrContentUnavailable)
		})
	}
}

func TestOpenVersionContentRangeHoldsVaultLease(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		vault, err := docbank.New(t.Context(), docbank.Config{Root: t.TempDir()})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, vault.Close()) })
		receipt := createRangeFixture(t, vault, "/ranges/lease.bin", []byte("lease bytes"))
		opened, err := vault.OpenVersionContentRange(
			t.Context(), receipt.Version.ID,
			docbank.ContentRangeOptions{Offset: 0, Length: 1},
		)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, opened.Reader.Close()) })

		closeDone := make(chan error, 1)
		go func() { closeDone <- vault.Close() }()
		// Wait until Close is blocked; the open range holds its lifecycle lease.
		synctest.Wait()
		select {
		case err := <-closeDone:
			require.FailNow(t, "vault closed while a range held its lifecycle lease", "error: %v", err)
		default:
		}

		require.NoError(t, opened.Reader.Close())
		// Closing also drains workers and storage. The suite timeout bounds this wait.
		require.NoError(t, <-closeDone)
	})
}

func TestOpenVersionContentRangeClosedVault(t *testing.T) {
	t.Parallel()
	vault, err := docbank.New(t.Context(), docbank.Config{Root: t.TempDir()})
	require.NoError(t, err)
	receipt := createRangeFixture(t, vault, "/ranges/closed.bin", []byte("closed bytes"))
	require.NoError(t, vault.Close())

	_, err = vault.OpenVersionContentRange(
		t.Context(), receipt.Version.ID,
		docbank.ContentRangeOptions{Offset: 0, Length: 1},
	)
	require.ErrorIs(t, err, docbank.ErrClosed)
}

func TestEmbeddedPutRequiresCurrentRevision(t *testing.T) {
	t.Parallel()
	vault, err := docbank.New(t.Context(), docbank.Config{Root: t.TempDir()})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, vault.Close()) })

	created, err := vault.Put(
		t.Context(), "/external.txt", strings.NewReader("first\n"),
		docbank.PutOptions{MediaType: "text/plain"},
	)
	require.NoError(t, err)

	unchanged, err := vault.Put(
		t.Context(), "/external.txt", strings.NewReader("first\n"),
		docbank.PutOptions{MediaType: "text/plain", IfRevision: created.Node.Revision},
	)
	require.NoError(t, err)
	require.Equal(t, created.Version.ID, unchanged.Version.ID)
	require.Equal(t, created.Node.Revision, unchanged.Node.Revision)

	replaced, err := vault.Put(
		t.Context(), "/external.txt", strings.NewReader("second\n"),
		docbank.PutOptions{MediaType: "text/plain", IfRevision: created.Node.Revision},
	)
	require.NoError(t, err)
	require.NotEqual(t, created.Version.ID, replaced.Version.ID)

	_, err = vault.Put(
		t.Context(), "/external.txt", strings.NewReader("third\n"),
		docbank.PutOptions{MediaType: "text/plain", IfRevision: created.Node.Revision},
	)
	require.ErrorIs(t, err, docbank.ErrStaleRevision)

	current, err := vault.Stat(t.Context(), "/external.txt")
	require.NoError(t, err)
	require.Equal(t, replaced.Version.ID, current.CurrentVersionID)

	_, err = vault.Put(
		t.Context(), "/external.txt", strings.NewReader("invalid\n"),
		docbank.PutOptions{MediaType: "text/plain", IfRevision: -1},
	)
	require.Error(t, err)
}

func TestVaultMoveBatchExternalAPI(t *testing.T) {
	t.Parallel()
	vault, err := docbank.New(t.Context(), docbank.Config{Root: t.TempDir()})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, vault.Close()) })
	first, err := vault.Put(t.Context(), "/left/first.txt", strings.NewReader("first\n"), docbank.PutOptions{})
	require.NoError(t, err)
	second, err := vault.Put(t.Context(), "/right/second.txt", strings.NewReader("second\n"), docbank.PutOptions{})
	require.NoError(t, err)

	receipts, err := vault.BatchMove(t.Context(), []docbank.BatchMoveItem{
		{SourcePath: "/left/first.txt", DestinationPath: "/right/second.txt"},
		{NodeID: second.Node.ID, IfRevision: second.Node.Revision, DestinationPath: "/left/first.txt"},
	})
	require.NoError(t, err)
	require.Len(t, receipts, 2)
	require.Equal(t, first.Node.ID, receipts[0].Node.ID)
	require.Equal(t, "/left/first.txt", receipts[0].FromPath)
	require.Equal(t, "/right/second.txt", receipts[0].Path)
	require.Equal(t, second.Node.ID, receipts[1].Node.ID)
	require.Equal(t, "/left/first.txt", receipts[1].Path)
}

func TestTreeMutationErrorsAreClassifiableOutsidePackage(t *testing.T) {
	t.Parallel()
	vault, err := docbank.New(t.Context(), docbank.Config{Root: t.TempDir()})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, vault.Close()) })

	created, err := vault.Put(
		t.Context(), "/parent/child/document.txt", strings.NewReader("document\n"),
		docbank.PutOptions{},
	)
	require.NoError(t, err)

	_, err = vault.Restore(t.Context(), created.Node.ID, docbank.RevisionOptions{})
	require.ErrorIs(t, err, docbank.ErrNotTrashed)
	_, err = vault.TrashPath(t.Context(), "/", docbank.RevisionOptions{})
	require.ErrorIs(t, err, docbank.ErrIsRoot)
	_, err = vault.MovePath(
		t.Context(), "/parent/child/document.txt", "/parent/../document.txt",
		docbank.RevisionOptions{},
	)
	require.ErrorIs(t, err, docbank.ErrInvalidName)
	_, err = vault.MovePath(
		t.Context(), "/parent", "/parent/child/parent", docbank.RevisionOptions{},
	)
	require.ErrorIs(t, err, docbank.ErrCycle)
}

func TestOpenContentClassifiesPhysicalContentFailures(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		corrupt func(*testing.T, string)
	}{
		{
			name: "missing blob",
			corrupt: func(t *testing.T, path string) {
				t.Helper()
				require.NoError(t, os.Remove(path))
			},
		},
		{
			name: "physical size mismatch",
			corrupt: func(t *testing.T, path string) {
				t.Helper()
				require.NoError(t, os.WriteFile(path, []byte("short"), 0o600))
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			vault, err := docbank.New(t.Context(), docbank.Config{Root: root})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, vault.Close()) })

			receipt, err := vault.Put(
				t.Context(), "/notes/current.md", strings.NewReader("current bytes\n"), docbank.PutOptions{},
			)
			require.NoError(t, err)
			test.corrupt(t, looseBlobPath(root, receipt.Computed.SHA256))

			_, err = vault.OpenContent(t.Context(), "/notes/current.md")
			require.ErrorIs(t, err, docbank.ErrContentUnavailable)
		})
	}
}

func TestOpenVersionContentClassifiesPhysicalContentFailures(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		corrupt func(*testing.T, string)
	}{
		{
			name: "missing blob",
			corrupt: func(t *testing.T, path string) {
				t.Helper()
				require.NoError(t, os.Remove(path))
			},
		},
		{
			name: "physical size mismatch",
			corrupt: func(t *testing.T, path string) {
				t.Helper()
				require.NoError(t, os.WriteFile(path, []byte("short"), 0o600))
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			vault, err := docbank.New(t.Context(), docbank.Config{Root: root})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, vault.Close()) })

			first, err := vault.Put(
				t.Context(), "/notes/history.md", strings.NewReader("historical bytes\n"), docbank.PutOptions{},
			)
			require.NoError(t, err)
			_, err = vault.Put(
				t.Context(), "/notes/history.md", strings.NewReader("current bytes\n"), docbank.PutOptions{},
			)
			require.NoError(t, err)
			test.corrupt(t, looseBlobPath(root, first.Computed.SHA256))

			_, err = vault.OpenVersionContent(t.Context(), first.Version.ID)
			require.ErrorIs(t, err, docbank.ErrContentUnavailable)
		})
	}
}

func TestEnsureSourceMetadataClassifiesPhysicalContentFailures(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		corrupt func(*testing.T, string)
	}{
		{
			name: "missing blob",
			corrupt: func(t *testing.T, path string) {
				t.Helper()
				require.NoError(t, os.Remove(path))
			},
		},
		{
			name: "corrupt blob",
			corrupt: func(t *testing.T, path string) {
				t.Helper()
				require.NoError(t, os.WriteFile(path, []byte("corrupt"), 0o600))
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			vault, err := docbank.New(t.Context(), docbank.Config{Root: root})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, vault.Close()) })

			receipt := createRangeFixture(t, vault, "/source.bin", []byte("source metadata bytes"))
			test.corrupt(t, looseBlobPath(root, receipt.Computed.SHA256))

			_, err = vault.EnsureSourceMetadata(t.Context(), receipt.Version.ID)
			require.ErrorIs(t, err, docbank.ErrContentUnavailable)
		})
	}
}

func TestContentMetadataErrorsRemainDistinctFromPhysicalUnavailability(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	vault, err := docbank.New(t.Context(), docbank.Config{Root: root})
	require.NoError(t, err)

	receipt, err := vault.Put(
		t.Context(), "/notes/entry.md", strings.NewReader("entry\n"), docbank.PutOptions{},
	)
	require.NoError(t, err)

	_, err = vault.OpenContent(t.Context(), "/missing.md")
	require.ErrorIs(t, err, docbank.ErrNotFound)
	require.NotErrorIs(t, err, docbank.ErrContentUnavailable)

	_, err = vault.OpenContent(t.Context(), "/notes")
	require.ErrorIs(t, err, docbank.ErrNotFile)
	require.NotErrorIs(t, err, docbank.ErrContentUnavailable)

	_, err = vault.OpenVersionContent(t.Context(), "00000000-0000-4000-8000-000000000000")
	require.ErrorIs(t, err, docbank.ErrNotFound)
	require.NotErrorIs(t, err, docbank.ErrContentUnavailable)

	require.NoError(t, vault.Close())

	_, err = vault.OpenContent(t.Context(), "/notes/entry.md")
	require.ErrorIs(t, err, docbank.ErrClosed)
	require.NotErrorIs(t, err, docbank.ErrContentUnavailable)

	_, err = vault.OpenVersionContent(t.Context(), receipt.Version.ID)
	require.ErrorIs(t, err, docbank.ErrClosed)
	require.NotErrorIs(t, err, docbank.ErrContentUnavailable)
}

func looseBlobPath(root, hash string) string {
	return filepath.Join(root, "blobs", hash[:2], hash)
}

func TestEmbeddedProcessingSharesOnlyMatchingRenditionExecution(t *testing.T) {
	t.Parallel()
	for _, disclose := range []bool{false, true} {
		t.Run(strconv.FormatBool(disclose), func(t *testing.T) {
			provider, err := plaintext.New(plaintext.Profile{MaxDocumentBytes: 1 << 20})
			require.NoError(t, err)
			profile := embeddedProcessingProfile(t, provider.Descriptor())
			profile.Rendition.DiscloseFilename = disclose
			vault, err := docbank.New(t.Context(), docbank.Config{Root: t.TempDir(), Processing: docbank.ProcessingOptions{Profiles: map[string]docbank.ProcessingProfileConfig{"test": {Profile: profile, RenditionProvider: provider}}}})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, vault.Close()) })
			var jobs []docbank.ProcessingJob
			for _, name := range []string{"/first.txt", "/second.txt"} {
				receipt, err := vault.Put(t.Context(), name, strings.NewReader("identical synthetic document"), docbank.PutOptions{MediaType: "text/plain"})
				require.NoError(t, err)
				request := docbank.ProcessingPlanRequest{Selector: docbank.ProcessingSelector{NodeID: receipt.Node.ID, ContentVersionID: receipt.Version.ID, Profile: "test"}}
				plan, err := vault.PlanProcessing(t.Context(), request)
				require.NoError(t, err)
				job, err := vault.StartProcessing(t.Context(), docbank.StartProcessingRequest{PlanRequest: request, PlanFingerprint: plan.Fingerprint, Consent: true})
				require.NoError(t, err)
				jobs = append(jobs, job)
			}
			if disclose {
				require.NotEqual(t, jobs[0].RenditionJobID, jobs[1].RenditionJobID)
			} else {
				require.Equal(t, jobs[0].RenditionJobID, jobs[1].RenditionJobID)
			}
		})
	}
}

func TestEmbeddedProcessingRejectsMismatchedProviderBoundaries(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"rendition", "embedding"} {
		for _, boundary := range []string{"local_process", "hosted_provider", "unknown"} {
			t.Run(kind+"/"+boundary, func(t *testing.T) {
				rendition, err := plaintext.New(plaintext.Profile{MaxDocumentBytes: 1 << 20})
				require.NoError(t, err)
				profile := embeddedProcessingProfile(t, rendition.Descriptor())
				config := docbank.ProcessingProfileConfig{Profile: profile, RenditionProvider: rendition}
				if kind == "rendition" {
					config.Profile.Rendition.TrustBoundary = boundary
				} else {
					embedding := newSyntheticEmbeddingProvider(t)
					binding := syntheticEmbeddingBinding(embedding.Descriptor())
					binding.TrustBoundary = boundary
					config.Profile.Embeddings = []document.EmbeddingBindingV1{binding}
					config.EmbeddingProviders = map[string]document.EmbeddingProvider{"direct": embedding}
				}
				vault, err := docbank.New(t.Context(), docbank.Config{Root: t.TempDir(), Processing: docbank.ProcessingOptions{Profiles: map[string]docbank.ProcessingProfileConfig{"test": config}}})
				if vault != nil {
					t.Cleanup(func() { require.NoError(t, vault.Close()) })
				}
				if boundary == "local_process" {
					require.NoError(t, err)
				} else {
					require.Error(t, err, "configuration must reject a misleading processing boundary")
				}
			})
		}
	}
}

func TestEmbeddedProcessingStatusExcludesHistoricalChunkJobs(t *testing.T) {
	t.Parallel()
	for _, initialFailure := range []bool{false, true} {
		t.Run(strconv.FormatBool(initialFailure), func(t *testing.T) {
			rendition, err := plaintext.New(plaintext.Profile{MaxDocumentBytes: 1 << 20})
			require.NoError(t, err)
			embedding := newSyntheticEmbeddingProvider(t)
			if initialFailure {
				embedding.failure = errors.New("synthetic permanent provider failure")
			}
			profile := embeddedProcessingProfile(t, rendition.Descriptor())
			profile.Rendition.DiscloseFilename = true
			profile.Embeddings = []document.EmbeddingBindingV1{syntheticChunkEmbeddingBinding(embedding.descriptor)}
			vault, err := docbank.New(t.Context(), docbank.Config{Root: t.TempDir(), Processing: docbank.ProcessingOptions{Profiles: map[string]docbank.ProcessingProfileConfig{
				"test": {Profile: profile, RenditionProvider: rendition, EmbeddingProviders: map[string]document.EmbeddingProvider{"chunks": embedding}, Tokenizers: map[string]document.Tokenizer{"chunks": syntheticRuneTokenizer{}}, EmbeddingClassifiers: map[string]docbank.EmbeddingErrorClassifier{"chunks": func(error) (docbank.EmbeddingFailureClass, time.Duration) {
					return docbank.EmbeddingFailurePermanent, 0
				}}},
			}}})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, vault.Close()) })
			receipt, err := vault.Put(t.Context(), "/before.txt", strings.NewReader("synthetic chunk semantic needle"), docbank.PutOptions{MediaType: "text/plain"})
			require.NoError(t, err)
			request := docbank.ProcessingPlanRequest{Selector: docbank.ProcessingSelector{NodeID: receipt.Node.ID, ContentVersionID: receipt.Version.ID, Profile: "test"}}
			plan, err := vault.PlanProcessing(t.Context(), request)
			require.NoError(t, err)
			first, err := vault.StartProcessing(t.Context(), docbank.StartProcessingRequest{PlanRequest: request, PlanFingerprint: plan.Fingerprint, Consent: true})
			require.NoError(t, err)
			before, err := vault.ProcessingStatus(t.Context(), docbank.ProcessingStatusRequest{JobID: first.ID})
			require.NoError(t, err)
			if initialFailure {
				require.Equal(t, "failed", before.State)
			} else {
				require.Equal(t, "completed", before.State)
			}
			renamed, err := vault.MovePath(t.Context(), "/before.txt", "/after.txt", docbank.RevisionOptions{})
			require.NoError(t, err)
			require.Equal(t, receipt.Version.ID, renamed.Node.CurrentVersionID)
			embedding.failure = nil
			plan, err = vault.PlanProcessing(t.Context(), request)
			require.NoError(t, err)
			second, err := vault.StartProcessing(t.Context(), docbank.StartProcessingRequest{PlanRequest: request, PlanFingerprint: plan.Fingerprint, Consent: true})
			require.NoError(t, err)
			after, err := vault.ProcessingStatus(t.Context(), docbank.ProcessingStatusRequest{JobID: second.ID})
			require.NoError(t, err)
			require.NotEqual(t, first.RenditionJobID, second.RenditionJobID)
			require.NotEqual(t, first.EmbeddingJobIDs, second.EmbeddingJobIDs)
			report, err := vault.SearchDocuments(t.Context(), docbank.DocumentSearchRequest{Query: "needle", Mode: docbank.DocumentSearchSemantic, Profile: "test", BindingID: "chunks", Fence: docbank.DocumentSourceFence{VaultUID: vault.ID(), ContentVersionIDs: []string{receipt.Version.ID}}})
			require.NoError(t, err)
			require.Len(t, report.Results, 1, "the current embedding is published and searchable")
			require.Equal(t, second.EmbeddingJobIDs, after.EmbeddingJobIDs)
			require.Equal(t, "completed", after.State)
			require.Equal(t, 1, after.CompletedBindings)
			require.Empty(t, after.FailureCode)
		})
	}
}

func TestEmbeddedProcessingRejectsRenamedConsent(t *testing.T) {
	t.Parallel()
	for _, disclose := range []bool{false, true} {
		t.Run(strconv.FormatBool(disclose), func(t *testing.T) {
			base, err := plaintext.New(plaintext.Profile{MaxDocumentBytes: 1 << 20})
			require.NoError(t, err)
			provider := &waitingRenditionProvider{RenditionProvider: base, started: make(chan struct{}), release: make(chan struct{})}
			close(provider.release)
			profile := embeddedProcessingProfile(t, provider.Descriptor())
			profile.Rendition.DiscloseFilename = disclose
			vault, err := docbank.New(t.Context(), docbank.Config{Root: t.TempDir(), Processing: docbank.ProcessingOptions{Profiles: map[string]docbank.ProcessingProfileConfig{"test": {Profile: profile, RenditionProvider: provider}}}})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, vault.Close()) })
			receipt, err := vault.Put(t.Context(), "/before.txt", strings.NewReader("synthetic consent source"), docbank.PutOptions{MediaType: "text/plain"})
			require.NoError(t, err)
			request := docbank.ProcessingPlanRequest{Selector: docbank.ProcessingSelector{NodeID: receipt.Node.ID, ContentVersionID: receipt.Version.ID, Profile: "test"}}
			before, err := vault.PlanProcessing(t.Context(), request)
			require.NoError(t, err)
			_, err = vault.MovePath(t.Context(), "/before.txt", "/after.txt", docbank.RevisionOptions{})
			require.NoError(t, err)
			after, err := vault.PlanProcessing(t.Context(), request)
			require.NoError(t, err)
			require.Equal(t, disclose, before.Flow[0].DiscloseFilename)
			if disclose {
				require.Equal(t, "before.txt", before.Flow[0].Filename)
				require.Equal(t, "after.txt", after.Flow[0].Filename)
				require.Contains(t, before.DisclosedClasses, "filename")
				require.NotEqual(t, before.Fingerprint, after.Fingerprint)
				_, err = vault.StartProcessing(t.Context(), docbank.StartProcessingRequest{PlanRequest: request, PlanFingerprint: before.Fingerprint, Consent: true})
				require.ErrorIs(t, err, docbank.ErrProcessingPlanChanged)
				require.Zero(t, provider.calls.Load())
			} else {
				require.Empty(t, before.Flow[0].Filename)
				require.NotContains(t, before.DisclosedClasses, "filename")
				require.Equal(t, before.Fingerprint, after.Fingerprint)
			}
			_, err = vault.StartProcessing(t.Context(), docbank.StartProcessingRequest{PlanRequest: request, PlanFingerprint: after.Fingerprint, Consent: true})
			require.NoError(t, err)
			if disclose {
				require.Equal(t, []string{"after.txt"}, provider.filenames)
			} else {
				require.Equal(t, []string{""}, provider.filenames)
			}
		})
	}
}

func TestEmbeddedProcessingWaitsForBackupFreeze(t *testing.T) {
	t.Parallel()
	for _, rendition := range []bool{false, true} {
		t.Run(fmt.Sprintf("rendition=%t", rendition), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				embedding := newSyntheticEmbeddingProvider(t)
				profile := embeddedProcessingProfile(t, plaintextDescriptorForProfile(t))
				config := docbank.ProcessingProfileConfig{Profile: profile}
				if rendition {
					plain, err := plaintext.New(plaintext.Profile{MaxDocumentBytes: 1 << 20})
					require.NoError(t, err)
					config.RenditionProvider = plain
				} else {
					config.Profile.Rendition = nil
					config.Profile.RetentionDisclosure.RetainSanitizedMarkdown = false
					config.Profile.Embeddings = []document.EmbeddingBindingV1{syntheticEmbeddingBinding(embedding.descriptor)}
					config.EmbeddingProviders = map[string]document.EmbeddingProvider{"direct": embedding}
				}
				root := t.TempDir()
				vault, err := docbank.New(t.Context(), docbank.Config{Root: root, Processing: docbank.ProcessingOptions{Profiles: map[string]docbank.ProcessingProfileConfig{"test": config}}})
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, vault.Close()) })
				receipt, err := vault.Put(t.Context(), "/source.txt", strings.NewReader("synthetic freeze source"), docbank.PutOptions{MediaType: "text/plain"})
				require.NoError(t, err)
				request := docbank.ProcessingPlanRequest{Selector: docbank.ProcessingSelector{NodeID: receipt.Node.ID, ContentVersionID: receipt.Version.ID, Profile: "test"}}
				plan, err := vault.PlanProcessing(t.Context(), request)
				require.NoError(t, err)
				db, err := store.DefaultSQLiteDriver().Open(filepath.Join(root, "docbank.db"), docsqlite.OpenOptions{Access: docsqlite.ReadWriteExisting, TransactionMode: docsqlite.Deferred})
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, db.Close()) })
				repository, err := docbank.InitBackupRepository(filepath.Join(t.TempDir(), "backup"))
				require.NoError(t, err)
				held, releaseCh := make(chan struct{}), make(chan struct{})
				release := sync.OnceFunc(func() { close(releaseCh) })
				backupDone := make(chan struct{})
				var backupErr error
				go func() {
					defer close(backupDone)
					_, backupErr = vault.CreateBackup(t.Context(), repository, docbank.BackupOptions{Prepare: func(ctx context.Context) error {
						close(held)
						select {
						case <-releaseCh:
							return nil
						case <-ctx.Done():
							return ctx.Err()
						}
					}})
				}()
				t.Cleanup(func() { release(); <-backupDone })
				select {
				case <-held:
				case <-backupDone:
					t.Fatalf("backup returned before freeze: %v", backupErr)
				}
				done := make(chan struct{})
				var runErr error
				go func() {
					defer close(done)
					_, runErr = vault.StartProcessing(t.Context(), docbank.StartProcessingRequest{PlanRequest: request, PlanFingerprint: plan.Fingerprint, Consent: true})
				}()
				t.Cleanup(func() { release(); <-done })
				// Let processing and the workers run on fake time until all wait.
				time.Sleep(time.Second)
				synctest.Wait()
				var grants, jobs int
				require.NoError(t, db.QueryRowContext(t.Context(), "SELECT (SELECT COUNT(*) FROM processing_consent_grants),(SELECT COUNT(*) FROM rendition_jobs)+(SELECT COUNT(*) FROM embedding_jobs)").Scan(&grants, &jobs))
				require.Zero(t, grants, "processing writes must wait for the backup freeze to end")
				require.Zero(t, jobs, "processing writes must wait for the backup freeze to end")
				select {
				case <-done:
					t.Fatalf("worker finished while backup freeze held: %v", runErr)
				default:
				}
				release()
				<-backupDone
				<-done
				require.NoError(t, backupErr)
				require.NoError(t, runErr)
				if !rendition {
					require.Equal(t, int32(1), embedding.calls.Load())
				}
			})
		})
	}
}

func TestEmbeddedCoverageTracksCurrentSourceVersions(t *testing.T) {
	t.Parallel()
	for _, embeddings := range []bool{false, true} {
		for _, mutation := range []string{"unchanged", "replace", "trash", "delete"} {
			t.Run(fmt.Sprintf("embeddings=%t/%s", embeddings, mutation), func(t *testing.T) {
				ctx := t.Context()
				plain, err := plaintext.New(plaintext.Profile{MaxDocumentBytes: 1 << 20})
				require.NoError(t, err)
				config := docbank.ProcessingProfileConfig{Profile: embeddedProcessingProfile(t, plain.Descriptor()), RenditionProvider: plain}
				if embeddings {
					provider := newSyntheticEmbeddingProvider(t)
					config.Profile.Embeddings = []document.EmbeddingBindingV1{syntheticEmbeddingBinding(provider.descriptor)}
					config.EmbeddingProviders = map[string]document.EmbeddingProvider{"direct": provider}
				}
				vault, err := docbank.New(ctx, docbank.Config{Root: t.TempDir(), Processing: docbank.ProcessingOptions{Profiles: map[string]docbank.ProcessingProfileConfig{"test": config}}})
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, vault.Close()) })
				versions := make([]string, 0, 2)
				for _, path := range []string{"/source.txt", "/current.txt"} {
					receipt, err := vault.Put(ctx, path, strings.NewReader("synthetic coverage needle"), docbank.PutOptions{MediaType: "text/plain"})
					require.NoError(t, err)
					versions = append(versions, receipt.Version.ID)
					request := docbank.ProcessingPlanRequest{Selector: docbank.ProcessingSelector{NodeID: receipt.Node.ID, ContentVersionID: receipt.Version.ID, Profile: "test"}}
					plan, err := vault.PlanProcessing(ctx, request)
					require.NoError(t, err)
					_, err = vault.StartProcessing(ctx, docbank.StartProcessingRequest{PlanRequest: request, PlanFingerprint: plan.Fingerprint, Consent: true})
					require.NoError(t, err)
				}
				switch mutation {
				case "replace":
					_, err = vault.Put(ctx, "/source.txt", strings.NewReader("synthetic replacement"), docbank.PutOptions{MediaType: "text/plain"})
				case "trash", "delete":
					_, err = vault.TrashPath(ctx, "/source.txt", docbank.RevisionOptions{})
				}
				require.NoError(t, err)
				if mutation == "delete" {
					_, err = vault.EmptyTrash(ctx, docbank.TrashEmptyOptions{MaxRoots: 1})
					require.NoError(t, err)
				}
				for _, ids := range [][]string{versions[:1], versions} {
					fence := docbank.DocumentSourceFence{VaultUID: vault.ID(), ContentVersionIDs: ids}
					coverage, err := vault.DocumentCoverage(ctx, docbank.CoverageRequest{Profile: "test", Fence: fence})
					require.NoError(t, err)
					stale, state := 0, "complete"
					if mutation != "unchanged" {
						stale, state = 1, "partial"
					}
					require.Equal(t, state, coverage.State)
					classes := append([]docbank.CoverageClass{coverage.Renditions}, coverage.Embeddings...)
					for _, class := range classes {
						require.Equal(t, len(ids), class.Total, class.Name)
						require.Equal(t, stale, class.Stale, class.Name)
						require.Equal(t, len(ids)-stale, class.Complete, class.Name)
						require.Zero(t, class.Unavailable, class.Name)
						require.Zero(t, class.Ineligible, class.Name)
						classState := state
						if stale == len(ids) {
							classState = "stale"
						}
						require.Equal(t, classState, class.State, class.Name)
					}
					result, err := vault.SearchDocuments(ctx, docbank.DocumentSearchRequest{Query: "needle", Mode: docbank.DocumentSearchLexical, Profile: "test", Fence: fence})
					require.NoError(t, err)
					require.Len(t, result.Results, len(ids)-stale)
				}
			})
		}
	}
}

func TestEmbeddedSearchContentFirst(t *testing.T) {
	t.Parallel()
	provider, err := plaintext.New(plaintext.Profile{MaxDocumentBytes: 1 << 20})
	require.NoError(t, err)
	profile := embeddedProcessingProfile(t, provider.Descriptor())
	profile.Retrieval.LexicalLimit = 1
	vault, err := docbank.New(t.Context(), docbank.Config{Root: t.TempDir(), Processing: docbank.ProcessingOptions{Profiles: map[string]docbank.ProcessingProfileConfig{
		"private": {Profile: profile, RenditionProvider: provider},
	}}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, vault.Close()) })
	var ids []string
	for _, name := range []string{"mercury-a.txt", "mercury-b.txt"} {
		receipt, err := vault.Put(t.Context(), "/"+name, strings.NewReader("unrelated synthetic text "+name), docbank.PutOptions{MediaType: "text/plain"})
		require.NoError(t, err)
		ids = append(ids, receipt.Version.ID)
	}
	receipt, err := vault.Put(t.Context(), "/mercury-recording.txt", strings.NewReader("mercury retained embedded evidence"), docbank.PutOptions{MediaType: "text/plain"})
	require.NoError(t, err)
	ids = append(ids, receipt.Version.ID)
	selector := docbank.ProcessingSelector{NodeID: receipt.Node.ID, ContentVersionID: receipt.Version.ID, Profile: "private"}
	plan, err := vault.PlanProcessing(t.Context(), docbank.ProcessingPlanRequest{Selector: selector})
	require.NoError(t, err)
	_, err = vault.StartProcessing(t.Context(), docbank.StartProcessingRequest{PlanRequest: docbank.ProcessingPlanRequest{Selector: selector}, PlanFingerprint: plan.Fingerprint, Consent: true})
	require.NoError(t, err)
	request := docbank.DocumentSearchRequest{Query: "mercury", Mode: docbank.DocumentSearchLexical, Limit: 1, Profile: "private", Fence: docbank.DocumentSourceFence{VaultUID: vault.ID(), ContentVersionIDs: ids}}
	control, err := vault.SearchDocuments(t.Context(), request)
	require.NoError(t, err)
	require.Len(t, control.Results, 1)
	require.Equal(t, "node_name", control.Results[0].Evidence[0].Kind)
	require.Nil(t, control.MediaSelections)
	for _, tc := range []struct {
		name    string
		sources []docbank.DocumentMediaSourceSelector
		invalid bool
		mode    docbank.DocumentSearchMode
	}{
		{"empty", []docbank.DocumentMediaSourceSelector{}, true, docbank.DocumentSearchLexical},
		{"empty_source_id", []docbank.DocumentMediaSourceSelector{{SourceVersionID: "unknown", ContentVersionID: ids[0]}}, true, docbank.DocumentSearchLexical},
		{"supplied_input_count", []docbank.DocumentMediaSourceSelector{{SourceID: "unknown", SourceVersionID: "unknown", ContentVersionID: ids[0], SuppliedInputIDs: slices.Repeat([]string{strings.Repeat("a", 64)}, 65)}}, true, docbank.DocumentSearchLexical},
		{"invalid_utf8_source_version", []docbank.DocumentMediaSourceSelector{{SourceID: "unknown", SourceVersionID: "\xff", ContentVersionID: ids[0]}}, true, docbank.DocumentSearchLexical},
		{"selected", []docbank.DocumentMediaSourceSelector{{SourceID: "unknown", SourceVersionID: "unknown", ContentVersionID: ids[0]}}, false, docbank.DocumentSearchLexical},
	} {
		t.Run(tc.name, func(t *testing.T) {
			selected := request
			selected.MediaSources = tc.sources
			selected.Mode = tc.mode
			report, err := vault.SearchDocuments(t.Context(), selected)
			if tc.invalid {
				require.ErrorIs(t, err, docbank.ErrMediaSearchInvalid)
			} else {
				require.NoError(t, err)
				require.True(t, report.MediaSourceSelection)
				require.NotNil(t, report.MediaSelections)
				require.Empty(t, report.MediaSelections)
				encoded, err := json.Marshal(report)
				require.NoError(t, err)
				require.Contains(t, string(encoded), `"media_selections":[]`)
			}
			require.Empty(t, report.Results, "explicit selection never returns ordinary filename hits")
		})
	}

	for _, mode := range []docbank.DocumentSearchMode{docbank.DocumentSearchSemantic, docbank.DocumentSearchHybrid} {
		t.Run(string(mode)+"_without_embeddings", func(t *testing.T) {
			selected := request
			selected.Mode = mode
			selected.MediaSources = []docbank.DocumentMediaSourceSelector{{SourceID: "unknown", SourceVersionID: "unknown", ContentVersionID: ids[0]}}
			report, err := vault.SearchDocuments(t.Context(), selected)
			require.NoError(t, err)
			require.Equal(t, mode, report.RequestedMode)
			require.Equal(t, docbank.DocumentSearchLexical, report.ActualMode)
			require.Contains(t, report.Degradations, "semantic_unavailable")
			require.Empty(t, report.Results)
			selected.BindingID = "missing"
			_, err = vault.SearchDocuments(t.Context(), selected)
			require.ErrorIs(t, err, docbank.ErrNotFound)
		})
	}
	invalidMode := request
	invalidMode.Mode = "invalid"
	invalidMode.MediaSources = []docbank.DocumentMediaSourceSelector{{SourceID: "unknown", SourceVersionID: "unknown", ContentVersionID: ids[0]}}
	_, err = vault.SearchDocuments(t.Context(), invalidMode)
	require.ErrorContains(t, err, "unsupported document search mode")

	request.ContentFirst = true
	report, err := vault.SearchDocuments(t.Context(), request)
	require.NoError(t, err)
	require.Len(t, report.Results, 1)
	require.Equal(t, receipt.Version.ID, report.Results[0].ContentVersionID)
	require.Equal(t, "rendition_segment", report.Results[0].Evidence[0].Kind)
	require.Contains(t, report.Results[0].Excerpt, "mercury retained embedded evidence")
}
