package processing

import (
	"bytes"
	"context"
	"errors"
	"io"
	"time"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/pagerender"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
)

// PageWorker is one supervisor-owned local worker. SQL holds durable requests;
// this object only owns cancellation and the current process-lifetime claim.
type PageWorker struct {
	catalog *store.Store
	blobs   *blob.Store
	runtime *pagerender.Runtime
	gate    RenditionMutationGate
	active  chan struct{}
}

func NewPageWorker(catalog *store.Store, blobs *blob.Store, runtime *pagerender.Runtime, gate RenditionMutationGate) (*PageWorker, error) {
	if catalog == nil || blobs == nil || runtime == nil || gate == nil {
		return nil, pagerender.ErrUnavailable
	}
	return &PageWorker{catalog: catalog, blobs: blobs, runtime: runtime, gate: gate, active: make(chan struct{}, 1)}, nil
}

func (w *PageWorker) Run(ctx context.Context) error {
	jobs.ReportBusy(ctx, false)
	if err := w.retryCatalogMutation(ctx, func() error { return w.catalog.RequeuePageJobs(ctx) }); err != nil {
		return err
	}
	// found records whether any page job since the last idle wait ran.
	found := false
	for {
		processed, err := w.RunOne(ctx)
		if err != nil {
			return err
		}
		if processed {
			found = true
			continue
		}
		if err := jobs.Idle(ctx, time.Second, found); err != nil {
			return err
		}
		found = false
	}
}

func (w *PageWorker) retryCatalogMutation(ctx context.Context, operation func() error) error {
	for {
		err := w.gate.MutateContext(ctx, operation)
		if !w.catalog.RenditionJobErrorRetryable(err) {
			return err
		}
		if err := jobs.Wait(ctx, 250*time.Millisecond); err != nil {
			return err
		}
	}
}

func (w *PageWorker) RunOne(ctx context.Context) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	select {
	case w.active <- struct{}{}:
		defer func() { <-w.active }()
	case <-ctx.Done():
		return false, ctx.Err()
	}
	var claim processingstore.PageJobClaim
	err := w.retryCatalogMutation(ctx, func() error { var err error; claim, err = w.catalog.ClaimPageJob(ctx); return err })
	if errors.Is(err, corestore.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	jobs.ReportBusy(ctx, true)
	defer jobs.ReportBusy(ctx, false)
	work, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	err = w.process(work, claim)
	cancel()
	if ctx.Err() != nil {
		return true, ctx.Err()
	}
	state, failure := processingstore.PageJobCompleted, ""
	if err != nil {
		state = processingstore.PageJobFailed
		switch {
		case errors.Is(err, pagerender.ErrUnavailable):
			failure = "unavailable"
		case errors.Is(err, pagerender.ErrUnsupported):
			failure = "unsupported"
		case errors.Is(err, pagerender.ErrInvalidOutput):
			failure = "invalid_output"
		case errors.Is(err, processingstore.ErrPageFenced), errors.Is(err, corestore.ErrNotFound):
			failure = "stale_source"
		case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
			failure = "interrupted"
		case errors.Is(err, processingstore.ErrPageLimit):
			failure = "limit"
		default:
			failure = "storage"
		}
	}
	finishErr := w.retryCatalogMutation(ctx, func() error { return w.catalog.FinishPageJob(ctx, claim, state, failure) })
	if errors.Is(finishErr, processingstore.ErrPageFenced) {
		return true, nil
	}
	return true, finishErr
}

func (w *PageWorker) process(ctx context.Context, claim processingstore.PageJobClaim) error {
	request := claim.Job.Request
	if request.RuntimeFingerprint != w.runtime.Fingerprint() {
		return pagerender.ErrUnavailable
	}
	inventory, err := w.catalog.PageInventory(ctx, request.Binding())
	if err != nil {
		return err
	}
	version, err := w.catalog.ContentVersionViewByID(ctx, request.NodeID, request.Source.VersionID)
	if err != nil {
		return err
	}
	var source []byte
	err = w.gate.MutateContext(ctx, func() error {
		if err := w.catalog.CheckPageClaim(ctx, claim); err != nil {
			return err
		}
		stream, size, err := w.blobs.OpenStreamContext(ctx, request.Source.SHA256)
		if err != nil {
			return err
		}
		defer func() { _ = stream.Close() }()
		if size != request.Source.Size || size > document.MaxPageSourceBytes {
			return pagerender.ErrInvalidOutput
		}
		source, err = io.ReadAll(io.LimitReader(stream, size+1))
		if err != nil {
			return err
		}
		if int64(len(source)) != size || !stream.Verified() {
			return pagerender.ErrInvalidOutput
		}
		return nil
	})
	if err != nil {
		return err
	}
	defer clear(source)
	if inventory.PageCount == 0 {
		inspection, err := w.runtime.Inspect(ctx, source, request.Source, version.Version.MimeType)
		if err != nil {
			return err
		}
		if err := w.gate.MutateContext(ctx, func() error { return w.catalog.PublishPageFrames(ctx, claim, inspection.Frames) }); err != nil {
			return err
		}
		inventory, err = w.catalog.PageInventory(ctx, request.Binding())
		if err != nil {
			return err
		}
	}
	var total int64
	for _, page := range request.Pages {
		if page > inventory.PageCount {
			return pagerender.ErrUnsupported
		}
		frame := inventory.Frames[page-1].Frame
		recipe, err := w.runtime.Recipe(frame, request.DPI)
		if err != nil {
			return err
		}
		_, recipeHash, err := document.MarshalPageRecipeV1(recipe)
		if err != nil {
			return err
		}
		existing, err := w.catalog.PageImage(ctx, request.Binding(), recipeHash, page)
		if err == nil {
			total += existing.Image.Size
			if total > document.MaxPageJobBytes {
				return processingstore.ErrPageLimit
			}
			if err := w.gate.MutateContext(ctx, func() error { return w.catalog.PublishPageImage(ctx, claim, existing.Image, recipe, nil) }); err != nil {
				return err
			}
			continue
		}
		if !errors.Is(err, corestore.ErrNotFound) {
			return err
		}
		receipt, output, err := w.runtime.Render(ctx, source, frame, recipe)
		if err != nil {
			return err
		}
		total += receipt.Size
		if total > document.MaxPageJobBytes {
			clear(output)
			return processingstore.ErrPageLimit
		}
		err = w.gate.MutateContext(ctx, func() error {
			return w.blobs.WithMutation(ctx, func() error {
				if err := w.catalog.CheckPageClaim(ctx, claim); err != nil {
					return err
				}
				physical, err := w.blobs.WriteDetailedContext(ctx, bytes.NewReader(output))
				if err != nil {
					return err
				}
				encoding, err := physical.EncodingName()
				if err != nil {
					return err
				}
				authority := corestore.BlobPhysical{Encoding: encoding, StoredBytes: physical.StoredSize, PackEligible: physical.PackEligible, Created: physical.Created}
				if physical.Hash != receipt.SHA256 || physical.Size != receipt.Size {
					return pagerender.ErrInvalidOutput
				}
				if err := w.catalog.PublishPageImage(ctx, claim, receipt, recipe, &authority); err != nil {
					cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
					defer cancel()
					return errors.Join(err, w.catalog.RecordBlob(cleanup, physical.Hash, physical.Size, authority))
				}
				return nil
			})
		})
		clear(output)
		if err != nil {
			return err
		}
	}
	return nil
}
