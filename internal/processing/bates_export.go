package processing

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/semaphore"

	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/canonical"
	"go.kenn.io/docbank/internal/pdfstamp"
	"go.kenn.io/docbank/internal/store"
)

// batesWorkerTimeout bounds each supervised PDF worker call, not the whole export.
const batesWorkerTimeout = 2 * time.Minute

// PublishBatesExport runs bounded Bates PDF transformations and publishes the
// verified artifact. Exact retries reuse the immutable artifact.
func PublishBatesExport(ctx context.Context, catalog *store.Store, blobs *blob.Store, allocationID string, recipe pdfstamp.Recipe) (store.BatesArtifact, error) {
	recipe = recipe.Normalized()
	if catalog == nil || blobs == nil {
		return store.BatesArtifact{}, errors.New("Bates export requires catalog and blob storage") //nolint:staticcheck // Bates is a proper name.
	}
	// Restamping would overwrite watermarks already in the sealed source, so
	// the output would no longer show the source as it was produced.
	if recipe.Restamp {
		return store.BatesArtifact{}, fmt.Errorf("%w: Bates exports cannot restamp source PDFs", store.ErrInvalidBatesRequest)
	}
	if existing, err := catalog.BatesArtifact(ctx, allocationID); err == nil {
		digest, digestErr := recipe.SHA256()
		if digestErr != nil || digest != existing.RecipeSHA256 {
			return store.BatesArtifact{}, store.ErrBatesReservationConflict
		}
		return existing, nil
	} else if !errors.Is(err, store.ErrNotFound) {
		return store.BatesArtifact{}, err
	}
	allocation, pages, err := catalog.BatesPublicationPlan(ctx, allocationID)
	if err != nil {
		return store.BatesArtifact{}, err
	}
	recipeSHA, err := recipe.SHA256()
	if err != nil || recipeSHA != allocation.RecipeSHA256 || recipe.NamespaceID != allocation.NamespaceID ||
		int64(recipe.StartAt) != allocation.StartSequence {
		return store.BatesArtifact{}, store.ErrBatesReservationConflict
	}
	output, result, err := stampBatesPages(ctx, blobs, allocation, pages, recipe)
	if err != nil {
		return store.BatesArtifact{}, err
	}
	recipeJSON, err := canonical.Marshal(recipe)
	if err != nil {
		return store.BatesArtifact{}, fmt.Errorf("encode Bates recipe: %w", err)
	}
	var artifact store.BatesArtifact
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
		artifact, writeErr = catalog.PublishBatesArtifact(ctx, store.BatesArtifactPublication{
			ArtifactID: allocationID, AllocationID: allocationID, BlobSHA256: written.Hash,
			Size: written.Size, PageCount: result.PageCount, RecipeJSON: recipeJSON, Pages: pages,
		}, store.BlobPhysical{Encoding: encoding, StoredBytes: written.StoredSize, PackEligible: written.PackEligible,
			MD5: written.MD5, Created: written.Created})
		return writeErr
	})
	return artifact, err
}

// stampBatesPages stamps each consecutive same-source group in its own
// supervised worker call, then combines the groups. It fails as soon as the
// retained groups exceed the stamped-output limit.
func stampBatesPages(ctx context.Context, blobs *blob.Store, allocation store.BatesAllocation,
	pages []store.BatesArtifactPage, recipe pdfstamp.Recipe,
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
		return nil, pdfstamp.Result{}, store.ErrBatesPageCountMismatch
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
		return nil, store.ErrBatesPageCountMismatch
	}
	return stamped.Bytes(), nil
}

