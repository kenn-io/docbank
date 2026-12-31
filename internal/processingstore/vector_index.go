package processingstore

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"go.kenn.io/kit/vector"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/auditstore"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/store/pgschema"
)

var (
	ErrVectorIndexBuildInProgress = errors.New("vector index build is already in progress")
	ErrVectorIndexBuildFenced     = errors.New("vector index build is fenced")
	ErrVectorIndexLeaseFenced     = errors.New("vector index reader lease is fenced")
	ErrVectorIndexSourceStale     = errors.New("vector index source membership is stale")
	ErrVectorIndexUnavailable     = errors.New("vector index has no active generation")
	ErrVectorSetUnavailable       = errors.New("vector set payload is unavailable")
)

const vectorIndexSourceDomain = "docbank-vector-index-source/v1\x00"

type VectorIndexMember struct {
	EmbeddingSetID  string
	VectorSetID     string
	PayloadBlobHash string
	PayloadSize     int64
}

type VectorIndexSource struct {
	VectorSpaceID    string
	ManifestChecksum string
	Members          []VectorIndexMember
}

type VectorIndexBuildClaim struct {
	VectorSpaceID          string
	SourceManifestChecksum string
	Owner                  string
	FencingToken           int64
	ExpiresAt              time.Time
}

// VectorIndexGenerationRecord describes one generation. A published
// generation carries the source membership, row count, and mutation revision
// of its head; an unpublished one leaves the head fields empty.
type VectorIndexGenerationRecord struct {
	ID                     string
	VectorSpaceID          string
	SourceManifestChecksum string
	RowCount               int
	Revision               int64
	CreatedAt              string
}

type VectorIndexReaderLease struct {
	ID           string
	FencingToken int64
	ExpiresAt    time.Time
	Generation   VectorIndexGenerationRecord
}

type VectorIndexUnavailableSet struct {
	EmbeddingSetID  string
	VectorSetID     string
	PayloadBlobHash string
}

type VectorIndexUnavailableCoverage struct {
	VectorSpaceID               string
	SourceManifestChecksum      string
	Missing                     []VectorIndexUnavailableSet
	ExternalReembeddingRequired bool
}

func (s *Processing) CaptureVectorIndexSource(ctx context.Context, vectorSpaceID string) (VectorIndexSource, error) {
	if err := ValidateCatalogSHA256(vectorSpaceID, "vector index vector-space ID"); err != nil {
		return VectorIndexSource{}, err
	}
	var source VectorIndexSource
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var err error
		source, err = s.memoizedVectorSourceTx(ctx, tx, vectorSpaceID, true)
		return err
	})
	return source, err
}

// CaptureVectorIndexSourceTx always rechecks membership for claims, publication and retirement.
func (s *Processing) CaptureVectorIndexSourceTx(ctx context.Context, tx *sql.Tx, vectorSpaceID string) (VectorIndexSource, error) {
	source, err := s.scanVectorSourceTx(ctx, tx, vectorSpaceID)
	return source.VectorIndexSource, err
}

type vectorSourceScan struct {
	VectorIndexSource

	hasFaces, hasImages bool
}

func (s *Processing) scanVectorSourceTx(ctx context.Context, tx *sql.Tx, vectorSpaceID string) (_ vectorSourceScan, retErr error) {
	if _, err := LoadVectorSpaceTx(ctx, tx, vectorSpaceID); err != nil {
		return vectorSourceScan{}, err
	}
	fingerprints, err := document.CurrentPhotoQualityFingerprints()
	if err != nil {
		return vectorSourceScan{}, err
	}
	source := vectorSourceScan{VectorSpaceID: vectorSpaceID}
	var faceMembers []VectorIndexMember
	rows, err := tx.QueryContext(ctx, `SELECT es.embedding_set_id,vs.vector_set_id,vs.payload_blob_hash,vs.payload_size,
		es.input_kind,es.binding_id,g.generation_id,g.source_version_id,g.profile_fingerprint,g.evidence_fingerprint,g.chunk_policy_fingerprint,
		(es.profile_fingerprint=h.profile_fingerprint AND es.vector_space_id=h.vector_space_id AND
		CASE WHEN es.input_kind='image' THEN
			`+s.ImageEmbeddingPreviewEligibilitySQL("embedding_generation_inputs", "$1")+`
		ELSE `+EmbeddingAttachmentEligibilitySQL("es.content_version_id", "es.profile_fingerprint", "g.attachment_id")+` END)
		FROM embedding_heads h
		JOIN embedding_sets es ON es.embedding_set_id=h.embedding_set_id
		JOIN embedding_vector_sets vs ON vs.vector_set_id=es.vector_set_id
		JOIN embedding_input_generations g ON g.generation_id=es.input_generation_id
		JOIN content_versions v ON v.version_id=es.content_version_id
		JOIN nodes n ON n.id=v.node_id AND n.current_version_id=v.version_id AND n.trashed_at IS NULL
		WHERE h.vector_space_id=$2`, fingerprints.GridRecipe, vectorSpaceID)
	if err != nil {
		return vectorSourceScan{}, fmt.Errorf("listing vector index logical membership: %w", err)
	}
	defer func() { retErr = errors.Join(retErr, rows.Close()) }()
	for rows.Next() {
		var member VectorIndexMember
		var kind document.EmbeddingInputKind
		var binding string
		var generation EmbeddingInputGenerationRecord
		var eligible bool
		if err := rows.Scan(&member.EmbeddingSetID, &member.VectorSetID, &member.PayloadBlobHash, &member.PayloadSize,
			&kind, &binding, &generation.ID, &generation.SourceVersionID, &generation.ProcessingProfileFingerprint,
			&generation.EvidenceFingerprint, &generation.ChunkPolicyFingerprint, &eligible); err != nil {
			return vectorSourceScan{}, err
		}
		if kind == document.EmbeddingInputFace {
			source.hasFaces = true
			faceMembers = append(faceMembers, member)
			continue
		}
		if kind == document.EmbeddingInputImage {
			source.hasImages = true
			if err := ValidateImageEmbeddingGeneration(generation, binding); err != nil {
				return vectorSourceScan{}, err
			}
		}
		if eligible {
			source.Members = append(source.Members, member)
		}
	}
	if err := rows.Err(); err != nil {
		return vectorSourceScan{}, err
	}
	// PostgreSQL cannot issue a face lookup while capture rows remain open.
	if err := rows.Close(); err != nil {
		return vectorSourceScan{}, err
	}
	for _, member := range faceMembers {
		set, err := LoadEmbeddingSetTx(ctx, tx, member.EmbeddingSetID)
		if err != nil {
			return vectorSourceScan{}, err
		}
		eligible, err := embeddingSetEligibleTx(ctx, tx, set)
		if err != nil {
			return vectorSourceScan{}, err
		}
		if eligible {
			source.Members = append(source.Members, member)
		}
	}
	if len(source.Members) == 0 {
		return vectorSourceScan{}, corestore.ErrNotFound
	}
	slices.SortFunc(source.Members, func(a, b VectorIndexMember) int { return cmp.Compare(a.EmbeddingSetID, b.EmbeddingSetID) })
	source.ManifestChecksum = VectorIndexSourceChecksum(source.Members)
	return source, nil
}

// Limit retained listings to about 1 MiB of member records and their IDs
// per space. Larger spaces can still reuse the checksum for searches.
const maxMemoizedVectorMembers = 4096

type vectorSourceMemo struct {
	revision int64
	checksum string
	members  []VectorIndexMember
}

// VectorIndexSourceChecksumTx reads the revision and membership in the consumer's snapshot.
func (s *Processing) VectorIndexSourceChecksumTx(ctx context.Context, tx *sql.Tx, space string) (string, error) {
	source, err := s.memoizedVectorSourceTx(ctx, tx, space, false)
	return source.ManifestChecksum, err
}

