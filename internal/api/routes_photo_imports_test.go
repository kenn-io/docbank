package api_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json/v2"
	"image/color"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/ingest"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/query"
	"go.kenn.io/docbank/internal/store"
)

func TestPhotoImportRoutes(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(root, "capture.JPG"), []byte("photo"), 0o600))
		ts, _ := newBubbleTestServer(t, func(d *api.Deps) {
			d.Jobs = jobs.New(t.Context(), nil)
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 30*time.Second)
				defer cancel()
				require.NoError(t, d.Jobs.Shutdown(ctx))
			})
		})
		body, err := json.Marshal(api.PhotoImportStartRequest{SourceRoot: root, Destination: "/photos"})
		require.NoError(t, err)
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL+"/api/v1/photos/imports", bytes.NewReader(body))
		require.NoError(t, err)
		request.Header.Set("Content-Type", "application/json")
		response, err := ts.Client().Do(request)
		require.NoError(t, err)
		defer func() { _ = response.Body.Close() }()
		require.Equal(t, http.StatusAccepted, response.StatusCode)
		var started api.StorageOperation
		require.NoError(t, json.UnmarshalRead(response.Body, &started))
		require.NotEmpty(t, started.ID)
		assert.Equal(t, processingstore.StorageOperationKindPhotoImport, started.Kind)
		assert.Equal(t, "queued", started.State)

		// The import runs as a supervisor job that first waits for the source
		// files to settle. Advance fake time past that interval; Wait then
		// returns once the job has finished or is durably blocked.
		time.Sleep(ingest.DefaultPhotoImportSettleInterval)
		synctest.Wait()
		jobResponse, text := get(t, ts, "/api/v1/jobs/"+started.ID, nil)
		require.Equal(t, http.StatusOK, jobResponse.StatusCode, text)
		var latest api.StorageOperation
		require.NoError(t, json.Unmarshal([]byte(text), &latest))
		require.NotEmpty(t, latest.FinishedAt, "photo import did not finish: %+v", latest)
		assert.Equal(t, "completed", latest.State)
		assert.Equal(t, int64(1), latest.CompletedObjects)
		receiptJSON, receiptErr := json.Marshal(latest.Receipt)
		require.NoError(t, receiptErr)
		var receipt photostore.PhotoImportReceipt
		require.NoError(t, json.Unmarshal(receiptJSON, &receipt))
		assert.Equal(t, int64(1), receipt.Added)

		for _, test := range []struct{ source, message string }{
			{"relative", "absolute daemon-host path"},
			{filepath.Join(root, "missing"), "not an existing daemon-host folder"},
			{filepath.Join(root, "capture.JPG"), "not an existing daemon-host folder"},
		} {
			response, text := do(t, ts, http.MethodPost, "/api/v1/photos/imports", nil,
				api.PhotoImportStartRequest{SourceRoot: test.source, Destination: "/photos"})
			assert.Equal(t, http.StatusUnprocessableEntity, response.StatusCode, text)
			assert.Contains(t, text, test.message)
		}
	})
}

func TestPhotoImportCancelThroughJobs(t *testing.T) {
	t.Parallel()
	ts, catalog := newTestServer(t, nil)
	operation, err := catalog.CreateLocalOperation(t.Context(), processingstore.StorageOperationKindPhotoImport,
		`{"source_root":"/private/camera","destination":"/photos"}`)
	require.NoError(t, err)
	response, body := do(t, ts, http.MethodPost, "/api/v1/jobs/"+operation.ID+"/cancel", nil, nil)
	require.Equal(t, http.StatusOK, response.StatusCode, body)
	var cancelled api.StorageOperation
	require.NoError(t, json.Unmarshal([]byte(body), &cancelled))
	assert.True(t, cancelled.CancelRequested)
	assert.Equal(t, "queued", cancelled.State)

	response, body = do(t, ts, http.MethodGet, "/api/v1/jobs", nil, nil)
	require.Equal(t, http.StatusOK, response.StatusCode, body)
	var jobs api.JobList
	require.NoError(t, json.Unmarshal([]byte(body), &jobs))
	require.Len(t, jobs.Items, 1)
	assert.Equal(t, api.Job{Name: "storage:" + operation.ID, Lane: "photo_import", Status: "queued",
		Controllable: true, Concurrency: 1, ControlRevision: 1,
		StartedAt: operation.CreatedAt.Format(time.RFC3339Nano), OperationID: operation.ID,
		Kind: processingstore.StorageOperationKindPhotoImport, CanCancel: true, CancelRequested: true}, jobs.Items[0])
	assert.NotContains(t, body, "private")

	require.NoError(t, catalog.FinishStorageOperation(t.Context(), operation.ID, store.StorageOperationCancelled, "{}", "", time.Time{}))
	response, body = do(t, ts, http.MethodPost, "/api/v1/jobs/"+operation.ID+"/cancel", nil, nil)
	assert.Equal(t, http.StatusConflict, response.StatusCode, body)
}

