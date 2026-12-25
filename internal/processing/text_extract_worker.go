package processing

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/unicode"
	"golang.org/x/text/transform"

	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/store"
)

const (
	// TextExtractorName and TextExtractorVersion identify the persisted cache.
	// Published search indexes require version 1. Retry legacy failures during seeding.
	TextExtractorName    = "plain-text"
	TextExtractorVersion = int64(1)

	// MaxExtractTextBytes bounds both memory and SQLite/FTS growth for one document.
	MaxExtractTextBytes        = store.MaxExtractTextBytes
	textExtractBatchSize       = 64
	textExtractSeedBatchSize   = 256
	textExtractDefaultInterval = 2 * time.Second
	textExtractDefaultRetry    = 30 * time.Second
)

var errExtractionRetry = errors.New("text extraction should be retried")

type textExtractCatalog interface {
	SeedTextExtractionQueue(ctx context.Context, extractor string, version int64) error
	PendingTextExtractions(ctx context.Context, limit int) ([]store.ExtractionCandidate, error)
	DeferTextExtraction(ctx context.Context, blobHash string, notBefore time.Time) error
	RecordExtraction(ctx context.Context, result store.ExtractionResult) error
	TextAdded() <-chan struct{}
}

type batchedTextExtractCatalog interface {
	SeedTextExtractionQueueBatched(
		ctx context.Context, extractor string, version int64, batchSize int,
		mutate func(context.Context, func() error) error,
	) error
}

// TextExtractWorker discovers text blobs, verifies each complete stream, and writes only
// derived cache rows. mutate shares the daemon's mutation/maintenance gate so
// GC cannot retire a candidate between opening it and recording its result.
type TextExtractWorker struct {
	catalog       textExtractCatalog
	blobs         verifiedBlobReader
	mutate        func(context.Context, func() error) error
	wake          <-chan struct{}
	lastWake      time.Time
	seedBatchSize int
	interval      time.Duration
	retry         time.Duration
}

func NewTextExtractWorker(
	catalog textExtractCatalog,
	blobs verifiedBlobReader,
	mutate func(context.Context, func() error) error,
) (*TextExtractWorker, error) {
	if catalog == nil || blobs == nil {
		return nil, errors.New("text extractor requires catalog and blob reader")
	}
	if mutate == nil {
		mutate = func(_ context.Context, fn func() error) error { return fn() }
	}
	return &TextExtractWorker{
		catalog: catalog, blobs: blobs, mutate: mutate,
		wake:          catalog.TextAdded(),
		seedBatchSize: textExtractSeedBatchSize,
		interval:      textExtractDefaultInterval, retry: textExtractDefaultRetry,
	}, nil
}

// Run performs an immediate scan, drains all current work in bounded batches,
// and then watches for newly admitted versions until the daemon stops.
func (w *TextExtractWorker) Run(ctx context.Context) error {
	jobs.ReportBusy(ctx, false)
	// found records whether any scan since the last wait processed work.
	found := false
	seeded := false
	delay := w.interval
	for {
		var processed int
		var err error
		if !seeded {
			if batched, ok := w.catalog.(batchedTextExtractCatalog); ok {
				err = batched.SeedTextExtractionQueueBatched(ctx, TextExtractorName, TextExtractorVersion, w.seedBatchSize, w.mutate)
			} else {
				err = w.mutate(ctx, func() error {
					return w.catalog.SeedTextExtractionQueue(ctx, TextExtractorName, TextExtractorVersion)
				})
			}
			seeded = err == nil
		}
		if err == nil {
			// Clear any wake signal already covered by this scan.
			select {
			case <-w.wake:
			default:
			}
			processed, err = w.ScanOnce(ctx)
		}
		if err != nil {
			if err := waitRetry(ctx, err, &delay); err != nil {
				return err
			}
			continue
		}
		jobs.ReportError(ctx, nil)
		delay = w.interval
		found = found || processed > 0
		if processed == textExtractBatchSize {
			continue
		}
		if !w.idle(ctx, found) {
			return nil
		}
		found = false
	}
}

