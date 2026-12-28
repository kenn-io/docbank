package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

// MaxVersionPruneIDs bounds explicit point selections. Larger history cleanup
// should use an age, count, or all-prior selector instead of holding a write
// transaction for an unbounded request body.
const MaxVersionPruneIDs = 1000

// VersionPruneSelector chooses historical content versions. Exactly one mode
// must be set. The current head is never removable; AllPrior may replace a
// current revert with a same-byte checkpoint so its complete source graph can
// be released.
type VersionPruneSelector struct {
	VersionIDs []string
	KeepNewest int
	OlderThan  time.Duration
	AllPrior   bool
}

// VersionPruneResult is the complete dry-run inventory or execution receipt.
// LogicalBytes counts version references and may count a deduplicated blob
// more than once. UniqueBlobs includes selected content blobs, visual previews,
// and page images owned by the selected versions. ReleasableBytes counts
// unique blobs that become eligible for a later GC; pruning itself never
// reports physical bytes as reclaimed. Loose and packed maintenance counts may
// overlap when one blob has both location kinds across stores;
// MixedBlobsPendingMaintenance names that intersection.
type VersionPruneResult struct {
	Node                         Node
	Candidates                   []ContentVersion
	DependencyRetained           []ContentVersion
	Checkpoint                   *ContentVersion
	Cutoff                       string
	LogicalBytes                 int64
	UniqueBlobs                  int
	SharedBlobs                  int
	ReleasableBlobs              int
	ReleasableBytes              int64
	LooseBlobsPendingGC          int
	LooseBytesPendingGC          int64
	PackedBlobsPendingRepack     int
	PackedBytesPendingRepack     int64
	MixedBlobsPendingMaintenance int
	DeletedVersions              int
	CheckpointRequired           bool
	Changed                      bool
	Run                          bool
}

type pruneBlobStats struct {
	refs            int
	size            int64
	looseLocations  int
	looseStored     int64
	packedLocations int
	packedStored    int64
}