func (s *Processing) memoizedVectorSourceTx(ctx context.Context, tx *sql.Tx, space string, wantMembers bool) (VectorIndexSource, error) {
	// Never publish a revision from a transaction that could roll back its writes.
	if s.IsStorageWriterTx(tx) {
		return s.CaptureVectorIndexSourceTx(ctx, tx, space)
	}
	var revision int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT revision FROM vector_membership_epochs WHERE vector_space_id=$1),0)`, space).Scan(&revision); err != nil {
		return VectorIndexSource{}, err
	}
	s.vectorSourceMu.Lock()
	memo, ok := s.VectorSourceMemos[space]
	s.vectorSourceMu.Unlock()
	if ok && memo.revision == revision {
		if !wantMembers {
			return VectorIndexSource{ManifestChecksum: memo.checksum}, nil
		}
		if memo.members != nil {
			if _, err := LoadVectorSpaceTx(ctx, tx, space); err != nil {
				return VectorIndexSource{}, err
			}
			return VectorIndexSource{VectorSpaceID: space, ManifestChecksum: memo.checksum, Members: slices.Clone(memo.members)}, nil
		}
	}
	source, err := s.scanVectorSourceTx(ctx, tx, space)
	// Even a currently ineligible face can become eligible without an epoch change.
	if err != nil || source.hasFaces {
		return source.VectorIndexSource, err
	}
	memo = vectorSourceMemo{revision: revision, checksum: source.ManifestChecksum}
	if wantMembers {
		// Image eligibility also reads individual generation inputs. Removing
		// an input does not advance the epoch.
		if source.hasImages || len(source.Members) > maxMemoizedVectorMembers {
			return source.VectorIndexSource, nil
		}
		memo.members = slices.Clone(source.Members)
	}
	s.vectorSourceMu.Lock()
	defer s.vectorSourceMu.Unlock()
	if s.VectorSourceMemos == nil {
		s.VectorSourceMemos = make(map[string]vectorSourceMemo)
	}
	// An older snapshot or a concurrent checksum read cannot evict a newer listing.
	prior, ok := s.VectorSourceMemos[space]
	if ok && (prior.revision > revision || prior.revision == revision && memo.members == nil) {
		return source.VectorIndexSource, nil
	}
	if !ok && len(s.VectorSourceMemos) >= 64 {
		for key := range s.VectorSourceMemos {
			delete(s.VectorSourceMemos, key)
			break
		}
	}
	s.VectorSourceMemos[space] = memo
	return source.VectorIndexSource, nil
}

func VectorIndexSourceChecksum(members []VectorIndexMember) string {
	hash := sha256.New()
	_, _ = io.WriteString(hash, vectorIndexSourceDomain)
	for _, member := range members {
		for _, value := range []string{member.EmbeddingSetID, member.VectorSetID,
			member.PayloadBlobHash, strconv.FormatInt(member.PayloadSize, 10)} {
			_, _ = io.WriteString(hash, strconv.Itoa(len(value)))
			_, _ = io.WriteString(hash, ":")
			_, _ = io.WriteString(hash, value)
		}
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func (s *Processing) ListVectorIndexSpaces(ctx context.Context) (_ []string, retErr error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT vector_space_id FROM embedding_heads UNION SELECT vector_space_id FROM vector_index_heads ORDER BY vector_space_id`)
	if err != nil {
		return nil, err
	}
	defer func() { retErr = errors.Join(retErr, rows.Close()) }()
	var spaces []string
	for rows.Next() {
		var space string
		if err := rows.Scan(&space); err != nil {
			return nil, err
		}
		spaces = append(spaces, space)
	}
	return spaces, rows.Err()
}

// RetireEmptyVectorIndexHead rechecks eligibility in the deletion transaction
// so a concurrent publication cannot lose a head for live membership. The
// generation's rows stay until reclamation finds it unleased.
func (s *Processing) RetireEmptyVectorIndexHead(ctx context.Context, vectorSpaceID string, at time.Time) error {
	return s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		_, err := s.CaptureVectorIndexSourceTx(ctx, tx, vectorSpaceID)
		if err == nil {
			return ErrVectorIndexSourceStale
		}
		if !errors.Is(err, corestore.ErrNotFound) {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM vector_index_heads WHERE vector_space_id=$1`, vectorSpaceID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM vector_index_unsupported_spaces WHERE vector_space_id=$1`, vectorSpaceID); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE vector_index_build_jobs SET lease_expires_at=$1 WHERE vector_space_id=$2`, at.UTC().Format(corestore.TimestampLayout), vectorSpaceID)
		return err
	})
}

func (s *Processing) ClaimVectorIndexBuild(ctx context.Context, vectorSpaceID, sourceChecksum,
	owner string, at time.Time, lease time.Duration,
) (VectorIndexBuildClaim, bool, error) {
	if err := ValidateCatalogSHA256(vectorSpaceID, "vector index vector-space ID"); err != nil {
		return VectorIndexBuildClaim{}, false, err
	}
	if err := ValidateCatalogSHA256(sourceChecksum, "vector index source manifest"); err != nil {
		return VectorIndexBuildClaim{}, false, err
	}
	if err := ValidateEmbeddingCatalogText(owner, "vector index build owner"); err != nil {
		return VectorIndexBuildClaim{}, false, err
	}
	if at.IsZero() || lease <= 0 {
		return VectorIndexBuildClaim{}, false, errors.New("vector index build lease is invalid")
	}
	at, expires := at.UTC(), at.UTC().Add(lease)
	claim := VectorIndexBuildClaim{VectorSpaceID: vectorSpaceID,
		SourceManifestChecksum: sourceChecksum, Owner: owner, ExpiresAt: expires}
	claimed := false
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		current, err := s.CaptureVectorIndexSourceTx(ctx, tx, vectorSpaceID)
		if errors.Is(err, corestore.ErrNotFound) || err == nil && current.ManifestChecksum != sourceChecksum {
			return ErrVectorIndexSourceStale
		}
		if err != nil {
			return err
		}
		var token int64
		var rawExpiry, priorSource string
		err = tx.QueryRowContext(ctx, `SELECT fencing_token,lease_expires_at,source_manifest_checksum
			FROM vector_index_build_jobs WHERE vector_space_id=$1`, vectorSpaceID).Scan(&token, &rawExpiry, &priorSource)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			claim.FencingToken = 1
			_, err = tx.ExecContext(ctx, `INSERT INTO vector_index_build_jobs(
				vector_space_id,source_manifest_checksum,owner,fencing_token,lease_expires_at)
				VALUES($1,$2,$3,$4,$5)`, vectorSpaceID, sourceChecksum, corestore.StoredString(s.PostgresSchema != "", owner), claim.FencingToken,
				expires.Format(corestore.TimestampLayout))
		case err != nil:
			return err
		default:
			priorExpiry, parseErr := time.Parse(corestore.TimestampLayout, rawExpiry)
			if parseErr != nil {
				return errors.New("vector index build lease timestamp is corrupt")
			}
			if priorExpiry.After(at) && priorSource == sourceChecksum {
				return ErrVectorIndexBuildInProgress
			}
			claim.FencingToken = token + 1
			_, err = tx.ExecContext(ctx, `UPDATE vector_index_build_jobs SET
				source_manifest_checksum=$1,owner=$2,fencing_token=$3,lease_expires_at=$4
				WHERE vector_space_id=$5 AND fencing_token=$6`, sourceChecksum, corestore.StoredString(s.PostgresSchema != "", owner),
				claim.FencingToken, expires.Format(corestore.TimestampLayout), vectorSpaceID, token)
		}
		if err != nil {
			return err
		}
		claimed = true
		return nil
	})
	if errors.Is(err, ErrVectorIndexBuildInProgress) {
		return VectorIndexBuildClaim{}, false, nil
	}
	return claim, claimed, err
}

// AbandonVectorIndexBuild expires only this attempt, preserving its fencing
// history so cleanup from an older attempt cannot affect a newer owner.
func (s *Processing) AbandonVectorIndexBuild(ctx context.Context, claim VectorIndexBuildClaim, at time.Time) error {
	return s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE vector_index_build_jobs SET lease_expires_at=$1
            WHERE vector_space_id=$2 AND source_manifest_checksum=$3 AND owner=$4 AND fencing_token=$5`,
			at.UTC().Format(corestore.TimestampLayout), claim.VectorSpaceID, claim.SourceManifestChecksum, corestore.StoredString(s.PostgresSchema != "", claim.Owner), claim.FencingToken)
		return err
	})
}

