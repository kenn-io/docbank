// Package backupapp adapts docbank's logical schema and mixed blob store to
// Kit's application-neutral backup engine.
package backupapp

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"strings"

	"go.kenn.io/kit/backup"
	"go.kenn.io/kit/packstore"

	"go.kenn.io/docbank/internal/store"
)

// Stats is the representation-neutral fidelity payload recorded in each
// snapshot. Physical pack rows are deliberately excluded: restore may choose a
// different loose/packed representation while preserving the same archive.
type Stats struct {
	Nodes                int64                     `json:"nodes"`
	Files                int64                     `json:"files"`
	Directories          int64                     `json:"directories"`
	TrashedNodes         int64                     `json:"trashed_nodes"`
	Blobs                int64                     `json:"blobs"`
	BlobBytes            int64                     `json:"blob_bytes"`
	ContentVersions      int64                     `json:"content_versions"`
	Ingests              int64                     `json:"ingests"`
	Provenance           int64                     `json:"provenance"`
	Tags                 int64                     `json:"tags"`
	NodeTags             int64                     `json:"node_tags"`
	ExtractedText        int64                     `json:"extracted_text"`
	Coverage             *BackupCoverage           `json:"coverage,omitempty"`
	DerivativeAuthority  *DerivativeAuthorityStats `json:"derivative_authority,omitempty"`
	CR2PreviewsRefreshed bool                      `json:"cr2_previews_refreshed,omitzero"`
}

type rowQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

var authorizedContentRowsQuery = store.BackupBlobAuthorityCTE() + `
SELECT b.hash,b.size FROM blobs b
JOIN backup_authorized_blobs a ON a.hash=b.hash
ORDER BY b.hash`

var authorizedContentStatsQuery = store.BackupBlobAuthorityCTE() + `
SELECT COUNT(*),COALESCE(SUM(b.size),0) FROM blobs b
JOIN backup_authorized_blobs a ON a.hash=b.hash`

var authorizedExtractedTextStatsQuery = store.BackupBlobAuthorityCTE() + `
SELECT COUNT(*) FROM extracted_text e
JOIN backup_authorized_blobs a ON a.hash=e.blob_hash`

const restoredContentStatsQuery = `SELECT COUNT(*),COALESCE(SUM(size),0) FROM blobs`

const restoredExtractedTextStatsQuery = `SELECT COUNT(*) FROM extracted_text`

// statsScope selects the blob population each fidelity number describes.
// Capture scopes blob and extracted-text counts to catalog authority so a
// snapshot never claims unreferenced provider output. Restore recomputes over
// exactly the tables the snapshot's own metadata stream rebuilt: scoped
// snapshots carry only authorized rows, so the full-table recount matches the
// scoped manifest, while pre-scope v1 snapshots carried every row and keep
// restoring against their unscoped recorded stats.
type statsScope struct {
	coverage      bool
	blobs         string
	extractedText string
}

var captureStatsScope = statsScope{
	coverage: true,
	blobs:    authorizedContentStatsQuery, extractedText: authorizedExtractedTextStatsQuery,
}

var restoredStatsScope = statsScope{
	blobs: restoredContentStatsQuery, extractedText: restoredExtractedTextStatsQuery,
}