// PruneContentVersions previews or removes selected non-current history under
// an optimistic node revision. A run that changes history advances the node
// revision once. Revert-source dependencies remain retained unless AllPrior
// creates a new source-free checkpoint head in the same transaction.
func (s *Store) PruneContentVersions(
	ctx context.Context, nodeID, ifRev int64, selector VersionPruneSelector, run bool,
) (VersionPruneResult, error) {
	if err := ValidateVersionPruneSelector(selector); err != nil {
		return VersionPruneResult{}, err
	}
	result := VersionPruneResult{Run: run}
	runTx := s.withStorageTx
	if run {
		runTx = s.withLogicalTx
	}
	err := runTx(ctx, func(tx *sql.Tx) error {
		node, err := nodeByIDTx(ctx, tx, nodeID)
		if err != nil {
			return err
		}
		if err := validateContentReplacementTarget(node, ifRev); err != nil {
			return err
		}
		versions, err := contentVersionsForNodeTx(ctx, tx, nodeID)
		if err != nil {
			return err
		}
		if len(versions) == 0 || versions[0].ID != node.CurrentVersionID {
			return fmt.Errorf("node %d current content version is not its newest history row", nodeID)
		}

		candidateSet, retainedSet, cutoff, checkpointRequired, err :=
			selectVersionPruneCandidates(ctx, tx, node, versions, selector)
		if err != nil {
			return err
		}
		if err := retainMediaAuthorityVersionsTx(ctx, tx, candidateSet, retainedSet); err != nil {
			return err
		}
		if err := s.retainPhotoXMPVersionsTx(ctx, tx, node, candidateSet, retainedSet); err != nil {
			return err
		}
		checkpointRequired = checkpointRequired && candidateSet[node.CurrentVersionID]
		retainContentVersionDependencies(versions, candidateSet, retainedSet)
		retainedVersion, err := snapshotRetainedVersionTx(ctx, tx, candidateSet)
		if err != nil {
			return err
		}
		if retainedVersion != "" {
			return fmt.Errorf("%w: %s", ErrPackageRetained, retainedVersion)
		}
		result.Node = node
		result.Cutoff = cutoff
		result.CheckpointRequired = checkpointRequired
		for _, version := range versions {
			if candidateSet[version.ID] {
				result.Candidates = append(result.Candidates, version)
				if version.Size > math.MaxInt64-result.LogicalBytes {
					return errors.New("selected content-version bytes exceed the reportable range")
				}
				result.LogicalBytes += version.Size
			}
			if retainedSet[version.ID] {
				result.DependencyRetained = append(result.DependencyRetained, version)
			}
		}
		if err := populateVersionPruneBlobStats(ctx, tx, &result, checkpointRequired); err != nil {
			return err
		}
		if !run || len(candidateSet) == 0 {
			return nil
		}
		if checkpointRequired {
			updated, checkpoint, err := s.installContentVersionTx(
				ctx, tx, node, versions[0].BlobHash, versions[0].Size, versions[0].MimeType,
				"content_replace", nil,
			)
			if err != nil {
				return fmt.Errorf("checkpointing node %d before pruning: %w", node.ID, err)
			}
			result.Node = updated
			result.Checkpoint = &checkpoint
		} else {
			now := nowRFC3339()
			if err := bumpRevisionTx(ctx, tx, node.ID, now); err != nil {
				return err
			}
			result.Node.Revision++
			result.Node.ModifiedAt = now
			if err := recordVaultChangesTx(ctx, tx, "version_added", node.ID); err != nil {
				return err
			}
		}
		versionIDs := make([]string, len(result.Candidates))
		for index, version := range result.Candidates {
			versionIDs[index] = version.ID
		}
		if err := s.deleteRenditionAuthorityForVersionsTx(ctx, tx, versionIDs); err != nil {
			return err
		}
		if err := s.beforeContentVersionDeletionTx(ctx, tx, versionIDs); err != nil {
			return err
		}
		for _, version := range result.Candidates {
			if _, err := tx.ExecContext(ctx, `DELETE FROM content_versions WHERE version_id = $1`, version.ID); err != nil {
				return fmt.Errorf("pruning content version %s: %w", version.ID, err)
			}
		}
		if err := s.deleteOrphanedAmbiguousJobsTx(ctx, tx); err != nil {
			return err
		}
		if err := s.refreshPhotoTimelineTx(ctx, tx, node.ID); err != nil {
			return err
		}
		if err := s.refreshNodePhotoWorkTx(ctx, tx, result.Node, nil); err != nil {
			return err
		}
		result.DeletedVersions = len(result.Candidates)
		result.Changed = true
		return nil
	})
	if err != nil {
		return VersionPruneResult{}, err
	}
	if result.Candidates == nil {
		result.Candidates = []ContentVersion{}
	}
	if result.DependencyRetained == nil {
		result.DependencyRetained = []ContentVersion{}
	}
	return result, nil
}

// retainPhotoXMPVersionsTx keeps every recorded history's settled version and
// each live source's latest version across attachment changes.
func (s *Store) retainPhotoXMPVersionsTx(ctx context.Context, tx *sql.Tx, node Node, candidates, retained map[string]bool) error {
	if len(candidates) == 0 {
		return nil
	}
	sources, err := s.photoXMPSourceVersionsTx(ctx, tx, node.ID)
	if err != nil {
		return err
	}
	for _, source := range sources {
		if candidates[source.VersionID] {
			delete(candidates, source.VersionID)
			retained[source.VersionID] = true
		}
	}
	rows, err := tx.QueryContext(ctx, s.retainedPhotoXMPReceiptsSQL(), node.ID)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var data []byte
		if err := rows.Scan(&data); err != nil {
			return err
		}
		receipt, err := decodePhotoXMPReceipt(data)
		if err != nil {
			return err
		}
		if id := receipt.Sync.Settled.VersionID; candidates[id] {
			delete(candidates, id)
			retained[id] = true
		}
	}
	return errors.Join(rows.Err(), rows.Close())
}

