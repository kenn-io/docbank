package backupapp

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"go.kenn.io/kit/backup"
	"go.kenn.io/kit/packstore"

	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/store"
	docsqlite "go.kenn.io/docbank/sqlite"
)

// packedRestoreTarget supplies docbank's storage policy and catalog adapter to
// Kit while it restores into an unpublished target database.
type packedRestoreTarget struct {
	coordinator *packstore.Coordinator
	limits      packstore.Limits
}

var _ backup.PackedContentTarget = (*packedRestoreTarget)(nil)

type packedRestoreApp struct{ *App }

var _ backup.App = (*packedRestoreApp)(nil)

type retainedRestoreCoordinator struct {
	backup.RestoreTargetCoordinator

	lease backup.RestoreTargetLease
}

func (c *retainedRestoreCoordinator) AcquireRestoreTarget(
	ctx context.Context, root *os.Root,
) (backup.RestoreTargetLease, error) {
	lease, err := c.RestoreTargetCoordinator.AcquireRestoreTarget(ctx, root)
	if err != nil {
		return nil, fmt.Errorf("backupapp: retaining restore target: %w", err)
	}
	c.lease = lease
	return retainedRestoreLease{}, nil
}

func (c *retainedRestoreCoordinator) release() error {
	if c.lease == nil {
		return nil
	}
	err := c.lease.Release()
	c.lease = nil
	if err != nil {
		return fmt.Errorf("backupapp: releasing retained restore target: %w", err)
	}
	return nil
}

type retainedRestoreLease struct{}

func (retainedRestoreLease) Release() error { return nil }

func (a *packedRestoreApp) RestoredContentPaths(
	ctx context.Context, db *sql.DB,
) (map[string][]string, error) {
	return restoredContentPaths(ctx, db, true)
}

func newPackedRestoreTarget() *packedRestoreTarget {
	return &packedRestoreTarget{
		coordinator: packstore.NewCoordinator(),
		limits:      blob.StorageLimits(),
	}
}

// Restore restores a snapshot with docbank's packed-storage policy. It owns the
// application adapter and packed target as one operation so callers cannot
// accidentally authorize captured pack metadata while omitting catalog
// replacement from Kit's restore options.
func Restore(
	ctx context.Context, repo *backup.Repo, version string, opts backup.RestoreOptions,
) (*backup.RestoreResult, error) {
	return RestoreWithDriver(ctx, repo, version, store.DefaultSQLiteDriver(), opts)
}

// RestoreWithDriver restores through one SQLite adapter for metadata import,
// Kit proof queries, and packed-catalog publication.
func RestoreWithDriver(
	ctx context.Context,
	repo *backup.Repo,
	version string,
	driver docsqlite.Driver,
	opts backup.RestoreOptions,
) (*backup.RestoreResult, error) {
	return RestoreWithPlacement(
		ctx, repo, version, driver, opts, RestorePlacementOptions{},
	)
}

// RestoreWithPlacement restores through one SQLite adapter and optionally
// reconstructs explicitly mapped source placement while the caller retains
// target coordination.
func RestoreWithPlacement(
	ctx context.Context,
	repo *backup.Repo,
	version string,
	driver docsqlite.Driver,
	opts backup.RestoreOptions,
	placement RestorePlacementOptions,
) (*backup.RestoreResult, error) {
	return restoreWithPlacement(ctx, repo, version, driver, opts, placement, nil)
}