func computeStats(ctx context.Context, q rowQuerier, scope statsScope, postgres bool) (Stats, error) {
	var stats Stats
	counts := []struct {
		dst   *int64
		query string
	}{
		{&stats.Nodes, `SELECT COUNT(*) FROM nodes`},
		{&stats.Files, `SELECT COUNT(*) FROM nodes WHERE kind = 'file'`},
		{&stats.Directories, `SELECT COUNT(*) FROM nodes WHERE kind = 'dir'`},
		{&stats.TrashedNodes, `SELECT COUNT(*) FROM nodes WHERE trashed_at IS NOT NULL`},
		{&stats.ContentVersions, `SELECT COUNT(*) FROM content_versions`},
		{&stats.Ingests, `SELECT COUNT(*) FROM ingests`},
		{&stats.Provenance, `SELECT COUNT(*) FROM provenance`},
		{&stats.Tags, `SELECT COUNT(*) FROM tags`},
		{&stats.NodeTags, `SELECT COUNT(*) FROM node_tags`},
	}
	for _, count := range counts {
		if err := q.QueryRowContext(ctx, count.query).Scan(count.dst); err != nil {
			return Stats{}, fmt.Errorf("backupapp: stats query %q: %w", count.query, err)
		}
	}
	if err := q.QueryRowContext(ctx, scope.blobs).Scan(
		&stats.Blobs, &stats.BlobBytes,
	); err != nil {
		return Stats{}, fmt.Errorf("backupapp: blob stats: %w", err)
	}
	if err := q.QueryRowContext(ctx, scope.extractedText).Scan(&stats.ExtractedText); err != nil {
		return Stats{}, fmt.Errorf("backupapp: extracted text stats: %w", err)
	}
	derivatives, hasDerivatives, err := computeDerivativeAuthorityStats(ctx, q, postgres)
	if err != nil {
		return Stats{}, err
	}
	if hasDerivatives {
		stats.DerivativeAuthority = derivatives
	}
	if scope.coverage {
		coverage, err := computeCoverage(ctx, q)
		if err != nil {
			return Stats{}, err
		}
		stats.Coverage = coverage
	}
	return stats, nil
}

// App implements backup.App for docbank.
type App struct {
	version      string
	restoreStats *Stats
}

var _ backup.App = (*App)(nil)

func New(version string) *App { return &App{version: version} }

// Create captures Docbank's logical JSONL metadata and catalog-authorized blob
// streams. The wrapper owns both adapters so ordinary callers cannot
// accidentally fall back to SQLite page capture or loose-path reads.
func Create(
	ctx context.Context,
	repo *backup.Repo,
	version string,
	metadata *store.Store,
	blobs BlobStreamer,
	opts backup.CreateOptions,
) (*backup.Manifest, error) {
	if strings.HasPrefix(opts.Tag, scheduledTagPrefix) {
		return nil, ErrReservedScheduledTag
	}
	return create(ctx, repo, version, metadata, blobs, opts)
}

// CreateScheduled captures a recovery point managed by scheduled retention.
func CreateScheduled(
	ctx context.Context,
	repo *backup.Repo,
	version string,
	metadata *store.Store,
	blobs BlobStreamer,
	opts backup.CreateOptions,
) (*backup.Manifest, error) {
	opts.Tag = ScheduledTag(metadata.VaultID())
	return create(ctx, repo, version, metadata, blobs, opts)
}

func create(
	ctx context.Context,
	repo *backup.Repo,
	version string,
	metadata *store.Store,
	blobs BlobStreamer,
	opts backup.CreateOptions,
) (*backup.Manifest, error) {
	if opts.MetadataSource != nil || opts.ContentSource != nil || opts.DBPath != "" {
		return nil, errors.New("backupapp: create options must not supply metadata or content sources")
	}
	if opts.SQLiteOpener != nil {
		return nil, errors.New("backupapp: create options must not supply a SQLite opener")
	}
	self, err := installationOwner(ctx, metadata)
	if err != nil {
		return nil, err
	}
	if opts.Freezer == nil {
		opts.Freezer = backup.NoopFreezeCoordinator{}
	}
	opts.Freezer = ownerFence{FreezeCoordinator: opts.Freezer, repo: repo, self: self}
	opts.MetadataSource = NewMetadataSource(metadata)
	opts.ContentSource = NewContentSource(blobs)
	opts.SQLiteOpener = SQLiteOpener(metadata.SQLiteDriver())
	beforeCaptureLock()
	manifest, err := backup.Create(ctx, repo, New(version), opts)
	if err != nil {
		return nil, fmt.Errorf("backupapp: creating snapshot: %w", err)
	}
	return manifest, nil
}

// beforeCaptureLock lets tests move ownership after a capture starts and
// before Kit locks the repository.
var beforeCaptureLock = func() {}

func (a *App) FrozenView(session *backup.FrozenSession) backup.FrozenView {
	return &frozenView{tx: session.Tx()}
}

func (a *App) DBFileName() string        { return "docbank.db" }
func (a *App) ContentDirName() string    { return "blobs" }
func (a *App) PackFileExtension() string { return packstore.PackExt }
func (a *App) Version() string           { return a.version }
func (a *App) ExcludedPaths() []string {
	return []string{
		"config.toml", "lane-controls.json", "logs/", "miss-log/", "vault.lock", "launch.lock", "daemon.*.json",
		"web-launch/", "web-downloads/", "web-photo-imports/", "blobs/tmp/",
	}
}