func (s *Store) retainedPhotoXMPReceiptsSQL() string {
	d := metadataJSONDialect{postgres: s.postgresSchema != ""}
	receiptTable := "photo_change_receipts r"
	if !d.postgres {
		receiptTable += " INDEXED BY photo_change_receipts_xmp_sidecar"
	}
	return `SELECT r.after_json
 FROM photo_files sf JOIN ` + receiptTable + `
 ON r.operation='xmp_sync'
 WHERE sf.node_id=$1 AND ` + d.indexedText(d.receiptColumn("r"), "sync.sidecar.file_id") + `=sf.file_id
 AND ` + d.number(d.receiptColumn("r"), "sync.sidecar.node_id") + `=sf.node_id
 AND ` + d.text(d.receiptColumn("r"), "sync.settled.version_id") + ` IS NOT NULL`
}

func snapshotRetainedVersionTx(ctx context.Context, tx *sql.Tx, candidates map[string]bool) (string, error) {
	ids := make([]string, 0, len(candidates))
	for id := range candidates {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	const batchSize = 200
	for start := 0; start < len(ids); start += batchSize {
		batch := ids[start:min(start+batchSize, len(ids))]
		args := make([]any, len(batch))
		for i, id := range batch {
			args[i] = id
		}
		query := `SELECT content_version_id FROM collection_snapshot_members
			WHERE content_version_id IN (` + numberedPlaceholders(len(batch), 0) + `)
			UNION SELECT content_version_id FROM collection_snapshot_representations
			WHERE content_version_id IN (` + numberedPlaceholders(len(batch), 0) + `)
			UNION SELECT content_version_id FROM package_labels
			WHERE content_version_id IN (` + numberedPlaceholders(len(batch), 0) + `)
			UNION SELECT content_version_id FROM package_import_receipts
			WHERE content_version_id IN (` + numberedPlaceholders(len(batch), 0) + `)
			ORDER BY content_version_id LIMIT 1`
		var retained string
		err := tx.QueryRowContext(ctx, query, args...).Scan(&retained)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("checking sealed snapshot version retention: %w", err)
		}
		return retained, nil
	}
	return "", nil
}

func retainMediaAuthorityVersionsTx(ctx context.Context, tx *sql.Tx, candidates, retained map[string]bool) error {
	return retainMediaAuthorityVersionsWithBatchSizeTx(ctx, tx, candidates, retained, 200)
}

func retainMediaAuthorityVersionsWithBatchSizeTx(ctx context.Context, tx *sql.Tx, candidates, retained map[string]bool, batchSize int) error {
	if len(candidates) == 0 {
		return nil
	}
	ids := make([]string, 0, len(candidates))
	for id := range candidates {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for start := 0; start < len(ids); start += batchSize {
		batch := ids[start:min(start+batchSize, len(ids))]
		args := make([]any, 0, len(batch))
		for _, id := range batch {
			args = append(args, id)
		}
		err := func() error {
			rows, err := tx.QueryContext(ctx, `SELECT content_version_id FROM media_source_versions
		WHERE content_version_id IN (`+numberedPlaceholders(len(batch), 0)+`)
		UNION SELECT content_version_id FROM media_input_artifacts
		WHERE content_version_id IN (`+numberedPlaceholders(len(batch), 0)+`)
		UNION SELECT e.version_id FROM photo_checkout_entries e JOIN photo_checkouts c ON c.checkout_id=e.checkout_id WHERE (`+photoCheckoutHoldPredicate+`)
		AND e.version_id IN (`+numberedPlaceholders(len(batch), 0)+`)`, args...)
			if err != nil {
				return err
			}
			defer func() { _ = rows.Close() }()
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					return fmt.Errorf("reading retained media content version: %w", err)
				}
				delete(candidates, id)
				retained[id] = true
			}
			return rows.Err()
		}()
		if err != nil {
			return fmt.Errorf("checking media authority before version pruning: %w", err)
		}
	}
	return nil
}