func TestPhotoImportJobsReceiptRedactsBrowserSession(t *testing.T) {
	t.Parallel()
	ts, catalog := newTestServer(t, nil)
	source := filepath.Join(t.TempDir(), "camera")
	request, err := json.Marshal(photostore.PhotoImportRequest{SourceRoot: source, Destination: "/photos"})
	require.NoError(t, err)
	receipt, err := json.Marshal(photostore.PhotoImportReceipt{Ambiguous: 1, Ambiguities: []photostore.PhotoImportAmbiguity{{
		Reason: photostore.PhotoImportMultipleRAW, Files: []photostore.PhotoImportAmbiguousFile{{
			SourcePath: filepath.Join(source, "private.ARW"), NodeID: 7, Role: photostore.PhotoRoleRAW,
			AssetID: "00000000-0000-4000-8000-000000000001",
		}},
	}}})
	require.NoError(t, err)
	running, err := catalog.CreateLocalOperation(t.Context(), processingstore.StorageOperationKindPhotoImport, string(request))
	require.NoError(t, err)
	_, err = catalog.ClaimStorageOperation(t.Context(), running.ID)
	require.NoError(t, err)
	require.NoError(t, catalog.AdvanceStorageOperation(t.Context(), running.ID, "", 0, 0, 0, string(receipt)))
	failed, err := catalog.CreateLocalOperation(t.Context(), processingstore.StorageOperationKindPhotoImport, string(request))
	require.NoError(t, err)
	_, err = catalog.ClaimStorageOperation(t.Context(), failed.ID)
	require.NoError(t, err)
	require.NoError(t, catalog.FinishStorageOperation(t.Context(), failed.ID, store.StorageOperationFailed, string(receipt), "private error", time.Time{}))

	response, body := do(t, ts, http.MethodGet, "/api/v1/jobs/"+failed.ID, nil, nil)
	require.Equal(t, http.StatusOK, response.StatusCode, body)
	var operator api.StorageOperation
	require.NoError(t, json.Unmarshal([]byte(body), &operator))
	receiptJSON, err := json.Marshal(operator.Receipt)
	require.NoError(t, err)
	var operatorReceipt photostore.PhotoImportReceipt
	require.NoError(t, json.Unmarshal(receiptJSON, &operatorReceipt))
	require.Len(t, operatorReceipt.Ambiguities, 1)
	assert.Equal(t, int64(7), operatorReceipt.Ambiguities[0].Files[0].NodeID)
	assert.Contains(t, body, "private.ARW")
	assert.Contains(t, body, "private error")

	browser := map[string]string{"X-Api-Key": "", api.WebSessionHeader: issueWebSession(t, ts)}
	response, body = do(t, ts, http.MethodGet, "/api/v1/jobs", browser, nil)
	require.Equal(t, http.StatusOK, response.StatusCode, body)
	assert.NotContains(t, body, "private")
	response, body = do(t, ts, http.MethodGet, "/api/v1/jobs/"+failed.ID, browser, nil)
	assert.Equal(t, http.StatusForbidden, response.StatusCode, body)
	response, body = do(t, ts, http.MethodPost, "/api/v1/jobs/"+running.ID+"/cancel?force=1", browser, nil)
	assert.Equal(t, http.StatusForbidden, response.StatusCode, body)
	response, body = do(t, ts, http.MethodPost, "/api/v1/jobs/not-a-uuid/cancel", browser, nil)
	assert.Equal(t, http.StatusForbidden, response.StatusCode, body)

	response, body = do(t, ts, http.MethodPost, "/api/v1/jobs/"+running.ID+"/cancel", browser, nil)
	require.Equal(t, http.StatusOK, response.StatusCode, body)
	var cancelled api.StorageOperation
	require.NoError(t, json.Unmarshal([]byte(body), &cancelled))
	assert.True(t, cancelled.CancelRequested)
	assert.Nil(t, cancelled.Receipt)
	assert.NotContains(t, body, "private")

	response, body = do(t, ts, http.MethodPost, "/api/v1/photos/imports", browser,
		api.PhotoImportStartRequest{SourceRoot: source, Destination: "/photos"})
	assert.Equal(t, http.StatusForbidden, response.StatusCode, body)
}

