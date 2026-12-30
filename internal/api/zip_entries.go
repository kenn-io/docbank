package api

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	lru "github.com/hashicorp/golang-lru/v2"
	"go.kenn.io/kit/packstore"
	"golang.org/x/sync/singleflight"

	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/mailbox"
	"go.kenn.io/docbank/internal/productionstore"
)

type ZIPEntryPage struct {
	Items  []mailbox.ArchiveEntry `json:"items"`
	Total  int                    `json:"total"`
	Limit  int                    `json:"limit"`
	Offset int                    `json:"offset"`
}

var errZIPListingCanceled = errors.New("ZIP directory load canceled")
var errZIPEntryDamaged = errors.New("ZIP entry is damaged")

type zipDirectories struct {
	blobs *blob.Store
	cache *lru.Cache[string, []mailbox.ArchiveEntry]
	loads singleflight.Group
}

func newZIPDirectories(blobs *blob.Store) *zipDirectories {
	cache, err := lru.New[string, []mailbox.ArchiveEntry](4)
	if err != nil {
		panic(err)
	}
	return &zipDirectories{blobs: blobs, cache: cache}
}

// Callers must resolve the requested version before consulting the cache.
// A directory contains no open handles and cannot authorize a content read.
func (z *zipDirectories) list(ctx context.Context, v corestore.ContentVersion) ([]mailbox.ArchiveEntry, *Error) {
	if v.Size > productionstore.MailboxContainerBytes {
		return nil, NewError(http.StatusRequestEntityTooLarge, "zip_limit", "ZIP archives are limited to 256 GiB")
	}
	if entries, ok := z.cache.Get(v.BlobHash); ok {
		return entries, nil
	}
	for {
		done := z.loads.DoChan(v.BlobHash, func() (any, error) {
			entries, err := z.load(ctx, v)
			if ctx.Err() != nil {
				return nil, errZIPListingCanceled
			}
			return entries, err
		})
		select {
		case <-ctx.Done():
			return nil, NewError(http.StatusRequestTimeout, "canceled", "ZIP listing canceled")
		case result := <-done:
			// A canceled leader must not poison a concurrent reader.
			if errors.Is(result.Err, errZIPListingCanceled) && ctx.Err() == nil {
				continue
			}
			if problem, ok := errors.AsType[*Error](result.Err); ok {
				return nil, problem
			}
			entries, ok := result.Val.([]mailbox.ArchiveEntry)
			if result.Err != nil || !ok {
				return nil, NewError(http.StatusInternalServerError, "internal", "could not verify the archive (run docbank verify)")
			}
			return entries, nil
		}
	}
}

func (z *zipDirectories) load(ctx context.Context, v corestore.ContentVersion) ([]mailbox.ArchiveEntry, error) {
	if entries, ok := z.cache.Get(v.BlobHash); ok {
		return entries, nil
	}
	source, size, err := z.blobs.OpenSeekableContext(ctx, v.BlobHash)
	if err != nil {
		return nil, err
	}
	defer func() { _ = source.Close() }()
	if size != v.Size {
		return nil, errors.New("ZIP size disagrees with the selected version")
	}
	if err := blob.VerifySeekableSource(ctx, source, v.BlobHash, size); err != nil {
		return nil, err
	}
	entries, err := mailbox.ListArchive(ctx, &blob.SeekReaderAt{Seeker: source}, size)
	if errors.Is(err, productionstore.ErrMailboxLimit) {
		return nil, NewError(http.StatusRequestEntityTooLarge, "zip_limit", "ZIP directory exceeds the 8 MiB limit")
	}
	if err != nil {
		return nil, NewError(http.StatusUnprocessableEntity, "zip_invalid", "the selected version has an invalid ZIP directory")
	}
	z.cache.Add(v.BlobHash, entries)
	return entries, nil
}

func (z *zipDirectories) find(ctx context.Context, v corestore.ContentVersion, path string) (mailbox.ArchiveEntry, *Error) {
	entries, problem := z.list(ctx, v)
	if problem != nil {
		return mailbox.ArchiveEntry{}, problem
	}
	for _, entry := range entries {
		if entry.Path != path {
			continue
		}
		if entry.Ambiguous {
			return entry, NewError(http.StatusConflict, "zip_entry_ambiguous", "multiple ZIP entries have this path")
		}
		if entry.Unsupported || entry.Directory {
			return entry, NewError(http.StatusUnprocessableEntity, "zip_entry_unsupported", "only unencrypted stored or deflated regular files can be opened")
		}
		return entry, nil
	}
	return mailbox.ArchiveEntry{}, NewError(http.StatusNotFound, "zip_entry_not_found", "the ZIP entry was not found")
}