type frozenView struct {
	tx       rowQuerier
	postgres bool
	vault    *store.Store // nil when the capture has no vault directory
}

func (v *frozenView) ContentInfo(ctx context.Context) (*backup.ContentInfo, error) {
	rows, err := v.tx.QueryContext(ctx, authorizedContentRowsQuery)
	if err != nil {
		return nil, fmt.Errorf("backupapp: listing frozen blobs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var refs []backup.ContentRef
	for rows.Next() {
		var ref backup.ContentRef
		if err := rows.Scan(&ref.Hash, &ref.Size); err != nil {
			return nil, fmt.Errorf("backupapp: scanning frozen blob: %w", err)
		}
		if _, err := packstore.ParseHash(ref.Hash); err != nil {
			return nil, fmt.Errorf("backupapp: frozen blob hash %q: %w", ref.Hash, err)
		}
		if ref.Size < 0 {
			return nil, fmt.Errorf("backupapp: frozen blob %s has negative size %d", ref.Hash, ref.Size)
		}
		refs = append(refs, ref)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("backupapp: frozen blob rows: %w", err)
	}
	return &backup.ContentInfo{Refs: refs, Rows: int64(len(refs))}, nil
}

func (v *frozenView) Stats(ctx context.Context) (jsontext.Value, error) {
	stats, err := v.captureStats(ctx)
	if err != nil {
		return nil, err
	}
	return json.Marshal(stats)
}

func (v *frozenView) captureStats(ctx context.Context) (Stats, error) {
	stats, err := computeStats(ctx, v.tx, captureStatsScope, v.postgres)
	if err != nil || v.vault == nil {
		return stats, err
	}
	stats.CR2PreviewsRefreshed, err = v.vault.CR2PreviewsRefreshed(ctx)
	return stats, err
}

func (a *App) RestoredContentPaths(ctx context.Context, db *sql.DB) (map[string][]string, error) {
	return restoredContentPaths(ctx, db, false)
}

func restoredContentPaths(ctx context.Context, db *sql.DB, allowPackedRestore bool) (map[string][]string, error) {
	if !allowPackedRestore {
		var packed bool
		if err := db.QueryRowContext(ctx, `
			SELECT EXISTS(SELECT 1 FROM blob_pack_entries)
			    OR EXISTS(SELECT 1 FROM blob_packs)`).Scan(&packed); err != nil {
			return nil, fmt.Errorf("backupapp: checking restored pack authority: %w", err)
		}
		if packed {
			return nil, errors.New("backupapp: snapshot contains packed blob authority; use backupapp.Restore")
		}
	}
	// The restored database is rebuilt from the snapshot's own metadata
	// stream, which capture already scoped to catalog authority. Recomputing
	// over its complete blobs table therefore matches scoped snapshots while
	// pre-scope v1 snapshots, whose streams carried every blob row, keep the
	// placement and count fidelity their manifests recorded.
	rows, err := db.QueryContext(ctx, `SELECT hash FROM blobs ORDER BY hash`)
	if err != nil {
		return nil, fmt.Errorf("backupapp: listing restored blobs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	paths := make(map[string][]string)
	for rows.Next() {
		var hash string
		if err := rows.Scan(&hash); err != nil {
			return nil, fmt.Errorf("backupapp: scanning restored blob: %w", err)
		}
		parsed, err := packstore.ParseHash(hash)
		if err != nil {
			return nil, fmt.Errorf("backupapp: restored blob hash %q: %w", hash, err)
		}
		paths[hash] = []string{parsed.String()[:2] + "/" + parsed.String()}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("backupapp: restored blob rows: %w", err)
	}
	return paths, nil
}

func (a *App) RestoredStats(ctx context.Context, db *sql.DB) (jsontext.Value, error) {
	stats, err := computeStats(ctx, db, a.restoredScope(), false)
	if err != nil {
		return nil, err
	}
	if stats.Coverage != nil {
		stats.Coverage.Excluded = a.restoreStats.Coverage.Excluded
	}
	stats.CR2PreviewsRefreshed = a.restoreStats.CR2PreviewsRefreshed
	return json.Marshal(stats)
}

func (a *App) restoredScope() statsScope {
	scope := restoredStatsScope
	scope.coverage = a.restoreStats.Coverage != nil
	return scope
}

func (a *App) CheckManifest(manifest *backup.Manifest) []string {
	stats, err := ParseStats(manifest.Stats)
	var problems []string
	if unsupported, ok := errors.AsType[*UnsupportedCoverageVersionError](err); ok {
		// Base statistics remain readable; only the coverage payload needs a newer reader.
		problems = append(problems, unsupported.Error()+"; upgrade Docbank to verify this snapshot")
	} else if err != nil {
		return []string{fmt.Sprintf("manifest stats unreadable: %v", err)}
	}
	if stats.Blobs != manifest.Attachments.Blobs {
		problems = append(problems, fmt.Sprintf("stats.blobs %d != attachments.blobs %d",
			stats.Blobs, manifest.Attachments.Blobs))
	}
	if stats.BlobBytes != manifest.Attachments.BlobBytes {
		problems = append(problems, fmt.Sprintf("stats.blob_bytes %d != attachments.blob_bytes %d",
			stats.BlobBytes, manifest.Attachments.BlobBytes))
	}
	if stats.Blobs != manifest.Attachments.Rows {
		problems = append(problems, fmt.Sprintf("stats.blobs %d != attachments.rows %d",
			stats.Blobs, manifest.Attachments.Rows))
	}
	return problems
}

// UnsupportedCoverageVersionError identifies coverage a reader cannot interpret.
type UnsupportedCoverageVersionError struct{ Version int }

func (e *UnsupportedCoverageVersionError) Error() string {
	return fmt.Sprintf("backupapp: unsupported backup coverage version %d", e.Version)
}

func ParseStats(raw jsontext.Value) (Stats, error) {
	// Decode base statistics separately so a future coverage version can change
	// everything in its object except the version number.
	type baseStats Stats
	var envelope struct {
		baseStats

		Coverage jsontext.Value `json:"coverage"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return Stats{}, fmt.Errorf("backupapp: parsing manifest stats: %w", err)
	}
	stats := Stats(envelope.baseStats)
	if len(envelope.Coverage) == 0 || string(envelope.Coverage) == "null" {
		return stats, nil
	}
	var header struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal(envelope.Coverage, &header); err != nil {
		return Stats{}, fmt.Errorf("backupapp: parsing coverage version: %w", err)
	}
	if header.Version < 1 {
		return Stats{}, fmt.Errorf("backupapp: coverage version %d is invalid; versions start at 1", header.Version)
	}
	if header.Version != 1 {
		return stats, &UnsupportedCoverageVersionError{Version: header.Version}
	}
	if err := json.Unmarshal(envelope.Coverage, &stats.Coverage); err != nil {
		return Stats{}, fmt.Errorf("backupapp: parsing coverage: %w", err)
	}
	return stats, nil
}

// ParseSummaryStats preserves base statistics when coverage requires a newer reader.
func ParseSummaryStats(raw jsontext.Value) (Stats, string, error) {
	stats, err := ParseStats(raw)
	if unsupported, ok := errors.AsType[*UnsupportedCoverageVersionError](err); ok {
		return stats, unsupported.Error(), nil
	}
	return stats, "", err
}

// BlobStreamer is the verified mixed loose/packed read surface backup capture
// needs. Kit must consume the returned stream through verified EOF before its
// bytes can enter an archive.
type BlobStreamer interface {
	OpenStreamContext(ctx context.Context, hash string) (packstore.VerifiedReadCloser, int64, error)
}

// ContentSource adapts docbank's catalog-authorized mixed store to backup.
type ContentSource struct{ blobs BlobStreamer }

var _ backup.ContentSource = (*ContentSource)(nil)

func NewContentSource(blobs BlobStreamer) *ContentSource { return &ContentSource{blobs: blobs} }

func (s *ContentSource) Open(ctx context.Context, ref backup.ContentRef) (io.ReadCloser, error) {
	if s == nil || s.blobs == nil {
		return nil, errors.New("backupapp: content source has no blob store")
	}
	reader, _, err := s.blobs.OpenStreamContext(ctx, ref.Hash)
	if err != nil {
		return nil, fmt.Errorf("backupapp: opening content %s: %w", ref.Hash, err)
	}
	return reader, nil
}