// idle waits for the next scan and reports false once ctx ends.
func (w *TextExtractWorker) idle(ctx context.Context, found bool) bool {
	// Batch arrivals for one interval after a wake.
	wake := w.wake
	delay := w.interval
	if !w.lastWake.IsZero() && wake != nil {
		if remaining := w.interval - time.Since(w.lastWake); remaining > 0 {
			delay = remaining
			wake = nil
		}
	}
	wait := jobs.IdleUntil(ctx, delay, found, wake)
	if wait.Err != nil {
		return false
	}
	if wait.Woke {
		w.lastWake = time.Now()
	}
	return true
}

// ScanOnce processes one bounded batch and returns the number attempted.
func (w *TextExtractWorker) ScanOnce(ctx context.Context) (int, error) {
	items, err := w.catalog.PendingTextExtractions(ctx, textExtractBatchSize)
	if err != nil {
		return 0, err
	}
	jobs.ReportBusy(ctx, len(items) > 0)
	defer jobs.ReportBusy(ctx, false)
	for i, item := range items {
		if err := ctx.Err(); err != nil {
			return i, err
		}
		var extractErr error
		err := w.mutate(ctx, func() error {
			extractErr = w.extractOne(ctx, item)
			if !errors.Is(extractErr, errExtractionRetry) {
				return extractErr
			}
			return w.catalog.DeferTextExtraction(
				ctx, item.BlobHash, store.Now().UTC().Add(w.retry),
			)
		})
		switch {
		case err == nil, errors.Is(err, store.ErrNotFound):
		default:
			return i, fmt.Errorf("extracting blob %s: %w", item.BlobHash, err)
		}
	}
	return len(items), nil
}

func (w *TextExtractWorker) extractOne(ctx context.Context, item store.ExtractionCandidate) error {
	if item.Size > MaxExtractTextBytes {
		return w.recordFailure(ctx, item.BlobHash,
			fmt.Sprintf("text exceeds the %d-byte extraction limit", MaxExtractTextBytes))
	}
	stream, streamSize, err := w.blobs.OpenStreamContext(ctx, item.BlobHash)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%w: opening verified content: %w", errExtractionRetry, err)
	}
	data, readErr := io.ReadAll(io.LimitReader(stream, MaxExtractTextBytes+1))
	closeErr := stream.Close()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if int64(len(data)) > MaxExtractTextBytes {
		return fmt.Errorf("%w: stream exceeded its bounded catalog size", errExtractionRetry)
	}
	if err := errors.Join(readErr, closeErr); err != nil {
		return fmt.Errorf("%w: reading verified content: %w", errExtractionRetry, err)
	}
	if streamSize != item.Size || int64(len(data)) != item.Size {
		return fmt.Errorf("%w: catalog size %d, stream size %d, read %d",
			errExtractionRetry, item.Size, streamSize, len(data))
	}
	var fallback transform.Transformer = transform.Nop
	if !utf8.Valid(data) {
		fallback = charmap.Windows1252.NewDecoder()
	}
	reader := transform.NewReader(bytes.NewReader(data), unicode.BOMOverride(fallback))
	data, err = io.ReadAll(io.LimitReader(reader, MaxExtractTextBytes+1))
	// BOMOverride passes bytes following a UTF-8 mark through unchecked.
	data = bytes.ToValidUTF8(data, []byte("\uFFFD"))
	if err != nil || bytes.IndexByte(data, 0) >= 0 {
		return w.recordFailure(ctx, item.BlobHash, "content is not readable plain text")
	}
	if int64(len(data)) > MaxExtractTextBytes {
		return w.recordFailure(ctx, item.BlobHash,
			fmt.Sprintf("text exceeds the %d-byte extraction limit", MaxExtractTextBytes))
	}
	return w.catalog.RecordExtraction(ctx, store.ExtractionResult{
		BlobHash: item.BlobHash, Extractor: TextExtractorName,
		ExtractorVersion: TextExtractorVersion, Status: store.ExtractionOK, Text: string(data),
	})
}

func (w *TextExtractWorker) recordFailure(ctx context.Context, blobHash, message string) error {
	message = strings.ToValidUTF8(message, "\uFFFD")
	const maxErrorBytes = 1024
	if len(message) > maxErrorBytes {
		message = message[:maxErrorBytes]
		for !utf8.ValidString(message) {
			message = message[:len(message)-1]
		}
	}
	return w.catalog.RecordExtraction(ctx, store.ExtractionResult{
		BlobHash: blobHash, Extractor: TextExtractorName,
		ExtractorVersion: TextExtractorVersion, Status: store.ExtractionFailed, Error: message,
	})
}