// ValidateVersionPruneSelector applies the authoritative store-level selector
// rules. HTTP and CLI adapters translate their inputs into this type and reuse
// the same validation before opening a transaction.
func ValidateVersionPruneSelector(selector VersionPruneSelector) error {
	if len(selector.VersionIDs) > MaxVersionPruneIDs {
		return fmt.Errorf("at most %d explicit version IDs may be pruned at once: %w",
			MaxVersionPruneIDs, ErrInvalidVersionPrune)
	}
	modes := 0
	if len(selector.VersionIDs) > 0 {
		modes++
	}
	if selector.KeepNewest != 0 {
		modes++
	}
	if selector.OlderThan != 0 {
		modes++
	}
	if selector.AllPrior {
		modes++
	}
	if modes != 1 {
		return fmt.Errorf("version pruning requires exactly one selector: version IDs, keep newest, older than, or all prior: %w",
			ErrInvalidVersionPrune)
	}
	if selector.KeepNewest < 0 {
		return fmt.Errorf("versions to keep must be positive: %w", ErrInvalidVersionPrune)
	}
	if selector.OlderThan < 0 {
		return fmt.Errorf("version age must not be negative: %w", ErrInvalidVersionPrune)
	}
	seen := make(map[string]bool, len(selector.VersionIDs))
	for _, id := range selector.VersionIDs {
		if err := validateUUIDv4(id); err != nil {
			return fmt.Errorf("content version %q must be a canonical UUIDv4: %w",
				id, ErrInvalidVersionPrune)
		}
		if seen[id] {
			return fmt.Errorf("content version %s is selected more than once: %w", id, ErrInvalidVersionPrune)
		}
		seen[id] = true
	}
	return nil
}