func restoreWithPlacement(
	ctx context.Context,
	repo *backup.Repo,
	version string,
	driver docsqlite.Driver,
	opts backup.RestoreOptions,
	placement RestorePlacementOptions,
	metadataCopy io.Writer,
) (*backup.RestoreResult, error) {
	if opts.PackedContent != nil {
		return nil, errors.New("backupapp: restore options must not supply packed content policy")
	}
	if opts.MetadataRestorer != nil {
		return nil, errors.New("backupapp: restore options must not supply a metadata restorer")
	}
	if opts.SQLiteOpener != nil {
		return nil, errors.New("backupapp: restore options must not supply a SQLite opener")
	}
	if opts.AuxiliaryTarget != nil {
		return nil, errors.New("backupapp: restore options must not supply an auxiliary target")
	}
	if opts.BeforePublication != nil {
		return nil, errors.New("backupapp: restore options must not supply a publication callback")
	}
	if err := docsqlite.Validate(driver); err != nil {
		return nil, fmt.Errorf("backupapp: restore SQLite driver: %w", err)
	}
	var retainedCoordinator *retainedRestoreCoordinator
	if opts.TargetCoordinator != nil {
		retainedCoordinator = &retainedRestoreCoordinator{
			RestoreTargetCoordinator: opts.TargetCoordinator,
		}
		opts.TargetCoordinator = retainedCoordinator
	}
	opts.SQLiteOpener = SQLiteOpener(driver)
	opts.MetadataRestorer = metadataRestorer{driver: driver, copyTo: metadataCopy}
	opts.LooseCompression = packstore.LooseCompressionOptions{
		Enabled: true, MinBytes: blob.ManagedLooseCompressionMinBytes,
		MinSavingsPercent: blob.ManagedLooseCompressionMinSavingsPercent,
	}
	var manifest *backup.Manifest
	var selectErr error
	if opts.SnapshotID == "" {
		manifest, selectErr = repo.LatestSnapshot()
	} else {
		manifest, selectErr = repo.LoadManifest(opts.SnapshotID)
	}
	if selectErr != nil {
		return nil, fmt.Errorf("backupapp: selecting restore snapshot: %w", selectErr)
	}
	if manifest == nil {
		return nil, errors.New("backupapp: repository has no snapshots to restore")
	}
	stats, err := ParseStats(manifest.Stats)
	if _, ok := errors.AsType[*UnsupportedCoverageVersionError](err); ok {
		return nil, fmt.Errorf("%w; upgrade Docbank to restore this snapshot", err)
	}
	if err != nil {
		return nil, err
	}
	opts.SnapshotID = manifest.SnapshotID
	restoreApp := New(version)
	restoreApp.restoreStats = &stats
	var sourcePlacement placementManifest
	var app backup.App = restoreApp
	var primaryHandoff *blob.PrimaryRestoreHandoff
	if placement.Map == nil {
		opts.PackedContent = newPackedRestoreTarget()
		app = &packedRestoreApp{App: restoreApp}
	} else {
		var err error
		sourcePlacement, opts.SnapshotID, err = loadPlacementManifest(
			ctx, repo, opts.SnapshotID, app.PackFileExtension(),
		)
		if err != nil {
			return nil, fmt.Errorf("backupapp: loading restore placement: %w", err)
		}
	}
	opts.AuxiliaryTarget = placementRestoreTarget{}
	opts.BeforePublication = func(
		hookCtx context.Context, staged backup.RestorePublicationTarget,
	) error {
		blobsDir := filepath.Join(staged.TargetDir, "blobs")
		if err := RecoverInterruptedPrimaryHandoff(
			hookCtx, staged.TargetDir, driver,
		); err != nil {
			return err
		}
		next, err := restoredPrimaryOwnership(hookCtx, staged.DBPath, driver)
		if err != nil {
			return err
		}
		priorDatabaseDigest, err := restoreDatabaseDigest(
			filepath.Join(staged.TargetDir, "docbank.db"),
		)
		if err != nil {
			return err
		}
		primaryHandoff, err = blob.NewPrimaryRestoreHandoff(
			blobsDir, next, &priorDatabaseDigest,
		)
		if err != nil {
			return err
		}
		if err := primaryHandoff.Prepare(hookCtx); err != nil {
			return err
		}
		if err := recordRestoredState(
			hookCtx, staged, driver, stats,
		); err != nil {
			return err
		}
		// The portable copy rebuilds indexes on its final PostgreSQL catalog.
		if err := verifyRestoredRenditionHeads(
			hookCtx, staged.TargetDir, staged.DBPath, driver, metadataCopy == nil,
		); err != nil {
			return err
		}
		if placement.Map == nil {
			return nil
		}
		return applyRestorePlacement(
			hookCtx, staged.TargetDir, staged.DBPath,
			driver, sourcePlacement, placement,
		)
	}
	result, restoreErr := backup.Restore(ctx, repo, app, opts)
	if restoreErr != nil {
		if primaryHandoff != nil {
			// Restore can fail during cleanup after publishing the database.
			// Reconcile against that database rather than assuming a rollback.
			restoreErr = errors.Join(
				restoreErr, RecoverInterruptedPrimaryHandoff(
					context.WithoutCancel(ctx), opts.TargetDir, driver,
				),
			)
		}
	} else if primaryHandoff != nil {
		if err := primaryHandoff.Commit(context.WithoutCancel(ctx), func(replaced bool) error {
			return store.FinishRestoreLaneControls(opts.TargetDir, replaced)
		}); err != nil {
			restoreErr = fmt.Errorf("backupapp: completing primary restore handoff: %w", err)
		}
	}
	if retainedCoordinator != nil {
		restoreErr = errors.Join(restoreErr, retainedCoordinator.release())
	}
	if restoreErr != nil {
		if result == nil {
			return nil, fmt.Errorf("backupapp: restoring snapshot: %w", restoreErr)
		}
		return result, restoreErr
	}
	return result, nil
}