func TestPhotoImportGate(t *testing.T) {
	t.Parallel()
	_, catalog := newTestServer(t, nil)
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "IMG.ARW"), []byte("raw"), 0o600))
	gate := api.NewOperationGate()
	runner := api.NewPhotoImportRunner(api.Deps{Store: catalog.Store, Blobs: catalog.Blobs, Gate: gate})
	require.NotNil(t, runner.Options.Mutate)
	mutate := runner.Options.Mutate
	request, err := json.Marshal(photostore.PhotoImportRequest{SourceRoot: root, Destination: "/photos"})
	require.NoError(t, err)
	operation, err := catalog.CreateLocalOperation(t.Context(), processingstore.StorageOperationKindPhotoImport, string(request))
	require.NoError(t, err)
	entered := make(chan struct{})
	release := make(chan struct{})
	maintenanceDone := make(chan error, 1)
	go func() {
		maintenanceDone <- gate.MaintainContext(t.Context(), func() error {
			close(entered)
			<-release
			return nil
		})
	}()
	<-entered
	ctx, cancel := context.WithCancel(t.Context())
	attempted := make(chan struct{})
	mutationDone := make(chan error, 1)
	mutationEntered := false
	runner.Options.Mutate = func(ctx context.Context, fn func() error) error {
		close(attempted)
		return mutate(ctx, func() error {
			mutationEntered = true
			return fn()
		})
	}
	go func() {
		mutationDone <- runner.Run(ctx, operation.ID)
	}()
	<-attempted
	var before bytes.Buffer
	require.NoError(t, catalog.ExportMetadata(t.Context(), &before))
	assert.NotContains(t, before.String(), "IMG.ARW")
	cancel()
	var runErr error
	select {
	case runErr = <-mutationDone:
	case <-time.After(30 * time.Second):
		close(release)
		t.Fatal("photo import did not cancel while maintenance held the gate")
	}
	assert.False(t, mutationEntered)
	close(release)
	require.ErrorIs(t, runErr, context.Canceled)
	require.NoError(t, <-maintenanceDone)
	_, err = catalog.NodeByPath(t.Context(), "/photos/IMG.ARW")
	require.ErrorIs(t, err, corestore.ErrNotFound)

	groupReady := make(chan struct{})
	continueGroup := make(chan struct{})
	operation, err = catalog.CreateLocalOperation(t.Context(), processingstore.StorageOperationKindPhotoImport, string(request))
	require.NoError(t, err)
	completed := make(chan error, 1)
	calls := 0
	runner.Options.Mutate = func(ctx context.Context, fn func() error) error {
		calls++
		return mutate(ctx, func() error {
			if calls == 2 {
				close(groupReady)
				<-continueGroup
			}
			return fn()
		})
	}
	go func() {
		completed <- runner.Run(t.Context(), operation.ID)
	}()
	<-groupReady
	var captured bytes.Buffer
	var finishedErr error
	require.NoError(t, gate.CaptureContext(t.Context(), func() error {
		if err := catalog.ExportMetadata(t.Context(), &captured); err != nil {
			return err
		}
		close(continueGroup)
		finishedErr = <-completed
		return nil
	}))
	assert.NotContains(t, captured.String(), "IMG.ARW")
	require.NoError(t, finishedErr)
	finished, err := catalog.StorageOperation(t.Context(), operation.ID)
	require.NoError(t, err)
	var receipt photostore.PhotoImportReceipt
	require.NoError(t, json.Unmarshal([]byte(finished.ReceiptJSON), &receipt))
	assert.Equal(t, int64(1), receipt.Added)
	var after bytes.Buffer
	require.NoError(t, catalog.ExportMetadata(t.Context(), &after))
	assert.Contains(t, after.String(), "IMG.ARW")
}