func requireVectorIndexBuildClaimTx(ctx context.Context, tx *sql.Tx, claim VectorIndexBuildClaim, at time.Time) error {
	var source, owner, rawExpiry string
	var token int64
	err := tx.QueryRowContext(ctx, `SELECT source_manifest_checksum,owner,fencing_token,lease_expires_at
		FROM vector_index_build_jobs WHERE vector_space_id=$1`, claim.VectorSpaceID).Scan(
		&source, &owner, &token, &rawExpiry)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrVectorIndexBuildFenced
	}
	if err != nil {
		return err
	}
	expires, err := time.Parse(corestore.TimestampLayout, rawExpiry)
	if err != nil || !expires.After(at.UTC()) || source != claim.SourceManifestChecksum ||
		owner != claim.Owner || token != claim.FencingToken {
		return ErrVectorIndexBuildFenced
	}
	return nil
}

// VectorIndexUpdate is the work that brings one generation to the claimed
// source membership. Add names one member per vector set; Remove names vector
// sets the space no longer contains.
type VectorIndexUpdate struct {
	GenerationID string
	VectorSpace  EmbeddingVectorSpaceRecord
	// Created reports a generation made for this update. It goes live only
	// when published; until then searches keep reading the prior head.
	Created bool
	Add     []VectorIndexMember
	Remove  []string
}

// PrepareVectorIndexUpdate chooses the generation to update and lists the
// vector sets to add and remove. It updates the current head's generation in
// place unless rebuild is set or no head exists; then it creates a new
// generation that replaces the head only when published. Before an in-place
// change, it bumps the generation's revision and clears the head's source
// checksum so both active and new readers detect the change.
func (s *Processing) PrepareVectorIndexUpdate(ctx context.Context, claim VectorIndexBuildClaim, source VectorIndexSource,
	rebuild bool, at time.Time,
) (VectorIndexUpdate, error) {
	if source.VectorSpaceID != claim.VectorSpaceID || source.ManifestChecksum != claim.SourceManifestChecksum {
		return VectorIndexUpdate{}, ErrVectorIndexBuildFenced
	}
	backend, err := s.VectorStore(ctx)
	if err != nil {
		return VectorIndexUpdate{}, err
	}
	update := VectorIndexUpdate{}
	desired := make(map[string]VectorIndexMember, len(source.Members))
	for _, member := range source.Members {
		if _, exists := desired[member.VectorSetID]; !exists {
			desired[member.VectorSetID] = member
		}
	}
	var model vector.Generation
	err = s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		if err := requireVectorIndexBuildClaimTx(ctx, tx, claim, at); err != nil {
			return err
		}
		space, err := LoadVectorSpaceTx(ctx, tx, claim.VectorSpaceID)
		if err != nil {
			return err
		}
		model, err = vectorStoreModel(space)
		if err != nil {
			return err
		}
		if err := backend.validateSpaceShape(model); err != nil {
			return err
		}
		update.VectorSpace = space
		var headGeneration string
		var headReclaiming int64
		err = tx.QueryRowContext(ctx, `SELECT h.generation_id, g.reclaiming
			FROM vector_index_heads h
			JOIN vector_index_generations g ON g.generation_id=h.generation_id
			WHERE h.vector_space_id=$1`, claim.VectorSpaceID).Scan(&headGeneration, &headReclaiming)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		canReuseHead := false
		if headGeneration != "" && !rebuild && headReclaiming == 0 {
			registered, tablePresent, err := s.vectorGenerationStorageStateTx(ctx, tx, headGeneration)
			if err != nil {
				return err
			}
			canReuseHead = registered && tablePresent
		}
		if canReuseHead {
			update.GenerationID = headGeneration
		} else if update.GenerationID, err = s.unpublishedVectorIndexGenerationTx(ctx, tx, claim.VectorSpaceID, headGeneration); err != nil {
			return err
		} else if update.GenerationID == "" {
			if update.GenerationID, err = corestore.NewUUIDv4(); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO vector_index_generations(generation_id,vector_space_id,created_at,revision,reclaiming)
				VALUES($1,$2,$3,1,0)`, update.GenerationID, claim.VectorSpaceID, at.UTC().Format(corestore.TimestampLayout)); err != nil {
				return err
			}
			update.Created = true
		} else {
			update.Created = true
		}
		indexed, err := vectorIndexSetCoverageTx(ctx, tx, s.PostgresSchema != "", update.GenerationID)
		if err != nil {
			return err
		}
		for setID := range indexed {
			if _, keep := desired[setID]; !keep {
				update.Remove = append(update.Remove, setID)
			}
		}
		for setID, member := range desired {
			stamped, present := indexed[setID]
			if !stamped {
				update.Add = append(update.Add, member)
			}
			if !present {
				if _, err := tx.ExecContext(ctx, `INSERT INTO vector_index_sets(generation_id,vector_set_id,vector_space_id) VALUES($1,$2,$3)`,
					update.GenerationID, setID, claim.VectorSpaceID); err != nil {
					return err
				}
			}
		}
		if !update.Created && (len(update.Add) != 0 || len(update.Remove) != 0) {
			if _, err := tx.ExecContext(ctx, `UPDATE vector_index_generations SET revision=revision+1 WHERE generation_id=$1`, update.GenerationID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE vector_index_heads SET source_manifest_checksum='' WHERE vector_space_id=$1`, claim.VectorSpaceID); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return VectorIndexUpdate{}, err
	}
	slices.Sort(update.Remove)
	slices.SortFunc(update.Add, func(a, b VectorIndexMember) int { return cmp.Compare(a.VectorSetID, b.VectorSetID) })
	// Kit registration runs outside the catalog transaction: on SQLite both
	// use the single writer connection.
	state := vector.StateActive
	if update.Created {
		state = vector.StateBuilding
	}
	if err := backend.ensureGeneration(ctx, update.GenerationID, model, state); err != nil {
		return VectorIndexUpdate{}, fmt.Errorf("registering vector index generation: %w", err)
	}
	return update, nil
}

// unpublishedVectorIndexGenerationTx resumes a generation an interrupted
// rebuild created for this space, so a retry keeps the sets it already saved.
// Generations reserved for reclamation (reclaiming != 0) or whose Kit physical
// table or saved chunk coverage was lost after registration are never resumed.
func (s *Processing) unpublishedVectorIndexGenerationTx(ctx context.Context, tx *sql.Tx, space, head string) (string, error) {
	var candidates []string
	if err := corestore.QueryRows(ctx, tx, `SELECT g.generation_id FROM vector_index_generations g
		LEFT JOIN vector_store_generations k ON k.gen_key=g.generation_id
		WHERE g.vector_space_id=$1 AND g.generation_id<>$2 AND g.reclaiming=0 AND COALESCE(k.state,$3)=$3
		  AND NOT EXISTS(SELECT 1 FROM vector_index_reader_leases l WHERE l.generation_id=g.generation_id)
		ORDER BY g.created_at DESC, g.generation_id`, []any{space, head, string(vector.StateBuilding)}, func(rows *sql.Rows) error {
		var generation string
		if err := rows.Scan(&generation); err != nil {
			return err
		}
		candidates = append(candidates, generation)
		return nil
	}); err != nil {
		return "", err
	}
	for _, candidate := range candidates {
		intact, err := s.vectorGenerationCoverageIntactTx(ctx, tx, candidate, false)
		if err != nil {
			return "", err
		}
		if intact {
			return candidate, nil
		}
	}
	return "", nil
}