// recordRestoredState records what only the restore knows before publication:
// where loose content landed, and whether the vault's CR2 refresh already ran.
func recordRestoredState(
	ctx context.Context, staged backup.RestorePublicationTarget,
	driver docsqlite.Driver, stats Stats,
) error {
	if err := recordRestoredLooseContent(ctx, staged.DBPath, driver, staged.LooseContent); err != nil {
		return err
	}
	if !stats.CR2PreviewsRefreshed {
		return nil
	}
	return markRestoredCR2Refresh(ctx, staged, driver)
}

func markRestoredCR2Refresh(
	ctx context.Context, staged backup.RestorePublicationTarget, driver docsqlite.Driver,
) (retErr error) {
	metadata, err := store.OpenForRestore(ctx, staged.DBPath, driver)
	if err != nil {
		return fmt.Errorf("backupapp: opening restored preview catalog: %w", err)
	}
	defer func() {
		retErr = errors.Join(retErr, metadata.Close())
	}()
	if err := metadata.MarkCR2PreviewsRefreshed(ctx, staged.TargetDir); err != nil {
		return fmt.Errorf("backupapp: recording restored CR2 preview refresh: %w", err)
	}
	return nil
}

func recordRestoredLooseContent(
	ctx context.Context, databasePath string, driver docsqlite.Driver,
	loose []packstore.WriteResult,
) (retErr error) {
	if len(loose) == 0 {
		return nil
	}
	metadata, err := store.OpenForRestore(ctx, databasePath, driver)
	if err != nil {
		return fmt.Errorf("backupapp: opening restored loose content catalog: %w", err)
	}
	defer func() {
		retErr = errors.Join(retErr, metadata.Close())
	}()
	if err := metadata.RecordRestoredLooseContent(ctx, loose); err != nil {
		return fmt.Errorf("backupapp: recording restored loose content: %w", err)
	}
	return nil
}