func contentVersionsForNodeTx(ctx context.Context, tx *sql.Tx, nodeID int64) ([]ContentVersion, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT `+contentVersionCols+` FROM content_versions
		 WHERE node_id = $1 ORDER BY node_revision DESC, version_id`, nodeID,
	)
	if err != nil {
		return nil, fmt.Errorf("listing content versions of node %d for pruning: %w", nodeID, err)
	}
	defer func() { _ = rows.Close() }()
	var versions []ContentVersion
	for rows.Next() {
		version, err := scanContentVersion(rows)
		if err != nil {
			return nil, err
		}
		versions = append(versions, version)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing content versions of node %d for pruning: %w", nodeID, err)
	}
	return versions, nil
}

func selectVersionPruneCandidates(
	ctx context.Context,
	tx *sql.Tx, node Node, versions []ContentVersion, selector VersionPruneSelector,
) (map[string]bool, map[string]bool, string, bool, error) {
	candidates := make(map[string]bool)
	cutoff := ""
	checkpointRequired := selector.AllPrior && versions[0].TransitionKind == "content_revert"
	switch {
	case len(selector.VersionIDs) > 0:
		byID := make(map[string]ContentVersion, len(versions))
		for _, version := range versions {
			byID[version.ID] = version
		}
		missing := make([]string, 0)
		for _, id := range selector.VersionIDs {
			_, ok := byID[id]
			if !ok {
				missing = append(missing, id)
				continue
			}
			if id == node.CurrentVersionID {
				return nil, nil, "", false, fmt.Errorf(
					"content version %s is the current head of node %d: %w",
					id, node.ID, ErrVersionAlreadyCurrent,
				)
			}
			candidates[id] = true
		}
		if len(missing) > 0 {
			owners, err := contentVersionOwnersTx(ctx, tx, missing)
			if err != nil {
				return nil, nil, "", false, err
			}
			id := missing[0]
			if owner, ok := owners[id]; ok {
				return nil, nil, "", false, fmt.Errorf(
					"content version %s belongs to node %d, not node %d: %w",
					id, owner, node.ID, ErrVersionNodeMismatch,
				)
			}
			return nil, nil, "", false, fmt.Errorf("content version %q: %w", id, ErrNotFound)
		}
	case selector.KeepNewest > 0:
		for index := selector.KeepNewest; index < len(versions); index++ {
			candidates[versions[index].ID] = true
		}
	case selector.OlderThan > 0:
		cutoff = Now().UTC().Add(-selector.OlderThan).Format(timestampLayout)
		for _, version := range versions[1:] {
			if version.RecordedAt <= cutoff {
				candidates[version.ID] = true
			}
		}
	case selector.AllPrior:
		start := 1
		if checkpointRequired {
			start = 0
		}
		for _, version := range versions[start:] {
			candidates[version.ID] = true
		}
	}

	dependencyRetained := make(map[string]bool)
	if !checkpointRequired {
		retainContentVersionDependencies(versions, candidates, dependencyRetained)
	}
	return candidates, dependencyRetained, cutoff, checkpointRequired, nil
}

func retainContentVersionDependencies(
	versions []ContentVersion, candidates, retained map[string]bool,
) {
	changed := true
	for changed {
		changed = false
		for _, version := range versions {
			if candidates[version.ID] || version.SourceVersionID == nil {
				continue
			}
			sourceID := *version.SourceVersionID
			if candidates[sourceID] {
				delete(candidates, sourceID)
				retained[sourceID] = true
				changed = true
			}
		}
	}
}

func contentVersionOwnersTx(ctx context.Context, tx *sql.Tx, versionIDs []string) (map[string]int64, error) {
	args := make([]any, len(versionIDs))
	for index, id := range versionIDs {
		args[index] = id
	}
	rows, err := tx.QueryContext(ctx, `SELECT version_id, node_id FROM content_versions
		WHERE version_id IN (`+numberedPlaceholders(len(versionIDs), 0)+`)`, args...)
	if err != nil {
		return nil, fmt.Errorf("resolving selected content versions: %w", err)
	}
	defer func() { _ = rows.Close() }()
	owners := make(map[string]int64, len(versionIDs))
	for rows.Next() {
		var id string
		var nodeID int64
		if err := rows.Scan(&id, &nodeID); err != nil {
			return nil, fmt.Errorf("resolving selected content versions: %w", err)
		}
		owners[id] = nodeID
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("resolving selected content versions: %w", err)
	}
	return owners, nil
}

func populateVersionPruneBlobStats(
	ctx context.Context,
	tx *sql.Tx, result *VersionPruneResult, checkpointRequired bool,
) error {
	selectedByHash := make(map[string]int)
	versionIDs := make([]string, 0, len(result.Candidates))
	for _, version := range result.Candidates {
		selectedByHash[version.BlobHash]++
		versionIDs = append(versionIDs, version.ID)
	}
	if err := addVersionPruneOutputRefsTx(ctx, tx, versionIDs, selectedByHash); err != nil {
		return err
	}
	result.UniqueBlobs = len(selectedByHash)
	if len(selectedByHash) == 0 {
		return nil
	}
	hashes := make([]string, 0, len(selectedByHash))
	for hash := range selectedByHash {
		hashes = append(hashes, hash)
	}
	sort.Strings(hashes)
	stats, err := versionPruneBlobStatsTx(ctx, tx, hashes, result.Candidates)
	if err != nil {
		return err
	}
	for hash, selected := range selectedByHash {
		item, ok := stats[hash]
		if !ok {
			return fmt.Errorf("candidate blob %s lacks catalog authority", hash)
		}
		retained := item.refs - selected
		if checkpointRequired && hash == result.Node.BlobHash {
			retained++
		}
		if retained > 0 {
			result.SharedBlobs++
			continue
		}
		result.ReleasableBlobs++
		if item.size > math.MaxInt64-result.ReleasableBytes {
			return errors.New("releasable content-version bytes exceed the reportable range")
		}
		result.ReleasableBytes += item.size
		hasLoose := item.looseLocations > 0
		hasPacked := item.packedLocations > 0
		if !hasLoose && !hasPacked {
			return fmt.Errorf("candidate blob %s lacks physical authority", hash)
		}
		if hasLoose {
			result.LooseBlobsPendingGC++
			if item.looseStored > math.MaxInt64-result.LooseBytesPendingGC {
				return errors.New("loose content-version bytes exceed the reportable range")
			}
			result.LooseBytesPendingGC += item.looseStored
		}
		if hasPacked {
			result.PackedBlobsPendingRepack++
			if item.packedStored > math.MaxInt64-result.PackedBytesPendingRepack {
				return errors.New("packed content-version bytes exceed the reportable range")
			}
			result.PackedBytesPendingRepack += item.packedStored
		}
		if hasLoose && hasPacked {
			result.MixedBlobsPendingMaintenance++
		}
	}
	return nil
}

func addVersionPruneOutputRefsTx(
	ctx context.Context,
	tx *sql.Tx, versionIDs []string, selectedByHash map[string]int,
) error {
	const batchSize = 500
	for start := 0; start < len(versionIDs); start += batchSize {
		end := min(start+batchSize, len(versionIDs))
		if err := addVersionPruneOutputRefsBatchTx(
			ctx, tx, versionIDs[start:end], selectedByHash,
		); err != nil {
			return err
		}
	}
	return nil
}

func addVersionPruneOutputRefsBatchTx(
	ctx context.Context,
	tx *sql.Tx, versionIDs []string, selectedByHash map[string]int,
) (retErr error) {
	args := make([]any, len(versionIDs))
	for index, id := range versionIDs {
		args[index] = id
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT blob_hash, COUNT(*)
		FROM (
			SELECT content_version_id AS version_id, output_blob_hash AS blob_hash
			FROM visual_preview_generations
			WHERE output_blob_hash IS NOT NULL
			UNION ALL
			SELECT version_id, blob_hash FROM page_images
		)
		WHERE version_id IN (`+numberedPlaceholders(len(args), 0)+`)
		GROUP BY blob_hash`, args...)
	if err != nil {
		return fmt.Errorf("inventorying version-prune outputs: %w", err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			retErr = errors.Join(retErr,
				fmt.Errorf("closing version-prune output inventory: %w", err))
		}
	}()
	for rows.Next() {
		var hash string
		var refs int
		if err := rows.Scan(&hash, &refs); err != nil {
			return fmt.Errorf("inventorying version-prune outputs: %w", err)
		}
		selectedByHash[hash] += refs
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("inventorying version-prune outputs: %w", err)
	}
	return nil
}