func syntheticExifTIFF(makeName, modelName, dateTimeOriginal, bodySerial string) []byte {
	type entry struct {
		tag   uint16
		kind  uint16
		value []byte
	}
	ascii := func(tag uint16, s string) entry {
		return entry{tag: tag, kind: 2, value: append([]byte(s), 0)}
	}
	var rootEntries, exifEntries []entry
	if makeName != "" {
		rootEntries = append(rootEntries, ascii(0x010f, makeName))
	}
	if modelName != "" {
		rootEntries = append(rootEntries, ascii(0x0110, modelName))
	}
	if dateTimeOriginal != "" {
		exifEntries = append(exifEntries, ascii(0x9003, dateTimeOriginal))
	}
	if bodySerial != "" {
		exifEntries = append(exifEntries, ascii(0xa431, bodySerial))
	}
	buf := []byte{'I', 'I', 42, 0, 8, 0, 0, 0}
	rootCount := len(rootEntries)
	if len(exifEntries) > 0 {
		rootCount++
	}
	var rootExtra []byte
	rootDataOffset := 8 + 2 + rootCount*12 + 4
	buf = binary.LittleEndian.AppendUint16(buf, uint16(rootCount))
	for _, e := range rootEntries {
		buf = binary.LittleEndian.AppendUint16(buf, e.tag)
		buf = binary.LittleEndian.AppendUint16(buf, e.kind)
		buf = binary.LittleEndian.AppendUint32(buf, uint32(len(e.value)))
		if len(e.value) <= 4 {
			var inline [4]byte
			copy(inline[:], e.value)
			buf = append(buf, inline[:]...)
		} else {
			buf = binary.LittleEndian.AppendUint32(buf, uint32(rootDataOffset+len(rootExtra)))
			rootExtra = append(rootExtra, e.value...)
		}
	}
	exifIFDOffset := rootDataOffset + len(rootExtra)
	if len(exifEntries) > 0 {
		buf = binary.LittleEndian.AppendUint16(buf, 0x8769)
		buf = binary.LittleEndian.AppendUint16(buf, 4)
		buf = binary.LittleEndian.AppendUint32(buf, 1)
		buf = binary.LittleEndian.AppendUint32(buf, uint32(exifIFDOffset))
	}
	buf = binary.LittleEndian.AppendUint32(buf, 0) // next IFD
	buf = append(buf, rootExtra...)
	if len(exifEntries) > 0 {
		var exifExtra []byte
		exifDataOffset := exifIFDOffset + 2 + len(exifEntries)*12 + 4
		buf = binary.LittleEndian.AppendUint16(buf, uint16(len(exifEntries)))
		for _, e := range exifEntries {
			buf = binary.LittleEndian.AppendUint16(buf, e.tag)
			buf = binary.LittleEndian.AppendUint16(buf, e.kind)
			buf = binary.LittleEndian.AppendUint32(buf, uint32(len(e.value)))
			if len(e.value) <= 4 {
				var inline [4]byte
				copy(inline[:], e.value)
				buf = append(buf, inline[:]...)
			} else {
				buf = binary.LittleEndian.AppendUint32(buf, uint32(exifDataOffset+len(exifExtra)))
				exifExtra = append(exifExtra, e.value...)
			}
		}
		buf = binary.LittleEndian.AppendUint32(buf, 0)
		buf = append(buf, exifExtra...)
	}
	return buf
}