// vectorGenerationStorageStateTx reports whether generationID is registered in
// Kit's generation catalog and whether its physical vector storage table exists.
// It uses a single O(1) catalog lookup so routine incremental refreshes can
// force a replacement generation before Kit's EnsureGeneration recreates a
// missing table underneath surviving stamps or rowid mappings.
func (s *Processing) vectorGenerationStorageStateTx(ctx context.Context, tx *sql.Tx, generationID string) (registered, tablePresent bool, err error) {
	if s.PostgresSchema != "" {
		var kitGenID int64
		err = tx.QueryRowContext(ctx, `SELECT id FROM vector_store_generations WHERE gen_key=$1`, generationID).Scan(&kitGenID)
		if errors.Is(err, sql.ErrNoRows) {
			return false, false, nil
		}
		if err != nil {
			return false, false, err
		}
		chunksTable := pgx.Identifier{pgschema.VectorSchema(s.PostgresSchema), fmt.Sprintf("vector_store_chunks_g%d", kitGenID)}.Sanitize()
		if err = tx.QueryRowContext(ctx, `SELECT to_regclass($1) IS NOT NULL`, chunksTable).Scan(&tablePresent); err != nil {
			return true, false, err
		}
		return true, tablePresent, nil
	}
	var ordinal int64
	err = tx.QueryRowContext(ctx, `SELECT ordinal FROM vector_store_generations WHERE gen_key=$1`, generationID).Scan(&ordinal)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	vecTable := fmt.Sprintf("vector_store_v%d", ordinal)
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name=$1)`, vecTable).Scan(&tablePresent); err != nil {
		return true, false, err
	}
	return true, tablePresent, nil
}

func requireLiveVectorIndexGenerationTx(ctx context.Context, tx *sql.Tx, generationID, vectorSpaceID string) (string, int64, error) {
	var createdAt string
	var revision, reclaiming int64
	err := tx.QueryRowContext(ctx, `SELECT created_at,revision,reclaiming FROM vector_index_generations
		WHERE generation_id=$1 AND vector_space_id=$2`, generationID, vectorSpaceID).Scan(&createdAt, &revision, &reclaiming)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && reclaiming != 0) {
		return "", 0, ErrVectorIndexBuildFenced
	}
	return createdAt, revision, err
}

// RemoveVectorIndexSets deletes vector sets that left generationID. Claim
// verification, vector deletion, and catalog removal run in one atomic
// transaction on both SQLite and PostgreSQL, and never touch other generations.
func (s *Processing) RemoveVectorIndexSets(ctx context.Context, claim VectorIndexBuildClaim, generationID string, setIDs []string, at time.Time) error {
	if len(setIDs) == 0 {
		return nil
	}
	backend, err := s.VectorStore(ctx)
	if err != nil {
		return err
	}
	return s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		if err := requireVectorIndexBuildClaimTx(ctx, tx, claim, at); err != nil {
			return err
		}
		if _, _, err := requireLiveVectorIndexGenerationTx(ctx, tx, generationID, claim.VectorSpaceID); err != nil {
			return err
		}
		keys, err := vectorIndexSetKeysTx(ctx, tx, generationID, setIDs)
		if err != nil || len(keys) == 0 {
			return err
		}
		if backend.sqliteWriter != nil {
			// sqlite-vec rows are not tied to vector_index_sets by foreign keys,
			// so Kit removes them in the same write transaction before the set
			// rows disappear. PostgreSQL cascades from vector_index_sets.
			if err := backend.deleteSQLiteTx(ctx, tx, keys); err != nil {
				return err
			}
		}
		return ExecInChunks(ctx, tx, `DELETE FROM vector_index_sets WHERE generation_id=$1 AND set_key IN (`, keys, generationID)
	})
}

func vectorIndexSetKeysTx(ctx context.Context, q corestore.MetadataQuerier, generationID string, setIDs []string) ([]int64, error) {
	keys := make([]int64, 0, len(setIDs))
	err := QueryInChunks(ctx, q, `SELECT set_key FROM vector_index_sets WHERE generation_id=$1 AND vector_set_id IN (`, setIDs,
		func(rows *sql.Rows) error {
			var key int64
			if err := rows.Scan(&key); err != nil {
				return err
			}
			keys = append(keys, key)
			return nil
		}, generationID)
	slices.Sort(keys)
	return keys, err
}

// IndexedVectorSet pairs a canonical vector set with its catalog identity.
type IndexedVectorSet struct {
	VectorSetID string
	Set         document.VectorSetV1
}

// SaveVectorIndexSets writes vector sets into a generation inside one atomic
// transaction that verifies the build claim on both SQLite and PostgreSQL.
func (s *Processing) SaveVectorIndexSets(ctx context.Context, claim VectorIndexBuildClaim, generationID string,
	sets []IndexedVectorSet, at time.Time,
) error {
	if len(sets) == 0 {
		return nil
	}
	backend, err := s.VectorStore(ctx)
	if err != nil {
		return err
	}
	ids := make([]string, len(sets))
	for i, item := range sets {
		if item.Set.VectorSpaceFingerprint != claim.VectorSpaceID {
			return errors.New("vector index set belongs to another vector space")
		}
		ids[i] = item.VectorSetID
	}
	return s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		if err := requireVectorIndexBuildClaimTx(ctx, tx, claim, at); err != nil {
			return err
		}
		if _, _, err := requireLiveVectorIndexGenerationTx(ctx, tx, generationID, claim.VectorSpaceID); err != nil {
			return err
		}
		byID := make(map[string]int64, len(sets))
		err := QueryInChunks(ctx, tx, `SELECT vector_set_id, set_key FROM vector_index_sets WHERE generation_id=$1 AND vector_set_id IN (`, ids,
			func(rows *sql.Rows) error {
				var id string
				var key int64
				if err := rows.Scan(&id, &key); err != nil {
					return err
				}
				byID[id] = key
				return nil
			}, generationID)
		if err != nil {
			return err
		}
		items := make([]indexedVectorSet, len(sets))
		for i, item := range sets {
			key, ok := byID[item.VectorSetID]
			if !ok {
				return ErrVectorIndexSourceStale
			}
			items[i] = indexedVectorSet{setKey: key, set: item.Set}
		}
		if backend.pg != nil {
			return backend.savePostgres(ctx, tx, generationID, items)
		}
		return backend.saveSQLiteTx(ctx, tx, generationID, items)
	})
}

// PublishVectorIndexGeneration makes the generation the space's head once it
// holds exactly the claimed source membership. Searches then read it, and a
// replaced generation stays readable until its leases end.
func (s *Processing) PublishVectorIndexGeneration(ctx context.Context, claim VectorIndexBuildClaim,
	generationID string, at time.Time,
) (VectorIndexGenerationRecord, error) {
	record := VectorIndexGenerationRecord{ID: generationID, VectorSpaceID: claim.VectorSpaceID,
		SourceManifestChecksum: claim.SourceManifestChecksum}
	var replaced string
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		if err := requireVectorIndexBuildClaimTx(ctx, tx, claim, at); err != nil {
			return err
		}
		createdAt, revision, err := requireLiveVectorIndexGenerationTx(ctx, tx, generationID, claim.VectorSpaceID)
		if err != nil {
			return err
		}
		record.CreatedAt = createdAt
		record.Revision = revision
		current, err := s.CaptureVectorIndexSourceTx(ctx, tx, claim.VectorSpaceID)
		if errors.Is(err, corestore.ErrNotFound) || err == nil && current.ManifestChecksum != claim.SourceManifestChecksum {
			return ErrVectorIndexSourceStale
		}
		if err != nil {
			return err
		}
		desired := make(map[string]struct{}, len(current.Members))
		for _, member := range current.Members {
			desired[member.VectorSetID] = struct{}{}
		}
		indexed, err := vectorIndexSetCoverageTx(ctx, tx, s.PostgresSchema != "", generationID)
		if err != nil {
			return err
		}
		if len(indexed) != len(desired) {
			return ErrVectorIndexCandidateIncomplete
		}
		for setID, stamped := range indexed {
			if _, wanted := desired[setID]; !wanted || !stamped {
				return ErrVectorIndexCandidateIncomplete
			}
		}
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(vs.row_count),0) FROM vector_index_sets d
			JOIN embedding_vector_sets vs ON vs.vector_set_id=d.vector_set_id WHERE d.generation_id=$1`,
			generationID).Scan(&record.RowCount); err != nil {
			return err
		}
		err = tx.QueryRowContext(ctx, `SELECT generation_id FROM vector_index_heads WHERE vector_space_id=$1`,
			claim.VectorSpaceID).Scan(&replaced)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO vector_index_heads(
			vector_space_id,generation_id,source_manifest_checksum,row_count) VALUES($1,$2,$3,$4)
			ON CONFLICT(vector_space_id) DO UPDATE SET generation_id=excluded.generation_id,
			source_manifest_checksum=excluded.source_manifest_checksum,row_count=excluded.row_count`, claim.VectorSpaceID,
			generationID, claim.SourceManifestChecksum, record.RowCount); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM vector_index_unsupported_spaces WHERE vector_space_id=$1`, claim.VectorSpaceID); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE vector_index_build_jobs SET lease_expires_at=$1
			WHERE vector_space_id=$2 AND fencing_token=$3`, at.UTC().Format(corestore.TimestampLayout), claim.VectorSpaceID, claim.FencingToken)
		return err
	})
	if err != nil {
		return VectorIndexGenerationRecord{}, err
	}
	backend, err := s.VectorStore(ctx)
	if err != nil {
		return VectorIndexGenerationRecord{}, err
	}
	if err := backend.setState(ctx, generationID, vector.StateActive); err != nil {
		return VectorIndexGenerationRecord{}, err
	}
	if replaced != "" && replaced != generationID {
		// Reclamation drops the replaced rows once no reader holds them.
		if err := backend.setState(ctx, replaced, vector.StateRetired); err != nil && !errors.Is(err, vector.ErrGenerationNotFound) {
			return VectorIndexGenerationRecord{}, err
		}
	}
	return record, nil
}

// ErrVectorIndexCandidateIncomplete reports a generation that does not yet
// hold exactly the source membership it would publish.
var ErrVectorIndexCandidateIncomplete = errors.New("vector index generation does not match its source membership")

// VectorIndexHead is the publication metadata needed by an idle worker scan.
// An empty SourceManifestChecksum marks a head whose rows are changing.
type VectorIndexHead struct {
	GenerationID           string
	SourceManifestChecksum string
	RowCount               int
}

func (s *Processing) ActiveVectorIndexHead(ctx context.Context, vectorSpaceID string) (VectorIndexHead, error) {
	return activeVectorIndexHeadTx(ctx, s.DB, vectorSpaceID)
}

func activeVectorIndexHeadTx(ctx context.Context, q corestore.MetadataQuerier, vectorSpaceID string) (VectorIndexHead, error) {
	var head VectorIndexHead
	err := q.QueryRowContext(ctx, `SELECT generation_id,source_manifest_checksum,row_count
		FROM vector_index_heads WHERE vector_space_id=$1`, vectorSpaceID).Scan(&head.GenerationID, &head.SourceManifestChecksum, &head.RowCount)
	if errors.Is(err, sql.ErrNoRows) {
		return head, corestore.ErrNotFound
	}
	return head, err
}

// ActiveVectorIndexGeneration returns the published head of a space.
func (s *Processing) ActiveVectorIndexGeneration(ctx context.Context, vectorSpaceID string) (VectorIndexGenerationRecord, error) {
	return loadPublishedVectorIndexGenerationTx(ctx, s.DB, vectorSpaceID)
}

func loadPublishedVectorIndexGenerationTx(ctx context.Context, q corestore.MetadataQuerier, vectorSpaceID string) (VectorIndexGenerationRecord, error) {
	record := VectorIndexGenerationRecord{VectorSpaceID: vectorSpaceID}
	err := q.QueryRowContext(ctx, `SELECT h.generation_id,h.source_manifest_checksum,h.row_count,g.revision,g.created_at
		FROM vector_index_heads h JOIN vector_index_generations g ON g.generation_id=h.generation_id
		WHERE h.vector_space_id=$1 AND g.vector_space_id=$1`, vectorSpaceID).Scan(&record.ID,
		&record.SourceManifestChecksum, &record.RowCount, &record.Revision, &record.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return record, corestore.ErrNotFound
	}
	return record, err
}

// LoadVectorIndexGeneration returns a generation, with head metadata when it
// is published.
func (s *Processing) LoadVectorIndexGeneration(ctx context.Context, generationID string) (VectorIndexGenerationRecord, error) {
	record := VectorIndexGenerationRecord{ID: generationID}
	err := s.DB.QueryRowContext(ctx, `SELECT g.vector_space_id,g.revision,g.created_at,COALESCE(h.source_manifest_checksum,''),COALESCE(h.row_count,0)
		FROM vector_index_generations g LEFT JOIN vector_index_heads h ON h.generation_id=g.generation_id
		WHERE g.generation_id=$1`, generationID).Scan(&record.VectorSpaceID, &record.Revision, &record.CreatedAt,
		&record.SourceManifestChecksum, &record.RowCount)
	if errors.Is(err, sql.ErrNoRows) {
		return record, corestore.ErrNotFound
	}
	return record, err
}

// AcquireVectorIndexGeneration leases the published generation whose source
// matches current membership. The check uses a read snapshot before the
// lease. Callers that need the source current at use time re-check it, as
// semanticSearchAuthorityFence does.
func (s *Processing) AcquireVectorIndexGeneration(ctx context.Context, vectorSpaceID, owner string,
	at time.Time, duration time.Duration,
) (VectorIndexReaderLease, error) {
	if err := ValidateEmbeddingCatalogText(owner, "vector index reader owner"); err != nil {
		return VectorIndexReaderLease{}, err
	}
	if at.IsZero() || duration <= 0 {
		return VectorIndexReaderLease{}, errors.New("vector index reader lease is invalid")
	}
	leaseID, err := corestore.NewUUIDv4()
	if err != nil {
		return VectorIndexReaderLease{}, err
	}
	lease := VectorIndexReaderLease{ID: leaseID, FencingToken: 1, ExpiresAt: at.UTC().Add(duration)}
	err = s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var err error
		lease.Generation, err = loadPublishedVectorIndexGenerationTx(ctx, tx, vectorSpaceID)
		if err != nil {
			return err
		}
		current, err := s.VectorIndexSourceChecksumTx(ctx, tx, vectorSpaceID)
		if err != nil {
			return err
		}
		if current != lease.Generation.SourceManifestChecksum {
			return ErrVectorIndexSourceStale
		}
		return nil
	})
	if err != nil {
		return lease, err
	}
	err = s.WithBookkeepingTx(ctx, func(tx *sql.Tx) error {
		return InsertVectorIndexReaderLeaseTx(ctx, tx, lease, owner, s.PostgresSchema != "")
	})
	return lease, err
}

func InsertVectorIndexReaderLeaseTx(ctx context.Context, tx *sql.Tx, lease VectorIndexReaderLease, owner string, postgres bool) error {
	result, err := tx.ExecContext(ctx, `INSERT INTO vector_index_reader_leases(
		lease_id,generation_id,owner,fencing_token,lease_expires_at)
		SELECT $1,generation_id,$2,$3,$4 FROM vector_index_heads
		WHERE vector_space_id=$5 AND generation_id=$6 AND source_manifest_checksum=$7`,
		lease.ID, corestore.StoredString(postgres, owner), lease.FencingToken, lease.ExpiresAt.Format(corestore.TimestampLayout),
		lease.Generation.VectorSpaceID, lease.Generation.ID, lease.Generation.SourceManifestChecksum)
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows == 0 {
		return ErrVectorIndexSourceStale
	}
	return nil
}

func (s *Processing) ReadVectorIndexVectorSet(ctx context.Context, reader RenditionBlobReader, member VectorIndexMember) ([]byte, error) {
	if err := ValidateCatalogSHA256(member.VectorSetID, "vector index vector-set ID"); err != nil {
		return nil, err
	}
	if err := ValidateCatalogSHA256(member.PayloadBlobHash, "vector index payload blob hash"); err != nil {
		return nil, err
	}
	if member.PayloadSize < 1 || member.PayloadSize > 64<<20 {
		return nil, errors.New("vector index payload size exceeds bounds")
	}
	data, err := readEmbeddingArtifact(ctx, reader, importedProcessingBlob{hash: member.PayloadBlobHash, size: member.PayloadSize})
	if isMissingVectorPayload(err) {
		return nil, fmt.Errorf("%w: vector set %s blob %s", ErrVectorSetUnavailable,
			member.VectorSetID, member.PayloadBlobHash)
	}
	if err != nil {
		return nil, fmt.Errorf("reading vector set %s blob %s: %w",
			member.VectorSetID, member.PayloadBlobHash, err)
	}
	return data, nil
}

func (s *Processing) ReleaseVectorIndexGeneration(ctx context.Context, leaseID string, fencingToken int64, at time.Time) error {
	return s.WithBookkeepingTx(ctx, func(tx *sql.Tx) error {
		var token int64
		var rawExpiry string
		err := tx.QueryRowContext(ctx, `SELECT fencing_token,lease_expires_at
			FROM vector_index_reader_leases WHERE lease_id=$1`, leaseID).Scan(&token, &rawExpiry)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrVectorIndexLeaseFenced
		}
		if err != nil {
			return err
		}
		expires, parseErr := time.Parse(corestore.TimestampLayout, rawExpiry)
		if parseErr != nil || token != fencingToken || !expires.After(at.UTC()) {
			_, _ = tx.ExecContext(ctx, `DELETE FROM vector_index_reader_leases WHERE lease_id=$1`, leaseID)
			return ErrVectorIndexLeaseFenced
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM vector_index_reader_leases
			WHERE lease_id=$1 AND fencing_token=$2`, leaseID, fencingToken)
		return err
	})
}