// Verify drains the rest of the archive, including bytes after this entry.
// Neither a ticket nor a digest trailer may be published before it succeeds.
func streamZIPEntry(ctx context.Context, dst io.Writer, stream packstore.VerifiedReadCloser, entry mailbox.ArchiveEntry) ([]byte, error) {
	digest := sha256.New()
	if err := mailbox.CopyArchiveEntry(ctx, io.MultiWriter(dst, digest), stream, entry); err != nil {
		if errors.Is(err, zip.ErrFormat) || errors.Is(err, zip.ErrChecksum) || errors.Is(err, zip.ErrAlgorithm) {
			if verifyErr := stream.Verify(); verifyErr != nil {
				return nil, fmt.Errorf("verify ZIP archive: %w", verifyErr)
			}
			if stream.Verified() {
				return nil, errZIPEntryDamaged
			}
		}
		return nil, err
	}
	if err := stream.Verify(); err != nil {
		return nil, fmt.Errorf("verify ZIP archive: %w", err)
	}
	if !stream.Verified() {
		return nil, errors.New("incomplete ZIP verification")
	}
	return digest.Sum(nil), nil
}

func registerZIPRoutes(api huma.API, d Deps, directories *zipDirectories) {
	const route = "/api/v1/versions/{version_id}/zip-entries"
	type output struct{ Body ZIPEntryPage }
	huma.Register(api, huma.Operation{
		OperationID: "listZIPEntries", Method: http.MethodGet, Path: route,
		Summary: "List sanitized ZIP entries in central directory order",
	}, func(ctx context.Context, in *struct {
		VersionID string `path:"version_id"`
		Limit     int    `query:"limit" default:"100" minimum:"1" maximum:"1000"`
		Offset    int    `query:"offset" default:"0" minimum:"0"`
	}) (*output, error) {
		version, err := d.Store.ContentVersionByID(ctx, in.VersionID)
		if err != nil {
			return nil, FromStoreError(err)
		}
		entries, problem := directories.list(ctx, version)
		if problem != nil {
			return nil, problem
		}
		start := min(in.Offset, len(entries))
		return &output{Body: ZIPEntryPage{
			Items: entries[start:min(start+in.Limit, len(entries))],
			Total: len(entries), Limit: in.Limit, Offset: in.Offset,
		}}, nil
	})

	responses := contentResponses()
	responses["200"].Description = "Entry bytes with archive identity headers and the verified entry SHA-256 trailer"
	huma.Register(api, huma.Operation{
		OperationID: "getZIPEntryContent", Method: http.MethodGet, Path: route + "/content",
		Summary:   "Stream one ZIP entry by its unique sanitized path",
		Responses: responses,
	}, func(ctx context.Context, in *struct {
		VersionID string `path:"version_id"`
		Path      string `query:"path" required:"true" minLength:"1"`
	}) (*huma.StreamResponse, error) {
		version, err := d.Store.ContentVersionByID(ctx, in.VersionID)
		if err != nil {
			return nil, FromStoreError(err)
		}
		entry, problem := directories.find(ctx, version, in.Path)
		if problem != nil {
			return nil, problem
		}
		stream, size, err := d.Blobs.OpenStreamContext(ctx, version.BlobHash)
		if err != nil || size != version.Size {
			if stream != nil {
				_ = stream.Close()
			}
			return nil, NewError(http.StatusInternalServerError, "internal", "could not open the archive (run docbank verify)")
		}
		return &huma.StreamResponse{Body: func(hctx huma.Context) {
			defer func() { _ = stream.Close() }()
			setContentVersionHeaders(hctx, version)
			hctx.SetHeader("Content-Type", "application/octet-stream")
			hctx.SetHeader("X-Content-Type-Options", "nosniff")
			hctx.SetStatus(http.StatusOK)
			digest, err := streamZIPEntry(ctx, hctx.BodyWriter(), stream, entry)
			if err != nil {
				panic(http.ErrAbortHandler)
			}
			hctx.SetHeader("Content-Digest", contentDigest(digest))
		}}, nil
	})
}
