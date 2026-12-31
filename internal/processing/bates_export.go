package processing

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"time"

	"golang.org/x/sync/semaphore"

	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/canonical"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/pdfstamp"
	"go.kenn.io/docbank/internal/productionstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/kit/packstore"
)

// batesWorkerTimeout bounds each supervised PDF worker call, not the whole export.
const batesWorkerTimeout = 2 * time.Minute

// PublishBatesExport runs bounded Bates PDF transformations and publishes the
// verified artifact. Exact retries reuse the immutable artifact.
func PublishBatesExport(ctx context.Context, catalog *store.Store, blobs *blob.Store, allocationID string, recipe pdfstamp.Recipe) (productionstore.BatesArtifact, error) {
	recipe = recipe.Normalized()
	if catalog == nil || blobs == nil {
		return productionstore.BatesArtifact{}, errors.New("Bates export requires catalog and blob storage") //nolint:staticcheck // Bates is a proper name.
	}
	// Restamping would overwrite watermarks already in the sealed source, so
	// the output would no longer show the source as it was produced.
	if recipe.Restamp {
		return productionstore.BatesArtifact{}, fmt.Errorf("%w: Bates exports cannot restamp source PDFs", productionstore.ErrInvalidBatesRequest)
	}
	if existing, err := catalog.BatesArtifact(ctx, allocationID); err == nil {
		digest, digestErr := recipe.SHA256()
		if digestErr != nil || digest != existing.RecipeSHA256 {
			return productionstore.BatesArtifact{}, productionstore.ErrBatesReservationConflict
		}
		return existing, nil
	} else if !errors.Is(err, corestore.ErrNotFound) {
		return productionstore.BatesArtifact{}, err
	}
	allocation, pages, err := catalog.BatesPublicationPlan(ctx, allocationID)
	if err != nil {
		return productionstore.BatesArtifact{}, err
	}
	recipeSHA, err := recipe.SHA256()
	if err != nil || recipeSHA != allocation.RecipeSHA256 || recipe.NamespaceID != allocation.NamespaceID ||
		int64(recipe.StartAt) != allocation.StartSequence {
		return productionstore.BatesArtifact{}, productionstore.ErrBatesReservationConflict
	}
	output, result, err := stampBatesPages(ctx, blobs, allocation, pages, recipe)
	if err != nil {
		return productionstore.BatesArtifact{}, err
	}
	recipeJSON, err := canonical.Marshal(recipe)
	if err != nil {
		return productionstore.BatesArtifact{}, fmt.Errorf("encode Bates recipe: %w", err)
	}
	var artifact productionstore.BatesArtifact
	err = blobs.WithMutation(ctx, func() error {
		written, writeErr := blobs.WriteDetailedContext(ctx, bytes.NewReader(output))
		if writeErr != nil {
			return writeErr
		}
		if written.Hash != result.SHA256 || written.Size != result.Size {
			return errors.New("Bates export blob receipt differs from verified output") //nolint:staticcheck // Bates is a proper name.
		}
		encoding, encodeErr := written.EncodingName()
		if encodeErr != nil {
			return encodeErr
		}
		artifact, writeErr = catalog.PublishBatesArtifact(ctx, productionstore.BatesArtifactPublication{
			ArtifactID: allocationID, AllocationID: allocationID, BlobSHA256: written.Hash,
			Size: written.Size, PageCount: result.PageCount, RecipeJSON: recipeJSON, Pages: pages,
		}, corestore.BlobPhysical{Encoding: encoding, StoredBytes: written.StoredSize, PackEligible: written.PackEligible,
			MD5: written.MD5, Created: written.Created})
		return writeErr
	})
	return artifact, err
}