// ReclaimVectorIndexGenerations atomically reserves generations that no head,
// unexpired reader lease, unexpired build, or resumable partial build for
// unchanged source membership still needs, drops their Kit vector storage, and
// deletes their catalog rows. Reserving candidates with reclaiming=1 before
// leaving the transaction prevents a concurrent builder from resuming or
// publishing a generation while its vectors are being destroyed.
func (s *Processing) ReclaimVectorIndexGenerations(ctx context.Context, at time.Time) (int, error) {
	var generations []string
	err := s.WithBookkeepingTx(ctx, func(tx *sql.Tx) error {
		cutoff := at.UTC().Format(corestore.TimestampLayout)
		if _, err := tx.ExecContext(ctx, `DELETE FROM vector_index_reader_leases
			WHERE lease_expires_at<=$1`, cutoff); err != nil {
			return err
		}
		type candidate struct {
			id    string
			space string
		}
		var candidates []candidate
		spaces := map[string]struct{}{}
		if err := corestore.QueryRows(ctx, tx, `SELECT g.generation_id, g.vector_space_id FROM vector_index_generations g
			WHERE g.reclaiming=0
			  AND NOT EXISTS(SELECT 1 FROM vector_index_heads h WHERE h.generation_id=g.generation_id)
			  AND NOT EXISTS(SELECT 1 FROM vector_index_reader_leases l WHERE l.generation_id=g.generation_id)
			  AND NOT EXISTS(SELECT 1 FROM vector_index_build_jobs j
			      WHERE j.vector_space_id=g.vector_space_id AND j.lease_expires_at>$1)
			ORDER BY g.generation_id`, []any{cutoff}, func(rows *sql.Rows) error {
			var item candidate
			if err := rows.Scan(&item.id, &item.space); err != nil {
				return err
			}
			candidates = append(candidates, item)
			spaces[item.space] = struct{}{}
			return nil
		}); err != nil {
			return err
		}
		keep := map[string]bool{}
		for space := range spaces {
			gen, err := s.resumablePartialGenerationTx(ctx, tx, space)
			if err != nil {
				return err
			}
			if gen != "" {
				keep[gen] = true
			}
		}
		for _, item := range candidates {
			if keep[item.id] {
				continue
			}
			if _, err := tx.ExecContext(ctx, `UPDATE vector_index_generations SET reclaiming=1
				WHERE generation_id=$1 AND reclaiming=0`, item.id); err != nil {
				return err
			}
		}
		return corestore.QueryRows(ctx, tx, `SELECT generation_id FROM vector_index_generations
			WHERE reclaiming=1 ORDER BY generation_id`, nil, func(rows *sql.Rows) error {
			var generation string
			if err := rows.Scan(&generation); err != nil {
				return err
			}
			generations = append(generations, generation)
			return nil
		})
	})
	if err != nil {
		return 0, err
	}
	backend, err := s.VectorStore(ctx)
	if errors.Is(err, ErrVectorIndexBackendUnavailable) {
		backend = nil
	} else if err != nil {
		return 0, err
	}
	removed := 0
	for _, generation := range generations {
		if backend != nil {
			if err := backend.reclaim(ctx, generation); err != nil {
				return removed, fmt.Errorf("reclaiming vector index generation %s: %w", generation, err)
			}
		}
		err := s.WithBookkeepingTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `DELETE FROM vector_index_sets WHERE generation_id=$1`, generation); err != nil {
				return err
			}
			result, err := tx.ExecContext(ctx, `DELETE FROM vector_index_generations
				WHERE generation_id=$1 AND reclaiming=1`, generation)
			if err != nil {
				return err
			}
			count, err := result.RowsAffected()
			removed += int(count)
			return err
		})
		if err != nil {
			return removed, err
		}
	}
	// Also drop any orphaned Kit generation that no longer has a matching
	// vector_index_generations record and still owns physical storage (whether
	// not yet retired, or retired before a crash interrupted dropping its
	// stamps/chunks/table). Kit retains retired tombstone rows once storage is
	// gone, so completed tombstones are skipped. PrepareVectorIndexUpdate
	// always commits vector_index_generations before registering with Kit, so a
	// Kit-only generation cannot belong to a live build.
	if backend != nil {
		var orphanQuery string
		var orphanArgs []any
		if s.PostgresSchema != "" {
			chunksSchema := pgx.Identifier{pgschema.VectorSchema(s.PostgresSchema)}.Sanitize()
			orphanQuery = `SELECT k.gen_key FROM vector_store_generations k
				WHERE NOT EXISTS(SELECT 1 FROM vector_index_generations g WHERE g.generation_id=k.gen_key)
				  AND (
					k.state<>$1
					OR EXISTS(SELECT 1 FROM vector_store_stamps st WHERE st.generation_id=k.id)
					OR to_regclass($2 || '.vector_store_chunks_g' || k.id) IS NOT NULL
				  )
				ORDER BY k.gen_key`
			orphanArgs = []any{string(vector.StateRetired), chunksSchema}
		} else {
			orphanQuery = `SELECT k.gen_key FROM vector_store_generations k
				WHERE NOT EXISTS(SELECT 1 FROM vector_index_generations g WHERE g.generation_id=k.gen_key)
				  AND (
					k.state<>$1
					OR EXISTS(SELECT 1 FROM vector_store_stamps st WHERE st.ordinal=k.ordinal)
					OR EXISTS(SELECT 1 FROM vector_store_chunks c WHERE c.ordinal=k.ordinal)
					OR EXISTS(SELECT 1 FROM sqlite_master m WHERE m.type='table' AND m.name='vector_store_v' || k.ordinal)
				  )
				ORDER BY k.gen_key`
			orphanArgs = []any{string(vector.StateRetired)}
		}
		var orphans []string
		if err := corestore.QueryRows(ctx, s.DB, orphanQuery, orphanArgs, func(rows *sql.Rows) error {
			var genKey string
			if err := rows.Scan(&genKey); err != nil {
				return err
			}
			orphans = append(orphans, genKey)
			return nil
		}); err != nil {
			return removed, fmt.Errorf("listing orphaned vector store generations: %w", err)
		}
		for _, orphan := range orphans {
			if err := backend.reclaim(ctx, orphan); err != nil {
				return removed, fmt.Errorf("reclaiming orphaned vector store generation %s: %w", orphan, err)
			}
			removed++
		}
	}
	return removed, nil
}