// CheckBatesSources runs the stamper's source checks on every distinct
// sealed source before a range is reserved. A tagged, annotated, or already
// watermarked PDF is refused here instead of after its numbers are consumed.
// Sealed sources are content-addressed, so the result stays valid.
func CheckBatesSources(ctx context.Context, blobs *blob.Store, catalog *store.Store, request store.BatesPlanRequest) error {
	page, err := inspectBatesSources(ctx, blobs, request.Pages)
	if !errors.Is(err, store.ErrBatesSourceUnstampable) {
		return err
	}
	name, lookupErr := catalog.BatesSourceName(ctx, request.SnapshotID, page)
	if lookupErr != nil {
		return lookupErr
	}
	refusal, _ := errors.AsType[*pdfstamp.SourceRefusal](err)
	return &BatesRefusal{Name: path.Base(strings.ReplaceAll(name, `\`, "/")), Source: refusal}
}

func inspectBatesSources(ctx context.Context, blobs *blob.Store, pages []store.BatesPageInput) (store.BatesPageInput, error) {
	groupCtx, stop := context.WithCancel(ctx)
	defer stop()
	var group sync.WaitGroup
	slots := semaphore.NewWeighted(4)
	checked := make(map[string]bool, len(pages))
	results := make([]error, len(pages))
	for i, page := range pages {
		if checked[page.UnstampedSHA256] {
			continue
		}
		checked[page.UnstampedSHA256] = true
		if slots.Acquire(groupCtx, 1) != nil {
			break
		}
		group.Go(func() {
			defer slots.Release(1)
			results[i] = checkBatesSource(ctx, blobs, page.UnstampedSHA256)
			if results[i] != nil {
				stop()
			}
		})
	}
	// Let earlier sources finish so refusals follow page order.
	group.Wait()
	for i, err := range results {
		if err != nil {
			return pages[i], err
		}
	}
	return store.BatesPageInput{}, ctx.Err()
}

type BatesRefusal struct {
	Name   string
	Source *pdfstamp.SourceRefusal
}

func (r *BatesRefusal) Unwrap() error { return store.ErrBatesSourceUnstampable }

func (r *BatesRefusal) Error() string {
	prefix := fmt.Sprintf("Cannot Bates-stamp %q: ", r.Name)
	if r.Source != nil {
		switch r.Source.Reason {
		case "annotations":
			return prefix + fmt.Sprintf("page %d has annotations, such as clickable links, comments, or form fields, which can cover the Bates number. In the package files, replace this PDF with a copy that has every annotation flattened, keep the same filename, and import the package again.", r.Source.Page)
		case "tagged":
			return prefix + "it has accessibility tags, which stamping can't preserve. In the package files, replace this PDF with an untagged copy, keep the same filename, and import the package again."
		case "watermark":
			return prefix + "it already has a watermark or stamp, such as a Bates number. In the package files, replace this PDF with a copy from before it was marked, keep the same filename, and import the package again."
		}
	}
	return prefix + "Docbank couldn't process it, and the file may be damaged. In the package files, replace this PDF with a newly saved copy, keep the same filename, and import the package again."
}

// SafeBatesRefusal accepts only a filename and a known refusal, never arbitrary
// daemon detail (older daemons include worker stderr).
func SafeBatesRefusal(detail string) string {
	var name string
	if _, err := fmt.Sscanf(detail, "Cannot Bates-stamp %q: ", &name); err != nil || name == "" || strings.ContainsAny(name, `/\`) {
		return ""
	}
	var page int
	_, _ = fmt.Sscanf(detail, "Cannot Bates-stamp %q: page %d", &name, &page)
	for _, reason := range []string{"tagged", "watermark", "", "annotations"} {
		if reason == "annotations" && page < 1 {
			continue
		}
		refusal := BatesRefusal{Name: name, Source: &pdfstamp.SourceRefusal{Reason: reason, Page: page}}
		if detail == refusal.Error() {
			return detail
		}
	}
	return ""
}

func checkBatesSource(ctx context.Context, blobs *blob.Store, sourceSHA256 string) error {
	workerContext, cancel := context.WithTimeout(ctx, batesWorkerTimeout)
	defer cancel()
	source, err := readVerifiedBatesSource(workerContext, blobs, sourceSHA256)
	if err != nil {
		return err
	}
	if _, err := pdfstamp.InspectSupervised(workerContext, bytes.NewReader(source)); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%w: %w", store.ErrBatesSourceUnstampable, err)
	}
	return nil
}

// readVerifiedBatesSource reads a sealed source PDF through the hash-checking
// stream, so damaged stored bytes can never be stamped under the sealed hash.
// The worker buffers the whole source anyway, so this costs no extra copy.
func readVerifiedBatesSource(ctx context.Context, blobs *blob.Store, sourceSHA256 string) ([]byte, error) {
	reader, size, err := blobs.OpenStreamContext(ctx, sourceSHA256)
	if err != nil {
		return nil, err
	}
	if size < 1 || size > pdfstamp.MaxOutputBytes {
		return nil, errors.Join(fmt.Errorf("Bates source %s is %d bytes; the limit is %d", //nolint:staticcheck // Bates is a proper name.
			sourceSHA256, size, pdfstamp.MaxOutputBytes), reader.Close())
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
func ReadBatesExport(ctx context.Context, catalog *store.Store, blobs *blob.Store, allocationID string) ([]byte, store.BatesArtifact, error) {
	artifact, err := catalog.BatesArtifact(ctx, allocationID)
	if err != nil {
		return nil, store.BatesArtifact{}, err
	}
	reader, size, err := blobs.OpenStreamContext(ctx, artifact.BlobSHA256)
	if err != nil {
		return nil, store.BatesArtifact{}, err
	}
	if size != artifact.Size {
		return nil, store.BatesArtifact{}, errors.Join(errors.New("Bates artifact size differs from catalog"), reader.Close()) //nolint:staticcheck // Bates is a proper name.
	}
	data, readErr := io.ReadAll(io.LimitReader(reader, size+1))
	closeErr := reader.Close()
	if err := errors.Join(readErr, closeErr); err != nil || int64(len(data)) != size || !reader.Verified() {
		return nil, store.BatesArtifact{}, errors.Join(err, errors.New("Bates artifact bytes failed verification")) //nolint:staticcheck // Bates is a proper name.
	}
	return data, artifact, nil
}