func verifyRestoredRenditionHeads(
	ctx context.Context, target, databasePath string, driver docsqlite.Driver, rebuildIndexes bool,
) (retErr error) {
	metadata, err := store.OpenForRestore(ctx, databasePath, driver)
	if err != nil {
		return fmt.Errorf("backupapp: opening restored rendition catalog: %w", err)
	}
	defer func() {
		retErr = errors.Join(retErr, metadata.Close())
	}()
	if err := metadata.VerifyRestoredRenditionBlobAuthority(ctx); err != nil {
		return fmt.Errorf("backupapp: verifying restored rendition authority: %w", err)
	}
	physical, err := blob.NewPreparedRestoreReader(
		store.NewPackCatalog(metadata), filepath.Join(target, "blobs"),
	)
	if err != nil {
		return fmt.Errorf("backupapp: opening restored rendition storage: %w", err)
	}
	defer func() {
		retErr = errors.Join(retErr, physical.Close())
	}()
	if err := metadata.VerifyRestoredRenditionBlobBytes(ctx, physical); err != nil {
		return fmt.Errorf("backupapp: verifying restored rendition bytes: %w", err)
	}
	if !rebuildIndexes {
		return nil
	}
	return rebuildRestoredProjections(ctx, metadata, physical)
}

func rebuildRestoredProjections(ctx context.Context, metadata *store.Store, physical store.RenditionBlobReader) error {
	if err := processing.RebuildDocumentEvents(ctx, metadata); err != nil {
		return fmt.Errorf("backupapp: rebuilding restored timeline index: %w", err)
	}
	if err := processing.RebuildDocumentPeople(ctx, metadata); err != nil {
		return fmt.Errorf("backupapp: rebuilding restored person index: %w", err)
	}
	if err := metadata.RebuildRenditionLexicalProjection(ctx); err != nil {
		return fmt.Errorf("backupapp: rebuilding restored lexical projection: %w", err)
	}
	if _, err := rebuildRestoredVectorIndexes(ctx, metadata, physical); err != nil {
		return err
	}
	return nil
}

func rebuildRestoredVectorIndexes(ctx context.Context, metadata *store.Store, reader store.RenditionBlobReader) (processing.IndexRestoreReport, error) {
	worker, err := processing.NewIndexWorker(processing.IndexWorkerConfig{
		// The unpublished restore target is exclusively owned by this operation.
		Mutate:  func(_ context.Context, fn func() error) error { return fn() },
		Catalog: metadata, Owner: "restore-vector-index-worker",
		ReadVectorSet: func(ctx context.Context, member store.VectorIndexMember) ([]byte, error) {
			return metadata.ReadVectorIndexVectorSet(ctx, reader, member)
		},
		BuildLease: 30 * time.Minute, ReaderLease: 5 * time.Minute, IdleDelay: time.Second,
	})
	if err != nil {
		return processing.IndexRestoreReport{}, fmt.Errorf("backupapp: configuring restored vector indexes: %w", err)
	}
	report, err := worker.Restore(ctx)
	if err != nil {
		return report, fmt.Errorf("backupapp: rebuilding restored vector indexes: %w", err)
	}
	return report, nil
}

// RecoverInterruptedPrimaryHandoff resolves a durable restore marker against
// the database publication boundary before any caller opens SQLite mutably.
// The caller must hold the vault's exclusive hierarchy lock.
func RecoverInterruptedPrimaryHandoff(
	ctx context.Context, target string, driver docsqlite.Driver,
) error {
	blobsDir := filepath.Join(target, "blobs")
	pending, err := blob.PrimaryRestoreHandoffPending(blobsDir)
	if err != nil || !pending {
		return err
	}
	var published *packstore.Ownership
	databasePath := filepath.Join(target, "docbank.db")
	databaseDigest, err := restoreDatabaseDigest(databasePath)
	if err != nil {
		return err
	}
	ownership, ownershipErr := restoredPrimaryOwnership(ctx, databasePath, driver)
	if ownershipErr == nil {
		published = &ownership
	}
	if err := blob.RecoverPrimaryRestoreHandoff(
		ctx, blobsDir, published, &databaseDigest, func(replaced bool) error {
			return store.FinishRestoreLaneControls(target, replaced)
		},
	); err != nil {
		return errors.Join(
			fmt.Errorf("backupapp: recovering interrupted primary handoff: %w", err),
			ownershipErr,
		)
	}
	return nil
}