func syntheticExifJPEG(c color.Color, makeName, modelName, dateTimeOriginal, bodySerial string) []byte {
	tiff := syntheticExifTIFF(makeName, modelName, dateTimeOriginal, bodySerial)
	payload := append([]byte("Exif\x00\x00"), tiff...)
	header := []byte{0xff, 0xe1, 0, 0}
	binary.BigEndian.PutUint16(header[2:], uint16(len(payload)+2))
	base := mediatest.JPEG(16, 16, c)
	return append(append(append(append([]byte{}, base[:2]...), header...), payload...), base[2:]...)
}

func TestPhotoImportReusedMemoryCardEndToEnd(t *testing.T) {
	t.Parallel()
	_, catalog := newTestServer(t, nil)
	ctx := t.Context()
	card := filepath.Join(t.TempDir(), "DCIM", "100CANON")
	require.NoError(t, os.MkdirAll(card, 0o750))
	runner := api.NewPhotoImportRunner(api.Deps{Store: catalog.Store, Blobs: catalog.Blobs})
	runner.Options.SettleInterval = 0

	runImport := func() photostore.PhotoImportReceipt {
		t.Helper()
		request, err := json.Marshal(photostore.PhotoImportRequest{SourceRoot: card, Destination: "/photos"})
		require.NoError(t, err)
		op, err := catalog.CreateLocalOperation(ctx, processingstore.StorageOperationKindPhotoImport, string(request))
		require.NoError(t, err)
		require.NoError(t, runner.Run(ctx, op.ID))
		finished, err := catalog.StorageOperation(ctx, op.ID)
		require.NoError(t, err)
		require.Equal(t, store.StorageOperationCompleted, finished.State, finished.Error)
		var receipt photostore.PhotoImportReceipt
		require.NoError(t, json.Unmarshal([]byte(finished.ReceiptJSON), &receipt))
		return receipt
	}

	jpgPath := filepath.Join(card, "IMG_0001.JPG")
	arwPath := filepath.Join(card, "IMG_0001.ARW")
	xmpPath := filepath.Join(card, "IMG_0001.XMP")

	// Card 1: import paired RAW + JPEG + XMP (without running background source-metadata backfill).
	card1JPG := syntheticExifJPEG(color.RGBA{R: 200, A: 255}, "Canon", "Canon EOS R5", "2025:01:10 09:00:00", "BODY-1")
	card1ARW := syntheticExifTIFF("Canon", "Canon EOS R5", "2025:01:10 09:00:00", "BODY-1")
	card1XMP := []byte(`<x:xmpmeta xmlns:x="adobe:ns:meta/"><rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#"><rdf:Description xmlns:xmp="http://ns.adobe.com/xap/1.0/" xmp:Rating="4"/></rdf:RDF></x:xmpmeta>`)
	require.NoError(t, os.WriteFile(jpgPath, card1JPG, 0o600))
	require.NoError(t, os.WriteFile(arwPath, card1ARW, 0o600))
	require.NoError(t, os.WriteFile(xmpPath, card1XMP, 0o600))
	receipt := runImport()
	assert.Equal(t, int64(1), receipt.Added)
	assert.Zero(t, receipt.Ambiguous)

	firstJPGNode, err := catalog.NodeByPath(ctx, "/photos/IMG_0001.JPG")
	require.NoError(t, err)
	firstXMPNode, err := catalog.NodeByPath(ctx, "/photos/IMG_0001.XMP")
	require.NoError(t, err)
	firstAsset, err := catalog.PhotoAssetForNode(ctx, firstJPGNode.ID)
	require.NoError(t, err)
	require.Len(t, firstAsset.Files, 3)

	// Re-importing identical bytes skips.
	receipt = runImport()
	assert.Zero(t, receipt.Added)
	assert.Equal(t, int64(1), receipt.Skipped)

	// Editing Card 1's JPEG in place (different pixels, same capture time and camera) creates a new version even before metadata backfill.
	card1EditedJPG := syntheticExifJPEG(color.RGBA{R: 180, G: 40, A: 255}, "Canon", "Canon EOS R5", "2025:01:10 09:00:00", "BODY-1")
	require.NotEqual(t, card1JPG, card1EditedJPG)
	require.NoError(t, os.WriteFile(jpgPath, card1EditedJPG, 0o600))
	receipt = runImport()
	assert.Equal(t, int64(1), receipt.Added)
	assert.Zero(t, receipt.Ambiguous)
	updatedFirstJPG, err := catalog.NodeByID(ctx, firstJPGNode.ID)
	require.NoError(t, err)
	assert.NotEqual(t, firstJPGNode.BlobHash, updatedFirstJPG.BlobHash)
	_, firstJPGVersions, err := catalog.ContentVersions(ctx, firstJPGNode.ID, 10, 0)
	require.NoError(t, err)
	assert.Equal(t, 2, firstJPGVersions)

	// Format card and shoot a new picture at the exact same IMG_0001.* paths (different capture time, same camera).
	card2JPG := syntheticExifJPEG(color.RGBA{G: 200, A: 255}, "Canon", "Canon EOS R5", "2025:02:15 14:30:00", "BODY-1")
	card2ARW := syntheticExifTIFF("Canon", "Canon EOS R5", "2025:02:15 14:30:00", "BODY-1")
	card2XMP := []byte(`<x:xmpmeta xmlns:x="adobe:ns:meta/"><rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#"><rdf:Description xmlns:xmp="http://ns.adobe.com/xap/1.0/" xmp:Rating="5"/></rdf:RDF></x:xmpmeta>`)
	require.NoError(t, os.WriteFile(jpgPath, card2JPG, 0o600))
	require.NoError(t, os.WriteFile(arwPath, card2ARW, 0o600))
	require.NoError(t, os.WriteFile(xmpPath, card2XMP, 0o600))
	receipt = runImport()
	assert.Equal(t, int64(1), receipt.Added)
	assert.Zero(t, receipt.Ambiguous)

	// First photo and its sidecar must remain intact; second photo must be added as its own paired asset.
	stillFirstJPG, err := catalog.NodeByID(ctx, firstJPGNode.ID)
	require.NoError(t, err)
	assert.Equal(t, updatedFirstJPG.BlobHash, stillFirstJPG.BlobHash)
	stillFirstXMP, err := catalog.NodeByID(ctx, firstXMPNode.ID)
	require.NoError(t, err)
	assert.Equal(t, firstXMPNode.BlobHash, stillFirstXMP.BlobHash)

	secondJPGNode, err := catalog.NodeByPath(ctx, "/photos/IMG_0001 (2).JPG")
	require.NoError(t, err)
	secondAsset, err := catalog.PhotoAssetForNode(ctx, secondJPGNode.ID)
	require.NoError(t, err)
	assert.NotEqual(t, firstAsset.ID, secondAsset.ID)
	assert.Len(t, secondAsset.Files, 3)

	// Format card again and import a single JPEG with the same capture time as Card 2 from a different camera.
	require.NoError(t, os.Remove(arwPath))
	require.NoError(t, os.Remove(xmpPath))
	card3JPG := syntheticExifJPEG(color.RGBA{B: 200, A: 255}, "Nikon", "NIKON Z 8", "2025:02:15 14:30:00", "BODY-9")
	require.NoError(t, os.WriteFile(jpgPath, card3JPG, 0o600))
	receipt = runImport()
	assert.Equal(t, int64(1), receipt.Added)
	thirdJPGNode, err := catalog.NodeByPath(ctx, "/photos/IMG_0001 (3).JPG")
	require.NoError(t, err)
	thirdAsset, err := catalog.PhotoAssetForNode(ctx, thirdJPGNode.ID)
	require.NoError(t, err)
	assert.NotEqual(t, firstAsset.ID, thirdAsset.ID)
	assert.NotEqual(t, secondAsset.ID, thirdAsset.ID)

	// Re-importing Card 3 unchanged skips cleanly.
	receipt = runImport()
	assert.Zero(t, receipt.Added)
	assert.Equal(t, int64(1), receipt.Skipped)

	expression, err := query.Parse([]byte(`{}`))
	require.NoError(t, err)
	page, err := catalog.ListPhotoAssets(ctx, photostore.PhotoBrowseRequest{Query: expression, PageSize: 10}, nil)
	require.NoError(t, err)
	assert.Len(t, page.Items, 3)
}