// resumablePartialGenerationTx returns the newest unpublished building
// generation whose space still has the same source membership as its last build
// attempt and no published head matching that membership. Keeping it lets later
// scans retry only missing payloads instead of re-indexing healthy sets.
func (s *Processing) resumablePartialGenerationTx(ctx context.Context, tx *sql.Tx, space string) (string, error) {
	var jobChecksum string
	err := tx.QueryRowContext(ctx, `SELECT source_manifest_checksum FROM vector_index_build_jobs
		WHERE vector_space_id=$1`, space).Scan(&jobChecksum)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	currentChecksum, err := s.VectorIndexSourceChecksumTx(ctx, tx, space)
	if errors.Is(err, corestore.ErrNotFound) || (err == nil && currentChecksum != jobChecksum) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	head, err := activeVectorIndexHeadTx(ctx, tx, space)
	if err != nil && !errors.Is(err, corestore.ErrNotFound) {
		return "", err
	}
	if err == nil && head.SourceManifestChecksum == currentChecksum {
		return "", nil
	}
	if s.PostgresSchema != "" {
		var installed bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
			SELECT 1 FROM pg_class c
			JOIN pg_namespace m ON m.oid = c.relnamespace
			WHERE m.nspname = $1 AND c.relname = 'vector_store_generations'
		)`, s.PostgresSchema).Scan(&installed); err != nil {
			return "", err
		}
		if !installed {
			return "", nil
		}
	}
	return s.unpublishedVectorIndexGenerationTx(ctx, tx, space, head.GenerationID)
}

// vectorIndexSetCoverageTx maps each vector set of generationID to whether Kit
// has stamped its rows in that generation.
func vectorIndexSetCoverageTx(ctx context.Context, q corestore.MetadataQuerier, postgres bool, generationID string) (map[string]bool, error) {
	join := `LEFT JOIN vector_store_stamps st ON st.ordinal=k.ordinal AND st.doc_key=d.set_key`
	if postgres {
		join = `LEFT JOIN vector_store_stamps st ON st.generation_id=k.id AND st.doc_key=d.set_key`
	}
	coverage := make(map[string]bool)
	err := corestore.QueryRows(ctx, q, `SELECT d.vector_set_id, st.doc_key IS NOT NULL FROM vector_index_sets d
		LEFT JOIN vector_store_generations k ON k.gen_key=d.generation_id `+join+`
		WHERE d.generation_id=$1`, []any{generationID}, func(rows *sql.Rows) error {
		var setID string
		var stamped bool
		if err := rows.Scan(&setID, &stamped); err != nil {
			return err
		}
		coverage[setID] = stamped
		return nil
	})
	return coverage, err
}

// ExecInChunks runs prefix followed by an IN list of at most
// PhotoSelectionChunkSize IDs and a closing parenthesis, once per chunk.
func ExecInChunks[T any](ctx context.Context, tx *sql.Tx, prefix string, ids []T, args ...any) error {
	for chunk := range slices.Chunk(ids, PhotoSelectionChunkSize) {
		if _, err := tx.ExecContext(ctx, prefix+corestore.NumberedPlaceholders(len(chunk), len(args))+`)`,
			append(slices.Clone(args), auditstore.AnyArgs(chunk)...)...); err != nil {
			return err
		}
	}
	return nil
}

func (s *Processing) ReplaceVectorIndexUnavailableCoverage(ctx context.Context, coverage []VectorIndexUnavailableCoverage) error {
	return s.WithBookkeepingTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM vector_index_unavailable_coverage`); err != nil {
			return err
		}
		for _, item := range coverage {
			if !item.ExternalReembeddingRequired {
				return errors.New("unavailable vector coverage must require external re-embedding")
			}
			for _, missing := range item.Missing {
				if _, err := tx.ExecContext(ctx, `INSERT INTO vector_index_unavailable_coverage(
					vector_space_id,source_manifest_checksum,embedding_set_id,vector_set_id,
					payload_blob_hash,external_reembedding_required) VALUES($1,$2,$3,$4,$5,1)`,
					item.VectorSpaceID, item.SourceManifestChecksum, missing.EmbeddingSetID,
					missing.VectorSetID, missing.PayloadBlobHash); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// RecordVectorIndexUnsupportedSpace records that the claimed source membership
// for claim.VectorSpaceID cannot be indexed by this backend (for example,
// PostgreSQL half-precision range overflow or unsupported vector dimensions)
// so pending-work checks allow idle shutdown until authoritative membership
// changes.
func (s *Processing) RecordVectorIndexUnsupportedSpace(ctx context.Context, claim VectorIndexBuildClaim, reason string, at time.Time) error {
	if err := ValidateEmbeddingCatalogText(reason, "unsupported vector space reason"); err != nil {
		return err
	}
	if at.IsZero() {
		return errors.New("unsupported vector space timestamp is required")
	}
	return s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		if err := requireVectorIndexBuildClaimTx(ctx, tx, claim, at); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO vector_index_unsupported_spaces(
			vector_space_id,source_manifest_checksum,reason,recorded_at) VALUES($1,$2,$3,$4)
			ON CONFLICT(vector_space_id) DO UPDATE SET
			source_manifest_checksum=excluded.source_manifest_checksum,
			reason=excluded.reason,
			recorded_at=excluded.recorded_at`,
			claim.VectorSpaceID, claim.SourceManifestChecksum, reason, at.UTC().Format(corestore.TimestampLayout))
		return err
	})
}

// VectorIndexPublicationPending reports work the recurring publisher can finish.
// Missing payloads already reported for this exact source require external
// re-embedding, and spaces whose shape or recorded membership cannot be
// indexed by this backend do not keep background work active indefinitely.
func (s *Processing) VectorIndexPublicationPending(ctx context.Context, space string) (bool, error) {
	backend, err := s.VectorStore(ctx)
	if errors.Is(err, ErrVectorIndexBackendUnavailable) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	vecSpace, err := LoadVectorSpaceTx(ctx, s.DB, space)
	if errors.Is(err, corestore.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	model, err := vectorStoreModel(vecSpace)
	if err != nil {
		return false, err
	}
	if err := backend.validateSpaceShape(model); errors.Is(err, ErrVectorIndexSpaceUnsupported) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	source, err := s.CaptureVectorIndexSource(ctx, space)
	if errors.Is(err, corestore.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var pending bool
	err = s.DB.QueryRowContext(ctx, `SELECT NOT EXISTS (
 SELECT 1 FROM vector_index_heads WHERE vector_space_id=$1 AND source_manifest_checksum=$2
 ) AND NOT EXISTS (
 SELECT 1 FROM vector_index_unavailable_coverage
 WHERE vector_space_id=$3 AND source_manifest_checksum=$4 AND external_reembedding_required=1
 ) AND NOT EXISTS (
 SELECT 1 FROM vector_index_unsupported_spaces
 WHERE vector_space_id=$5 AND source_manifest_checksum=$6
 )`, space, source.ManifestChecksum, space, source.ManifestChecksum, space, source.ManifestChecksum).Scan(&pending)
	return pending, err
}

// RenewVectorIndexBuild extends a valid build claim so a long update keeps
// its fence. It fails with ErrVectorIndexBuildFenced once another owner took
// the space.
func (s *Processing) RenewVectorIndexBuild(ctx context.Context, claim VectorIndexBuildClaim, at time.Time, lease time.Duration) (VectorIndexBuildClaim, error) {
	if lease <= 0 {
		return claim, errors.New("vector index build lease is invalid")
	}
	expires := at.UTC().Add(lease)
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		if err := requireVectorIndexBuildClaimTx(ctx, tx, claim, at); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE vector_index_build_jobs SET lease_expires_at=$1
			WHERE vector_space_id=$2 AND fencing_token=$3`, expires.Format(corestore.TimestampLayout), claim.VectorSpaceID, claim.FencingToken)
		return err
	})
	if err != nil {
		return claim, err
	}
	claim.ExpiresAt = expires
	return claim, nil
}