// stampBatesPages stamps each consecutive same-source group in its own
// supervised worker call, then combines the groups. It fails as soon as the
// retained groups exceed the stamped-output limit.
func stampBatesPages(ctx context.Context, blobs *blob.Store, allocation productionstore.BatesAllocation,
	pages []productionstore.BatesArtifactPage, recipe pdfstamp.Recipe,
) ([]byte, pdfstamp.Result, error) {
	var groups [][]byte
	var total int64
	for first := 0; first < len(pages); {
		last := first + 1
		for last < len(pages) && pages[last].SourceBlobSHA256 == pages[first].SourceBlobSHA256 &&
			pages[last].OccurrenceID == pages[first].OccurrenceID {
			last++
		}
		labels := make([]pdfstamp.PageLabel, last-first)
		for index := first; index < last; index++ {
			labels[index-first] = pdfstamp.PageLabel{SourcePage: pages[index].SourcePage, Label: pages[index].Label}
		}
		groupRecipe := recipe
		groupRecipe.StartAt = int(allocation.StartSequence) + first
		stamped, err := stampBatesGroup(ctx, blobs, pages[first].SourceBlobSHA256, labels, groupRecipe)
		if err != nil {
			return nil, pdfstamp.Result{}, err
		}
		total += int64(len(stamped))
		if total > pdfstamp.MaxOutputBytes {
			return nil, pdfstamp.Result{}, fmt.Errorf("%w: stamped pages exceed %d bytes",
				pdfstamp.ErrStampEngineFailure, pdfstamp.MaxOutputBytes)
		}
		groups = append(groups, stamped)
		first = last
	}
	allLabels := make([]pdfstamp.PageLabel, len(pages))
	for index, page := range pages {
		allLabels[index] = pdfstamp.PageLabel{SourcePage: page.SourcePage, Label: page.Label}
	}
	workerContext, cancel := context.WithTimeout(ctx, batesWorkerTimeout)
	defer cancel()
	var output bytes.Buffer
	result, err := pdfstamp.CombineStampedSupervised(workerContext, groups, allLabels, &output)
	if err != nil {
		return nil, pdfstamp.Result{}, err
	}
	if result.PageCount != len(pages) {
		return nil, pdfstamp.Result{}, productionstore.ErrBatesPageCountMismatch
	}
	return output.Bytes(), result, nil
}

func stampBatesGroup(ctx context.Context, blobs *blob.Store, sourceSHA256 string,
	labels []pdfstamp.PageLabel, recipe pdfstamp.Recipe,
) ([]byte, error) {
	workerContext, cancel := context.WithTimeout(ctx, batesWorkerTimeout)
	defer cancel()
	source, err := readVerifiedBatesSource(workerContext, blobs, sourceSHA256)
	if err != nil {
		return nil, err
	}
	var stamped bytes.Buffer
	result, err := pdfstamp.StampSelectedSupervised(workerContext, bytes.NewReader(source), labels, recipe, &stamped)
	if err != nil {
		return nil, err
	}
	if result.PageCount != len(labels) {
		return nil, productionstore.ErrBatesPageCountMismatch
	}
	return stamped.Bytes(), nil
}

// CheckBatesSources runs the stamper's source checks on every distinct
// sealed source before a range is reserved. A tagged, annotated, or already
// watermarked PDF is refused here instead of after its numbers are consumed.
// Sealed sources are content-addressed, so the result stays valid.
func CheckBatesSources(ctx context.Context, blobs *blob.Store, catalog *store.Store, request productionstore.BatesPlanRequest) error {
	page, err := inspectBatesSources(ctx, blobs, catalog, request.Pages)
	if !errors.Is(err, productionstore.ErrBatesSourceUnstampable) {
		return err
	}
	name, lookupErr := catalog.BatesSourceName(ctx, request.SnapshotID, page)
	if lookupErr != nil {
		return lookupErr
	}
	refusal, _ := errors.AsType[*pdfstamp.SourceRefusalError](err)
	return &BatesRefusalError{Name: name, Source: refusal}
}