func versionPruneBlobStatsTx(
	ctx context.Context, tx *sql.Tx, hashes []string, pruned []ContentVersion,
) (map[string]pruneBlobStats, error) {
	const batchSize = 500
	stats := make(map[string]pruneBlobStats, len(hashes))
	for start := 0; start < len(hashes); start += batchSize {
		end := min(start+batchSize, len(hashes))
		if err := versionPruneBlobStatsBatchTx(ctx, tx, hashes[start:end], stats); err != nil {
			return nil, err
		}
	}
	return stats, discountPrunedSourceJobRefsTx(ctx, tx, pruned, stats)
}

// discountPrunedSourceJobRefsTx ignores references held by unknown-outcome jobs
// that deleteOrphanedAmbiguousJobsTx removes once pruning takes their source.
func discountPrunedSourceJobRefsTx(
	ctx context.Context, tx *sql.Tx, pruned []ContentVersion, stats map[string]pruneBlobStats,
) (retErr error) {
	selected := make(map[string]int, len(pruned))
	for _, version := range pruned {
		selected[version.BlobHash]++
	}
	rows, err := tx.QueryContext(ctx, `SELECT j.source_sha256, COUNT(*),
		(SELECT COUNT(*) FROM content_versions v WHERE v.blob_hash=j.source_sha256)
		FROM rendition_jobs j WHERE j.state='operator_required' GROUP BY j.source_sha256`)
	if err != nil {
		return fmt.Errorf("inventorying version-prune conversion jobs: %w", err)
	}
	defer func() { retErr = errors.Join(retErr, rows.Close()) }()
	for rows.Next() {
		var hash string
		var jobs, versions int
		if err := rows.Scan(&hash, &jobs, &versions); err != nil {
			return fmt.Errorf("inventorying version-prune conversion jobs: %w", err)
		}
		if item, ok := stats[hash]; ok && selected[hash] == versions {
			item.refs -= jobs
			stats[hash] = item
		}
	}
	return rows.Err()
}

