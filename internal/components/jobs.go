package components

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"go.kenn.io/kit/packstore"
	"go.uber.org/fx"

	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/mailbox"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/store"
)

// Jobs is every background job the graph declares.
type Jobs struct {
	fx.In

	All []jobs.Job `group:"jobs"`
}

// Job marks a constructor that returns one jobs.Job as a declaration.
func Job(constructor any) any {
	return fx.Annotate(constructor, fx.ResultTags(`group:"jobs"`))
}

// JobList marks a constructor that returns a []jobs.Job as declarations. A
// job that runs only under a condition returns an empty list without it.
func JobList(constructor any) any {
	return fx.Annotate(constructor, fx.ResultTags(`group:"jobs,flatten"`))
}

// ProcessingJobs declares the jobs every host runs over its stored content:
// plain-text extraction, package imports, renditions, media continuations,
// vector indexes, and embeddings.
var ProcessingJobs = fx.Module("processing-jobs", fx.Provide(
	Job(NewTextExtractJob),
	Job(NewPackageImportJob),
	JobList(NewRenditionJobs),
	Job(NewMediaContinuationJob),
	Job(NewVectorIndexJob),
	JobList(NewEmbeddingJobs),
))

// JobParams is what every shared job is built from.
type JobParams struct {
	fx.In

	Catalog *store.Store
	Blobs   *blob.Store
	Host    Host
}

// NewTextExtractJob makes plain text searchable without a processing profile.
func NewTextExtractJob(p JobParams) (jobs.Job, error) {
	worker, err := processing.NewTextExtractWorker(p.Catalog, p.Blobs, p.Host.Gate.MutateContext)
	if err != nil {
		return jobs.Job{}, fmt.Errorf("configuring text extraction: %w", err)
	}
	return jobs.Worker("extract:plain-text", worker.Run), nil
}

// NewPackageImportJob imports the sealed ZIP packages a client uploaded.
func NewPackageImportJob(p JobParams) (jobs.Job, error) {
	catalog := p.Catalog
	packages := mailbox.Service{Store: catalog, Blobs: p.Blobs}
	worker, err := processing.NewPackageImportWorker(processing.PackageImportConfig{
		Catalog: catalog, Blobs: p.Blobs, Mutate: p.Host.Gate.MutateContext,
		Owner: p.Host.Owners.PackageImports, LeaseDuration: 5 * time.Minute, IdleDelay: p.Host.IdleDelay,
		OpenContainer: func(ctx context.Context, owner, id string) (io.ReaderAt, int64, error) {
			container, err := catalog.MailboxContainer(ctx, owner, id)
			if err != nil {
				return nil, 0, err
			}
			if container.Format != "zip" || container.State != "sealed" {
				return nil, 0, store.ErrMailboxConflict
			}
			reader, err := packages.ReaderAt(ctx, container)
			return reader, container.Size, err
		},
	})
	if err != nil {
		return jobs.Job{}, fmt.Errorf("configuring package import worker: %w", err)
	}
	return jobs.Worker("import:packages", worker.Run), nil
}

// RenditionsJobName is the name of the rendition worker with the given
// index. A host that binds a provider after it started adds a worker under
// the next index.
func RenditionsJobName(index int) string {
	if index == 0 {
		return "process:renditions"
	}
	return fmt.Sprintf("process:renditions:%d", index)
}

// NewRenditionWorker builds one rendition worker for the host.
func NewRenditionWorker(p JobParams, runtimes *processing.RenditionRuntimeRegistry, owner string) (*processing.RenditionWorker, error) {
	worker, err := processing.NewRenditionWorker(processing.RenditionWorkerConfig{
		Catalog: p.Catalog, Blobs: p.Blobs, Runtime: runtimes, Gate: p.Host.Gate,
		Owner: owner, LeaseDuration: 5 * time.Minute,
		IdleDelay: p.Host.IdleDelay, Logger: p.Host.Logger, Clock: p.Host.Clock,
	})
	if err != nil {
		return nil, fmt.Errorf("configuring rendition worker: %w", err)
	}
	return worker, nil
}