func inspectBatesSources(ctx context.Context, blobs *blob.Store, catalog *store.Store, pages []productionstore.BatesPageInput) (productionstore.BatesPageInput, error) {
	groupCtx, stop := context.WithCancel(ctx)
	var group sync.WaitGroup
	slots := semaphore.NewWeighted(pdfstamp.MaxOutputBytes)
	checked := make(map[string]bool, len(pages))
	ahead := make(map[string]context.CancelFunc)
	// Keep disk reads parallel while large PDFs wait for a worker. Retain
	// completed entries until admission so repeated pages never restart a read.
	readAhead := func(pages []productionstore.BatesPageInput) {
		for _, next := range pages {
			if len(ahead) == 4 {
				break
			}
			hash := next.UnstampedSHA256
			if checked[hash] || ahead[hash] != nil {
				continue
			}
			readCtx, cancelRead := context.WithTimeout(groupCtx, batesWorkerTimeout)
			ahead[hash] = cancelRead
			group.Go(func() {
				defer cancelRead()
				blobs.ReadAhead(readCtx, hash, pdfstamp.MaxOutputBytes)
			})
		}
	}

	results := make([]error, len(pages))
	for i, page := range pages {
		if checked[page.UnstampedSHA256] {
			continue
		}
		lookupCtx, cancel := context.WithTimeout(groupCtx, batesWorkerTimeout)
		info, err := catalog.BlobInfo(lookupCtx, page.UnstampedSHA256)
		cancel()
		if err != nil && !errors.Is(err, corestore.ErrNotFound) {
			results[i] = err
			break
		}
		// Each reservation shares one input budget across at most four checks.
		// Clamp oversized weights so opening the source reports the size error
		// instead of waiting forever for more than the entire budget.
		weight := min(max(info.Size, pdfstamp.MaxOutputBytes/4), pdfstamp.MaxOutputBytes)
		if groupCtx.Err() != nil {
			break
		}
		if !slots.TryAcquire(weight) {
			if info.Size > pdfstamp.MaxOutputBytes/4 && info.Size <= pdfstamp.MaxOutputBytes {
				readAhead(pages[i:])
			}
			if slots.Acquire(groupCtx, weight) != nil {
				break
			}
		}
		if cancelRead := ahead[page.UnstampedSHA256]; cancelRead != nil {
			cancelRead()
			delete(ahead, page.UnstampedSHA256)
		}
		checked[page.UnstampedSHA256] = true
		group.Go(func() {
			defer slots.Release(weight)
			results[i] = checkBatesSource(ctx, blobs, page.UnstampedSHA256, pdfstamp.InspectSupervised)
			if results[i] != nil {
				stop()
			}
		})
	}
	stop()
	// Let earlier sources finish so refusals follow page order.
	group.Wait()
	for i, page := range pages {
		if results[i] != nil {
			return page, results[i]
		}
	}
	return productionstore.BatesPageInput{}, ctx.Err()
}

type BatesRefusalError struct {
	Name   string
	Source *pdfstamp.SourceRefusalError
}

func (r *BatesRefusalError) Unwrap() error { return productionstore.ErrBatesSourceUnstampable }

func (r *BatesRefusalError) Error() string {
	prefix := fmt.Sprintf("Cannot Bates-stamp %q: ", r.Name)
	var reason string
	if r.Source != nil {
		reason = r.Source.Reason
	}
	switch reason {
	case "annotations":
		return prefix + fmt.Sprintf("page %d has annotations, such as clickable links, comments, or form fields. In the package files, replace this PDF with a copy that has every annotation flattened, keep the same filename, and import the package again under a new package name.", r.Source.Page)
	case "tagged":
		return prefix + "it has accessibility tags. In the package files, replace this PDF with an untagged copy, keep the same filename, and import the package again under a new package name."
	case "watermark":
		return prefix + "it already has a watermark or stamp, such as a Bates number. In the package files, replace this PDF with a copy from before it was marked, keep the same filename, and import the package again under a new package name."
	default:
		return prefix + "Docbank couldn't check this PDF. Try again; if it fails again, replace it with a freshly saved copy, keep the same filename, and import the package again under a new package name."
	}
}