// VectorIndexAvailable reports whether this vault can hold a vector index.
// A PostgreSQL server without pgvector cannot, so semantic search stays off.
func (s *Processing) VectorIndexAvailable(ctx context.Context) (bool, error) {
	_, err := s.VectorStore(ctx)
	if errors.Is(err, ErrVectorIndexBackendUnavailable) {
		return false, nil
	}
	return err == nil, err
}

// VectorIndexGenerationIntact reports whether a published generation still has
// its Kit bookkeeping, stamps, physical vector storage, and complete per-set
// row coverage. Explicit rebuilds and restores call this so lost disposable
// vectors (for example, truncated or dropped companion tables) trigger a
// replacement rebuild from retained canonical vector sets instead of silently
// trusting unchanged catalog metadata.
func (s *Processing) VectorIndexGenerationIntact(ctx context.Context, generationID string) (bool, error) {
	if _, err := s.VectorStore(ctx); err != nil {
		return false, err
	}
	intact := false
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var reclaiming int64
		err := tx.QueryRowContext(ctx, `SELECT reclaiming FROM vector_index_generations WHERE generation_id=$1`,
			generationID).Scan(&reclaiming)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && reclaiming != 0) {
			return nil
		}
		if err != nil {
			return err
		}
		intact, err = s.vectorGenerationCoverageIntactTx(ctx, tx, generationID, true)
		return err
	})
	return intact, err
}