func restoredPrimaryOwnership(
	ctx context.Context, databasePath string, driver docsqlite.Driver,
) (ownership packstore.Ownership, resultErr error) {
	db, err := driver.Open(databasePath, docsqlite.OpenOptions{
		Access: docsqlite.ReadOnlyImmutable,
	})
	if err != nil {
		return ownership, fmt.Errorf("backupapp: opening restored primary authority: %w", err)
	}
	defer func() {
		resultErr = errors.Join(resultErr, db.Close())
	}()
	ownership.Format = packstore.OwnershipFormatV1
	if err := db.QueryRowContext(ctx, `
		SELECT v.vault_uid, b.store_id, b.ownership_epoch
		FROM vault_metadata AS v
		JOIN blob_stores AS b ON b.role = 'primary'
		WHERE v.singleton = 1`).Scan(
		&ownership.Vault, &ownership.Store, &ownership.Epoch,
	); err != nil {
		return packstore.Ownership{},
			fmt.Errorf("backupapp: reading restored primary authority: %w", err)
	}
	if err := ownership.Validate(); err != nil {
		return packstore.Ownership{}, fmt.Errorf(
			"backupapp: validating restored primary ownership: %w", err,
		)
	}
	if err := ctx.Err(); err != nil {
		return packstore.Ownership{}, err
	}
	return ownership, nil
}

func restoreDatabaseDigest(databasePath string) (digest string, resultErr error) {
	file, err := os.Open(databasePath)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("backupapp: opening restore database discriminator: %w", err)
	}
	defer func() {
		resultErr = errors.Join(resultErr, file.Close())
	}()
	info, err := file.Stat()
	if err != nil {
		return "", fmt.Errorf("backupapp: inspecting restore database discriminator: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("backupapp: restore database discriminator is not a regular file")
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", fmt.Errorf("backupapp: hashing restore database discriminator: %w", err)
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// InspectRestoredStorage reads the physical inventory of a proved restore
// while its caller still owns target-tree coordination. Opening the store can
// discard stale CR2 previews but does not change blob authority.
func InspectRestoredStorage(
	ctx context.Context,
	target, databasePath string,
	driver docsqlite.Driver,
) (stats blob.StorageStats, retErr error) {
	info, err := os.Lstat(databasePath)
	if err != nil {
		return stats, fmt.Errorf("checking restored database: %w", err)
	}
	if !info.Mode().IsRegular() {
		return stats, fmt.Errorf("restored database is not a regular file: %s", databasePath)
	}
	metadata, err := store.Open(ctx, databasePath, driver)
	if err != nil {
		return stats, fmt.Errorf("opening restored metadata: %w", err)
	}
	defer func() {
		if err := metadata.Close(); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("closing restored metadata: %w", err))
		}
	}()
	physical, err := blob.New(store.NewPackCatalog(metadata), filepath.Join(target, "blobs"))
	if err != nil {
		return stats, fmt.Errorf("opening restored blob storage: %w", err)
	}
	defer func() {
		if err := physical.Close(); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("closing restored blob storage: %w", err))
		}
	}()
	stats, err = physical.Stats(ctx)
	if err != nil {
		return stats, fmt.Errorf("reading restored physical storage: %w", err)
	}
	return stats, nil
}

func (t *packedRestoreTarget) Limits() packstore.Limits { return t.limits }

func (t *packedRestoreTarget) AcquireRestoreLease(ctx context.Context) (*packstore.Lease, error) {
	lease, err := t.coordinator.AcquireMutation(ctx)
	if err != nil {
		return nil, fmt.Errorf("backupapp: acquiring packed restore lease: %w", err)
	}
	return lease, nil
}

func (t *packedRestoreTarget) OpenRestoreCatalog(
	_ context.Context, db *sql.DB,
) (packstore.RestoreCatalog, error) {
	return store.NewPackRestoreCatalog(db), nil
}