// NewRenditionJobs declares the rendition worker when a provider adapter is
// bound, so a host never reports rendition work that cannot happen.
func NewRenditionJobs(p JobParams, service *processing.Service) ([]jobs.Job, error) {
	runtimes := service.RenditionRuntimes()
	if !runtimes.Ready() {
		return nil, nil
	}
	worker, err := NewRenditionWorker(p, runtimes, p.Host.Owners.Renditions)
	if err != nil {
		return nil, err
	}
	return []jobs.Job{jobs.Worker(RenditionsJobName(0), worker.Run)}, nil
}

// NewMediaContinuationJob finishes media publications a request started.
func NewMediaContinuationJob(p JobParams, service *processing.Service) jobs.Job {
	continuations := &processing.Backfill[store.MediaPublicationReceipt]{
		Name: "media-continuations", Page: 50, IdleDelay: p.Host.IdleDelay,
		WriteRevision: p.Catalog.WriteRevision,
		List:          service.MediaProcessingTargets,
		Key:           func(receipt store.MediaPublicationReceipt) string { return receipt.OperationID },
		Process:       service.ContinueMediaProcessing,
		Logger:        p.Host.Logger,
	}
	return jobs.Worker("process:media-continuations", continuations.Run)
}

// VectorIndexRetryable reports whether a failed index build may be retried.
// Corrupt or fenced physical storage does not heal on a retry.
func VectorIndexRetryable(err error) bool {
	return !errors.Is(err, packstore.ErrPhysicalCorrupt) && !errors.Is(err, packstore.ErrStoreFenced)
}

// NewVectorIndexJob keeps the vector indexes current with their vector sets.
func NewVectorIndexJob(p JobParams) (jobs.Job, error) {
	catalog, blobs := p.Catalog, p.Blobs
	worker, err := processing.NewIndexWorker(processing.IndexWorkerConfig{
		Mutate:    p.Host.Gate.MutateContext,
		Retryable: VectorIndexRetryable,
		ReadVectorSet: func(ctx context.Context, member store.VectorIndexMember) ([]byte, error) {
			return catalog.ReadVectorIndexVectorSet(ctx, blobs, member)
		},
		Catalog: catalog, Owner: p.Host.Owners.VectorIndexes, BuildLease: 30 * time.Minute,
		ReaderLease: 5 * time.Minute, IdleDelay: time.Second,
	})
	if err != nil {
		return jobs.Job{}, fmt.Errorf("configuring vector index worker: %w", err)
	}
	return jobs.Worker("process:vector-indexes", worker.Run), nil
}

// NewEmbeddingJobs declares the embedding worker when an embedding runtime is
// bound. Without one, durable embedding work stays untouched.
func NewEmbeddingJobs(p JobParams, service *processing.Service) ([]jobs.Job, error) {
	runtimes := service.EmbeddingRuntimes()
	if !runtimes.Ready() {
		return nil, nil
	}
	worker, err := processing.NewEmbeddingWorker(processing.EmbeddingWorkerConfig{
		Catalog: p.Catalog, Authority: p.Catalog, Blobs: p.Blobs, GenerationBlobs: p.Blobs,
		Runtime: runtimes, Gate: p.Host.Gate, Owner: p.Host.Owners.Embeddings,
		LeaseDuration: 5 * time.Minute, IdleDelay: p.Host.IdleDelay,
		RetryLimit: 3, RetryBaseDelay: time.Second, MaxRetryDelay: 30 * time.Second,
		AttemptLifetime: 30 * time.Minute, MaxRows: 100_000,
		MaxDimensions: 1_048_576, MaxVectorBlobBytes: 64 << 20,
		DescriptorFingerprints: runtimes.Fingerprints(),
	})
	if err != nil {
		return nil, fmt.Errorf("configuring embedding worker: %w", err)
	}
	return []jobs.Job{jobs.Worker("process:embeddings", worker.Run)}, nil
}