func versionPruneBlobStatsBatchTx(
	ctx context.Context,
	tx *sql.Tx, hashes []string, stats map[string]pruneBlobStats,
) error {
	args := make([]any, len(hashes))
	for index, hash := range hashes {
		args[index] = hash
	}
	rows, err := tx.QueryContext(ctx, `
			SELECT refs.blob_hash, COUNT(*), b.size
			FROM (
			`+blobReferenceRowsSQL(blobRootReferences)+`
			) refs
			JOIN blobs b ON b.hash = refs.blob_hash
			WHERE refs.blob_hash IN (`+numberedPlaceholders(len(hashes), 0)+`)
			GROUP BY refs.blob_hash, b.size`, args...)
	if err != nil {
		return fmt.Errorf("inventorying version-prune blobs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var hash string
		var item pruneBlobStats
		if err := rows.Scan(&hash, &item.refs, &item.size); err != nil {
			return fmt.Errorf("inventorying version-prune blobs: %w", err)
		}
		stats[hash] = item
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("inventorying version-prune blobs: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("closing version-prune blob inventory: %w", err)
	}
	return inventoryVersionPruneLocationsTx(ctx, tx, hashes, stats)
}

func inventoryVersionPruneLocationsTx(
	ctx context.Context,
	tx *sql.Tx, hashes []string, stats map[string]pruneBlobStats,
) error {
	args := make([]any, len(hashes))
	for index, hash := range hashes {
		args[index] = hash
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT l.blob_hash, l.kind, l.stored_size, p.stored_len
		FROM blob_locations l
		LEFT JOIN blob_pack_entries p
		  ON p.blob_hash = l.blob_hash AND p.store_id = l.store_id
		WHERE l.blob_hash IN (`+numberedPlaceholders(len(hashes), 0)+`)
		ORDER BY l.blob_hash, l.store_id`, args...)
	if err != nil {
		return fmt.Errorf("inventorying version-prune locations: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var hash, kind string
		var storedSize int64
		var packStored sql.NullInt64
		if err := rows.Scan(&hash, &kind, &storedSize, &packStored); err != nil {
			return fmt.Errorf("inventorying version-prune locations: %w", err)
		}
		item, ok := stats[hash]
		if !ok {
			return fmt.Errorf("version-prune location names unselected blob %s", hash)
		}
		switch kind {
		case blobLocationKindLoose:
			item.looseLocations++
			if storedSize > math.MaxInt64-item.looseStored {
				return errors.New("loose content-version bytes exceed the reportable range")
			}
			item.looseStored += storedSize
		case blobLocationKindPacked:
			if !packStored.Valid {
				return fmt.Errorf("inventorying version-prune blob %s: packed location lacks store-scoped pack entry", hash)
			}
			item.packedLocations++
			if packStored.Int64 > math.MaxInt64-item.packedStored {
				return errors.New("packed content-version bytes exceed the reportable range")
			}
			item.packedStored += packStored.Int64
		default:
			return fmt.Errorf("inventorying version-prune blob %s: invalid location kind %q", hash, kind)
		}
		stats[hash] = item
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("inventorying version-prune locations: %w", err)
	}
	return nil
}

// Numbered parameters can be reused by each arm of a UNION on both engines.
func numberedPlaceholders(count, offset int) string {
	values := make([]string, count)
	for i := range values {
		values[i] = fmt.Sprintf("$%d", offset+i+1)
	}
	return strings.Join(values, ",")
}