// vectorGenerationCoverageIntactTx reports whether generationID's Kit physical
// storage matches its catalog and stamp rows. When requireAllSetsStamped is
// true (published heads), generationID must be registered in StateActive with
// every vector_index_sets row stamped and backed by complete physical chunks.
// When requireAllSetsStamped is false (resumable building generations), an
// unregistered generation has no stamps yet and is intact; a registered one
// must be in StateBuilding with its physical table present and exact chunk
// coverage for every stamped set (with no orphaned stamps or stray chunk/vec
// rows).
func (s *Processing) vectorGenerationCoverageIntactTx(ctx context.Context, tx *sql.Tx, generationID string, requireAllSetsStamped bool) (bool, error) {
	expectedState := string(vector.StateBuilding)
	if requireAllSetsStamped {
		expectedState = string(vector.StateActive)
	}
	if s.PostgresSchema != "" {
		var kitGenID int64
		var state string
		err := tx.QueryRowContext(ctx, `SELECT id, state FROM vector_store_generations WHERE gen_key=$1`,
			generationID).Scan(&kitGenID, &state)
		if errors.Is(err, sql.ErrNoRows) {
			return !requireAllSetsStamped, nil
		}
		if err != nil {
			return false, err
		}
		if state != expectedState {
			return false, nil
		}
		chunksTable := pgx.Identifier{pgschema.VectorSchema(s.PostgresSchema), fmt.Sprintf("vector_store_chunks_g%d", kitGenID)}.Sanitize()
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT to_regclass($1) IS NOT NULL`, chunksTable).Scan(&exists); err != nil {
			return false, err
		}
		if !exists {
			return false, nil
		}
		expected, _, ok, err := vectorGenerationExpectedRowCountsTx(ctx, tx, generationID, "generation_id", kitGenID, requireAllSetsStamped)
		if err != nil || !ok {
			return false, err
		}
		matched := 0
		mismatch := false
		if err := corestore.QueryRows(ctx, tx, `SELECT doc_key, COUNT(*), COALESCE(MIN(chunk_index), -1), COALESCE(MAX(chunk_index), -1)
			FROM `+chunksTable+` GROUP BY doc_key`, nil, func(rows *sql.Rows) error {
			var docKey int64
			var count, minChunk, maxChunk int
			if err := rows.Scan(&docKey, &count, &minChunk, &maxChunk); err != nil {
				return err
			}
			want, ok := expected[docKey]
			if !ok || count != want || minChunk != 0 || maxChunk != want-1 {
				mismatch = true
				return nil
			}
			matched++
			return nil
		}); err != nil {
			return false, err
		}
		return !mismatch && matched == len(expected), nil
	}
	var ordinal int64
	var state string
	err := tx.QueryRowContext(ctx, `SELECT ordinal, state FROM vector_store_generations WHERE gen_key=$1`,
		generationID).Scan(&ordinal, &state)
	if errors.Is(err, sql.ErrNoRows) {
		return !requireAllSetsStamped, nil
	}
	if err != nil {
		return false, err
	}
	if state != expectedState {
		return false, nil
	}
	vecTable := fmt.Sprintf("vector_store_v%d", ordinal)
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name=$1)`,
		vecTable).Scan(&exists); err != nil {
		return false, err
	}
	if !exists {
		return false, nil
	}
	expected, expectedTotal, ok, err := vectorGenerationExpectedRowCountsTx(ctx, tx, generationID, "ordinal", ordinal, requireAllSetsStamped)
	if err != nil || !ok {
		return false, err
	}
	matched := 0
	mismatch := false
	if err := corestore.QueryRows(ctx, tx, `SELECT c.doc_key, COUNT(*), COALESCE(MIN(c.chunk_index), -1), COALESCE(MAX(c.chunk_index), -1)
		FROM vector_store_chunks c
		JOIN `+vecTable+` v ON v.rowid=c.vec_rowid
		WHERE c.ordinal=$1
		GROUP BY c.doc_key`, []any{ordinal}, func(rows *sql.Rows) error {
		var docKey int64
		var count, minChunk, maxChunk int
		if err := rows.Scan(&docKey, &count, &minChunk, &maxChunk); err != nil {
			return err
		}
		want, ok := expected[docKey]
		if !ok || count != want || minChunk != 0 || maxChunk != want-1 {
			mismatch = true
			return nil
		}
		matched++
		return nil
	}); err != nil {
		return false, err
	}
	if mismatch || matched != len(expected) {
		return false, nil
	}
	var chunkRows int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM vector_store_chunks WHERE ordinal=$1`, ordinal).Scan(&chunkRows); err != nil {
		return false, err
	}
	if chunkRows != expectedTotal {
		return false, nil
	}
	var vecRows int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+vecTable).Scan(&vecRows); err != nil {
		return false, err
	}
	return vecRows == expectedTotal, nil
}

func vectorGenerationExpectedRowCountsTx(ctx context.Context, tx *sql.Tx, generationID, stampCol string, stampKey int64, requireAllSetsStamped bool) (map[int64]int, int, bool, error) {
	expected := make(map[int64]int)
	expectedTotal := 0
	var query string
	var args []any
	if requireAllSetsStamped {
		query = `SELECT d.set_key, vs.row_count
			FROM vector_index_sets d
			JOIN embedding_vector_sets vs ON vs.vector_set_id=d.vector_set_id
			WHERE d.generation_id=$1`
		args = []any{generationID}
	} else {
		query = `SELECT d.set_key, vs.row_count
			FROM vector_index_sets d
			JOIN embedding_vector_sets vs ON vs.vector_set_id=d.vector_set_id
			JOIN vector_store_stamps st ON st.` + stampCol + `=$1 AND st.doc_key=d.set_key
			WHERE d.generation_id=$2`
		args = []any{stampKey, generationID}
	}
	if err := corestore.QueryRows(ctx, tx, query, args, func(rows *sql.Rows) error {
		var setKey int64
		var rowCount int
		if err := rows.Scan(&setKey, &rowCount); err != nil {
			return err
		}
		expected[setKey] = rowCount
		expectedTotal += rowCount
		return nil
	}); err != nil {
		return nil, 0, false, err
	}
	if requireAllSetsStamped && len(expected) == 0 {
		return nil, 0, false, nil
	}
	if requireAllSetsStamped {
		var stamped int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(DISTINCT d.set_key)
			FROM vector_index_sets d
			JOIN vector_store_stamps st ON st.`+stampCol+`=$1 AND st.doc_key=d.set_key
			WHERE d.generation_id=$2`, stampKey, generationID).Scan(&stamped); err != nil {
			return nil, 0, false, err
		}
		if stamped != len(expected) {
			return nil, 0, false, nil
		}
	}
	var totalStamps int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM vector_store_stamps WHERE `+stampCol+`=$1`, stampKey).Scan(&totalStamps); err != nil {
		return nil, 0, false, err
	}
	if totalStamps != len(expected) {
		return nil, 0, false, nil
	}
	return expected, expectedTotal, true, nil
}