func checkBatesSource(ctx context.Context, blobs *blob.Store, sourceSHA256 string, inspect func(context.Context, io.Reader, int64) (int, error)) error {
	workerContext, cancel := context.WithTimeout(ctx, batesWorkerTimeout)
	defer cancel()
	source, size, err := openBatesSource(workerContext, blobs, sourceSHA256)
	if err != nil {
		return err
	}
	_, err = inspect(workerContext, source, size)
	// Verify even on refusal, unless the stream's deadline has already expired.
	if ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) {
		_ = source.Close()
		if ctx.Err() != nil {
			return ctx.Err()
		}
	} else if verifyErr := source.Verify(); verifyErr != nil {
		_ = source.Close()
		return fmt.Errorf("verifying Bates source %s: %w", sourceSHA256, verifyErr)
	} else if closeErr := source.Close(); closeErr != nil {
		return fmt.Errorf("closing Bates source %s: %w", sourceSHA256, closeErr)
	}
	if err == nil {
		return nil
	}
	if _, ok := errors.AsType[*pdfstamp.SourceRefusalError](err); ok {
		return errors.Join(productionstore.ErrBatesSourceUnstampable, err)
	}
	slog.WarnContext(ctx, "Bates PDF inspection failed", "source", sourceSHA256, "error", err)
	return productionstore.ErrBatesSourceUnstampable
}

func openBatesSource(ctx context.Context, blobs *blob.Store, sourceSHA256 string) (packstore.VerifiedReadCloser, int64, error) {
	reader, size, err := blobs.OpenStreamContext(ctx, sourceSHA256)
	if err != nil {
		return nil, 0, err
	}
	if size < 1 || size > pdfstamp.MaxOutputBytes {
		return nil, 0, errors.Join(fmt.Errorf("Bates source %s is %d bytes; the limit is %d", //nolint:staticcheck // Bates is a proper name.
			sourceSHA256, size, pdfstamp.MaxOutputBytes), reader.Close())
	}
	return reader, size, nil
}

// readVerifiedBatesSource reads a sealed source PDF through the hash-checking
// stream, so damaged stored bytes can never be stamped under the sealed hash.
func readVerifiedBatesSource(ctx context.Context, blobs *blob.Store, sourceSHA256 string) ([]byte, error) {
	reader, size, err := openBatesSource(ctx, blobs, sourceSHA256)
	if err != nil {
		return nil, err
	}
	data, readErr := io.ReadAll(io.LimitReader(reader, size+1))
	closeErr := reader.Close()
	if err := errors.Join(readErr, closeErr); err != nil {
		return nil, fmt.Errorf("reading Bates source %s: %w", sourceSHA256, err)
	}
	if int64(len(data)) != size || !reader.Verified() {
		return nil, fmt.Errorf("Bates source %s does not match its sealed hash", sourceSHA256) //nolint:staticcheck // Bates is a proper name.
	}
	return data, nil
}

// ReadBatesExport returns retained artifact bytes after the blob store
// re-hashes them against the catalog digest and size. The supervised worker
// verified the PDF's pages and labels before publication, so the daemon does
// not parse the PDF again here.
func ReadBatesExport(ctx context.Context, catalog *store.Store, blobs *blob.Store, allocationID string) ([]byte, productionstore.BatesArtifact, error) {
	artifact, err := catalog.BatesArtifact(ctx, allocationID)
	if err != nil {
		return nil, productionstore.BatesArtifact{}, err
	}
	reader, size, err := blobs.OpenStreamContext(ctx, artifact.BlobSHA256)
	if err != nil {
		return nil, productionstore.BatesArtifact{}, err
	}
	if size != artifact.Size {
		return nil, productionstore.BatesArtifact{}, errors.Join(errors.New("Bates artifact size differs from catalog"), reader.Close()) //nolint:staticcheck // Bates is a proper name.
	}
	data, readErr := io.ReadAll(io.LimitReader(reader, size+1))
	closeErr := reader.Close()
	if err := errors.Join(readErr, closeErr); err != nil || int64(len(data)) != size || !reader.Verified() {
		return nil, productionstore.BatesArtifact{}, errors.Join(err, errors.New("Bates artifact bytes failed verification")) //nolint:staticcheck // Bates is a proper name.
	}
	return data, artifact, nil
}
