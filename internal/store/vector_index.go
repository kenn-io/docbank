package store

import (
	"bytes"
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

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/vectorindex"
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
	RowCount        int
	Dimensions      int
	contractVersion string
}

type VectorIndexSource struct {
	VectorSpaceID    string
	ManifestChecksum string
	Dimensions       int
	Metric           string
	Normalization    string
	Members          []VectorIndexMember
}

type VectorIndexBuildClaim struct {
	VectorSpaceID          string
	SourceManifestChecksum string
	Owner                  string
	FencingToken           int64
	ExpiresAt              time.Time
}

type VectorIndexGenerationRecord struct {
	ID                     string
	VectorSpaceID          string
	SourceManifestChecksum string
	IndexManifestChecksum  string
	Bytes                  []byte
	RowCount               int
	BuiltAt                string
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

func (s *Store) CaptureVectorIndexSource(ctx context.Context, vectorSpaceID string) (VectorIndexSource, error) {
	if err := validateCatalogSHA256(vectorSpaceID, "vector index vector-space ID"); err != nil {
		return VectorIndexSource{}, err
	}
	var source VectorIndexSource
	err := s.withStorageTx(ctx, func(tx *sql.Tx) error {
		var err error
		source, err = s.captureVectorIndexSourceTx(ctx, tx, vectorSpaceID)
		return err
	})
	return source, err
}

func (s *Store) captureVectorIndexSourceTx(ctx context.Context, tx *sql.Tx, vectorSpaceID string) (_ VectorIndexSource, retErr error) {
	space, err := loadVectorSpaceTx(ctx, tx, vectorSpaceID)
	if err != nil {
		return VectorIndexSource{}, err
	}
	fingerprints, err := document.CurrentPhotoQualityFingerprints()
	if err != nil {
		return VectorIndexSource{}, err
	}
	source := VectorIndexSource{VectorSpaceID: vectorSpaceID, Dimensions: space.Dimensions, Metric: space.Metric, Normalization: space.Normalization}
	var faceMembers []VectorIndexMember
	rows, err := tx.QueryContext(ctx, `SELECT es.embedding_set_id,vs.vector_set_id,vs.payload_blob_hash,vs.payload_size,vs.row_count,vs.dimensions,vs.contract_version,
		es.input_kind,es.binding_id,g.generation_id,g.source_version_id,g.profile_fingerprint,g.evidence_fingerprint,g.chunk_policy_fingerprint,
		(es.profile_fingerprint=h.profile_fingerprint AND es.vector_space_id=h.vector_space_id AND
		CASE WHEN es.input_kind='image' THEN
			`+s.imageEmbeddingPreviewEligibilitySQL("embedding_generation_inputs", "$1")+`
		ELSE `+embeddingAttachmentEligibilitySQL("es.content_version_id", "es.profile_fingerprint", "g.attachment_id")+` END)
		FROM embedding_heads h
		JOIN embedding_sets es ON es.embedding_set_id=h.embedding_set_id
		JOIN embedding_vector_sets vs ON vs.vector_set_id=es.vector_set_id
		JOIN embedding_input_generations g ON g.generation_id=es.input_generation_id
		JOIN content_versions v ON v.version_id=es.content_version_id
		JOIN nodes n ON n.id=v.node_id AND n.current_version_id=v.version_id AND n.trashed_at IS NULL
		WHERE h.vector_space_id=$2`, fingerprints.GridRecipe, vectorSpaceID)
	if err != nil {
		return VectorIndexSource{}, fmt.Errorf("listing vector index logical membership: %w", err)
	}
	defer func() { retErr = errors.Join(retErr, rows.Close()) }()
	for rows.Next() {
		var member VectorIndexMember
		var kind document.EmbeddingInputKind
		var binding string
		var generation EmbeddingInputGenerationRecord
		var eligible bool
		if err := rows.Scan(&member.EmbeddingSetID, &member.VectorSetID, &member.PayloadBlobHash, &member.PayloadSize, &member.RowCount, &member.Dimensions, &member.contractVersion,
			&kind, &binding, &generation.ID, &generation.SourceVersionID, &generation.ProcessingProfileFingerprint,
			&generation.EvidenceFingerprint, &generation.ChunkPolicyFingerprint, &eligible); err != nil {
			return VectorIndexSource{}, err
		}
		if kind == document.EmbeddingInputFace {
			faceMembers = append(faceMembers, member)
			continue
		}
		if kind == document.EmbeddingInputImage {
			if err := validateImageEmbeddingGeneration(generation, binding); err != nil {
				return VectorIndexSource{}, err
			}
		}
		if eligible {
			source.Members = append(source.Members, member)
		}
	}
	if err := rows.Err(); err != nil {
		return VectorIndexSource{}, err
	}
	// PostgreSQL cannot issue a face lookup while capture rows remain open.
	if err := rows.Close(); err != nil {
		return VectorIndexSource{}, err
	}
	for _, member := range faceMembers {
		set, err := loadEmbeddingSetTx(ctx, tx, member.EmbeddingSetID)
		if err != nil {
			return VectorIndexSource{}, err
		}
		eligible, err := embeddingSetEligibleTx(ctx, tx, set)
		if err != nil {
			return VectorIndexSource{}, err
		}
		if eligible {
			source.Members = append(source.Members, member)
		}
	}
	if len(source.Members) == 0 {
		return VectorIndexSource{}, ErrNotFound
	}
	for i := range source.Members {
		if source.Members[i].contractVersion != EmbeddingVectorSetContractV1 {
			return VectorIndexSource{}, fmt.Errorf("unsupported vector set contract %q", source.Members[i].contractVersion)
		}
		source.Members[i].contractVersion = ""
	}
	slices.SortFunc(source.Members, func(a, b VectorIndexMember) int { return cmp.Compare(a.EmbeddingSetID, b.EmbeddingSetID) })
	source.ManifestChecksum = vectorIndexSourceChecksum(source.Members)
	return source, nil
}

type vectorSourceMemo struct {
	revision int64
	checksum string
}

// vectorIndexSourceChecksumTx reads the revision and membership in the consumer's snapshot.
func (s *Store) vectorIndexSourceChecksumTx(ctx context.Context, tx *sql.Tx, space string) (string, error) {
	var revision int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT revision FROM vector_membership_epochs WHERE vector_space_id=$1),0)`, space).Scan(&revision); err != nil {
		return "", err
	}
	s.vectorSourceMu.Lock()
	memo, ok := s.vectorSourceMemos[space]
	s.vectorSourceMu.Unlock()
	if ok && memo.revision == revision {
		return memo.checksum, nil
	}
	source, err := s.captureVectorIndexSourceTx(ctx, tx, space)
	if err != nil {
		return "", err
	}
	s.vectorSourceMu.Lock()
	defer s.vectorSourceMu.Unlock()
	if s.vectorSourceMemos == nil {
		s.vectorSourceMemos = make(map[string]vectorSourceMemo)
	}
	if prior, ok := s.vectorSourceMemos[space]; !ok || prior.revision <= revision {
		if !ok && len(s.vectorSourceMemos) >= 64 {
			for key := range s.vectorSourceMemos {
				delete(s.vectorSourceMemos, key)
				break
			}
		}
		s.vectorSourceMemos[space] = vectorSourceMemo{revision: revision, checksum: source.ManifestChecksum}
	}
	return source.ManifestChecksum, nil
}

func vectorIndexSourceChecksum(members []VectorIndexMember) string {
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

func (s *Store) ListVectorIndexSpaces(ctx context.Context) (_ []string, retErr error) {
	rows, err := s.db.QueryContext(ctx, `SELECT vector_space_id FROM embedding_heads UNION SELECT vector_space_id FROM vector_index_heads ORDER BY vector_space_id`)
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
// so a concurrent publication cannot lose a head for live membership.
func (s *Store) RetireEmptyVectorIndexHead(ctx context.Context, vectorSpaceID string, at time.Time) error {
	err := s.withStorageTx(ctx, func(tx *sql.Tx) error {
		_, err := s.captureVectorIndexSourceTx(ctx, tx, vectorSpaceID)
		if err == nil {
			return ErrVectorIndexSourceStale
		}
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM vector_index_heads WHERE vector_space_id=$1`, vectorSpaceID); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE vector_index_build_jobs SET lease_expires_at=$1 WHERE vector_space_id=$2`, at.UTC().Format(timestampLayout), vectorSpaceID)
		return err
	})
	if err == nil {
		s.invalidateVectorCache(vectorSpaceID, "")
	}
	return err
}

func (s *Store) ClaimVectorIndexBuild(ctx context.Context, vectorSpaceID, sourceChecksum,
	owner string, at time.Time, lease time.Duration,
) (VectorIndexBuildClaim, bool, error) {
	if err := validateCatalogSHA256(vectorSpaceID, "vector index vector-space ID"); err != nil {
		return VectorIndexBuildClaim{}, false, err
	}
	if err := validateCatalogSHA256(sourceChecksum, "vector index source manifest"); err != nil {
		return VectorIndexBuildClaim{}, false, err
	}
	if err := validateEmbeddingCatalogText(owner, "vector index build owner"); err != nil {
		return VectorIndexBuildClaim{}, false, err
	}
	if at.IsZero() || lease <= 0 {
		return VectorIndexBuildClaim{}, false, errors.New("vector index build lease is invalid")
	}
	at, expires := at.UTC(), at.UTC().Add(lease)
	claim := VectorIndexBuildClaim{VectorSpaceID: vectorSpaceID,
		SourceManifestChecksum: sourceChecksum, Owner: owner, ExpiresAt: expires}
	claimed := false
	err := s.withStorageTx(ctx, func(tx *sql.Tx) error {
		current, err := s.captureVectorIndexSourceTx(ctx, tx, vectorSpaceID)
		if errors.Is(err, ErrNotFound) || err == nil && current.ManifestChecksum != sourceChecksum {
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
				VALUES($1,$2,$3,$4,$5)`, vectorSpaceID, sourceChecksum, storedString(s.postgresSchema != "", owner), claim.FencingToken,
				expires.Format(timestampLayout))
		case err != nil:
			return err
		default:
			priorExpiry, parseErr := time.Parse(timestampLayout, rawExpiry)
			if parseErr != nil {
				return errors.New("vector index build lease timestamp is corrupt")
			}
			if priorExpiry.After(at) && priorSource == sourceChecksum {
				return ErrVectorIndexBuildInProgress
			}
			claim.FencingToken = token + 1
			_, err = tx.ExecContext(ctx, `UPDATE vector_index_build_jobs SET
				source_manifest_checksum=$1,owner=$2,fencing_token=$3,lease_expires_at=$4
				WHERE vector_space_id=$5 AND fencing_token=$6`, sourceChecksum, storedString(s.postgresSchema != "", owner),
				claim.FencingToken, expires.Format(timestampLayout), vectorSpaceID, token)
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
func (s *Store) AbandonVectorIndexBuild(ctx context.Context, claim VectorIndexBuildClaim, at time.Time) error {
	return s.withStorageTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE vector_index_build_jobs SET lease_expires_at=$1
            WHERE vector_space_id=$2 AND source_manifest_checksum=$3 AND owner=$4 AND fencing_token=$5`,
			at.UTC().Format(timestampLayout), claim.VectorSpaceID, claim.SourceManifestChecksum, storedString(s.postgresSchema != "", claim.Owner), claim.FencingToken)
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
	expires, err := time.Parse(timestampLayout, rawExpiry)
	if err != nil || !expires.After(at.UTC()) || source != claim.SourceManifestChecksum ||
		owner != claim.Owner || token != claim.FencingToken {
		return ErrVectorIndexBuildFenced
	}
	return nil
}

func validateVectorIndexGenerationRecord(record VectorIndexGenerationRecord) error {
	for value, subject := range map[string]string{record.ID: "vector index generation ID",
		record.VectorSpaceID:          "vector index generation vector-space ID",
		record.SourceManifestChecksum: "vector index source manifest",
		record.IndexManifestChecksum:  "vector index embedded manifest"} {
		if err := validateCatalogSHA256(value, subject); err != nil {
			return err
		}
	}
	if len(record.Bytes) < 1 || len(record.Bytes) > 512<<20 || record.RowCount < 1 || record.RowCount > 1_000_000 {
		return errors.New("vector index generation shape exceeds bounds")
	}
	return validateMetadataTime("vector index built_at", record.BuiltAt)
}

func (s *Store) StageVectorIndexGeneration(ctx context.Context, claim VectorIndexBuildClaim,
	record VectorIndexGenerationRecord, at time.Time,
) error {
	if err := validateVectorIndexGenerationRecord(record); err != nil {
		return err
	}
	if record.VectorSpaceID != claim.VectorSpaceID || record.SourceManifestChecksum != claim.SourceManifestChecksum {
		return ErrVectorIndexBuildFenced
	}
	return s.withStorageTx(ctx, func(tx *sql.Tx) error {
		if err := requireVectorIndexBuildClaimTx(ctx, tx, claim, at); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `INSERT INTO vector_index_generations(
			generation_id,vector_space_id,source_manifest_checksum,index_manifest_checksum,
			generation_bytes,byte_size,row_count,built_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8) ON CONFLICT(generation_id) DO NOTHING`, record.ID,
			record.VectorSpaceID, record.SourceManifestChecksum, record.IndexManifestChecksum,
			record.Bytes, len(record.Bytes), record.RowCount, record.BuiltAt)
		if err != nil {
			return err
		}
		inserted, _ := result.RowsAffected()
		if inserted != 0 {
			return nil
		}
		stored, err := loadVectorIndexGenerationTx(ctx, tx, record.ID)
		if err != nil {
			return err
		}
		if stored.ID != record.ID || stored.VectorSpaceID != record.VectorSpaceID ||
			stored.SourceManifestChecksum != record.SourceManifestChecksum ||
			stored.IndexManifestChecksum != record.IndexManifestChecksum || stored.RowCount != record.RowCount ||
			!bytes.Equal(stored.Bytes, record.Bytes) {
			return errors.New("vector index generation identity names different bytes")
		}
		return nil
	})
}

func (s *Store) PublishVectorIndexGeneration(ctx context.Context, claim VectorIndexBuildClaim,
	generationID string, at time.Time,
) error {
	err := s.withStorageTx(ctx, func(tx *sql.Tx) error {
		if err := requireVectorIndexBuildClaimTx(ctx, tx, claim, at); err != nil {
			return err
		}
		// Candidate bytes were validated before publication. Only read their
		// immutable source metadata while holding mutation admission.
		var space, source string
		err := tx.QueryRowContext(ctx, `SELECT vector_space_id,source_manifest_checksum
			FROM vector_index_generations WHERE generation_id=$1`, generationID).Scan(&space, &source)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if space != claim.VectorSpaceID || source != claim.SourceManifestChecksum {
			return ErrVectorIndexBuildFenced
		}
		current, err := s.captureVectorIndexSourceTx(ctx, tx, claim.VectorSpaceID)
		if errors.Is(err, ErrNotFound) || err == nil && current.ManifestChecksum != claim.SourceManifestChecksum {
			return ErrVectorIndexSourceStale
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO vector_index_heads(
			vector_space_id,generation_id,source_manifest_checksum) VALUES($1,$2,$3)
			ON CONFLICT(vector_space_id) DO UPDATE SET generation_id=excluded.generation_id,
			source_manifest_checksum=excluded.source_manifest_checksum`, claim.VectorSpaceID,
			generationID, claim.SourceManifestChecksum); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE vector_index_build_jobs SET lease_expires_at=$1
			WHERE vector_space_id=$2 AND fencing_token=$3`, at.UTC().Format(timestampLayout), claim.VectorSpaceID, claim.FencingToken)
		return err
	})
	if err == nil {
		s.invalidateVectorCache(claim.VectorSpaceID, generationID)
	}
	return err
}

var errUnusableVectorIndexGeneration = errors.New("unusable vector index generation")

func loadVectorIndexGenerationTx(ctx context.Context, query metadataQuerier, generationID string) (VectorIndexGenerationRecord, error) {
	var record VectorIndexGenerationRecord
	var size int
	err := query.QueryRowContext(ctx, `SELECT generation_id,vector_space_id,source_manifest_checksum,
		index_manifest_checksum,generation_bytes,byte_size,row_count,built_at
		FROM vector_index_generations WHERE generation_id=$1`, generationID).Scan(&record.ID,
		&record.VectorSpaceID, &record.SourceManifestChecksum, &record.IndexManifestChecksum,
		&record.Bytes, &size, &record.RowCount, &record.BuiltAt)
	if errors.Is(err, sql.ErrNoRows) {
		return record, ErrNotFound
	}
	if err != nil {
		return record, err
	}
	if size != len(record.Bytes) {
		return VectorIndexGenerationRecord{}, fmt.Errorf("%w: vector index generation byte size is corrupt", errUnusableVectorIndexGeneration)
	}
	if err := validateVectorIndexGenerationRecord(record); err != nil {
		return record, fmt.Errorf("%w: %w", errUnusableVectorIndexGeneration, err)
	}
	return record, nil
}

// VectorIndexHead is the publication metadata needed by an idle worker scan.
// Generation bytes are immutable and validated before this head is published.
type VectorIndexHead struct {
	GenerationID           string
	SourceManifestChecksum string
}

func (s *Store) ActiveVectorIndexHead(ctx context.Context, vectorSpaceID string) (VectorIndexHead, error) {
	var head VectorIndexHead
	err := s.db.QueryRowContext(ctx, `SELECT generation_id,source_manifest_checksum
		FROM vector_index_heads WHERE vector_space_id=$1`, vectorSpaceID).Scan(&head.GenerationID, &head.SourceManifestChecksum)
	if errors.Is(err, sql.ErrNoRows) {
		return head, ErrNotFound
	}
	return head, err
}

func (s *Store) ActiveVectorIndexGeneration(ctx context.Context, vectorSpaceID string) (VectorIndexGenerationRecord, error) {
	var record VectorIndexGenerationRecord
	err := s.withReadTx(ctx, func(tx *sql.Tx) error {
		var generationID, source string
		err := tx.QueryRowContext(ctx, `SELECT generation_id,source_manifest_checksum
			FROM vector_index_heads WHERE vector_space_id=$1`, vectorSpaceID).Scan(&generationID, &source)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		record, err = loadVectorIndexGenerationTx(ctx, tx, generationID)
		if err == nil && (record.VectorSpaceID != vectorSpaceID || record.SourceManifestChecksum != source) {
			return errors.New("vector index head does not match generation")
		}
		return err
	})
	return record, err
}

func (s *Store) LoadVectorIndexGeneration(ctx context.Context, generationID string) (VectorIndexGenerationRecord, error) {
	return loadVectorIndexGenerationTx(ctx, s.db, generationID)
}

func (s *Store) ReadVectorIndexVectorSet(ctx context.Context, reader RenditionBlobReader, member VectorIndexMember) ([]byte, error) {
	if err := validateCatalogSHA256(member.VectorSetID, "vector index vector-set ID"); err != nil {
		return nil, err
	}
	if err := validateCatalogSHA256(member.PayloadBlobHash, "vector index payload blob hash"); err != nil {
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

// AcquireVectorIndexGeneration leases and pins the generation it names. The manifest
// check uses a read snapshot before the lease. Callers that need the source current
// at use time re-check it, as semanticSearchAuthorityFence does.
func (s *Store) AcquireVectorIndexGeneration(ctx context.Context, vectorSpaceID, owner string,
	at time.Time, duration time.Duration,
) (VectorIndexReaderLease, error) {
	return s.acquireVectorIndexGeneration(ctx, vectorSpaceID, owner, at, duration, loadVectorIndexGenerationTx)
}

func (s *Store) acquireVectorIndexGeneration(ctx context.Context, vectorSpaceID, owner string,
	at time.Time, duration time.Duration, load func(context.Context, metadataQuerier, string) (VectorIndexGenerationRecord, error),
) (VectorIndexReaderLease, error) {
	if err := validateEmbeddingCatalogText(owner, "vector index reader owner"); err != nil {
		return VectorIndexReaderLease{}, err
	}
	if at.IsZero() || duration <= 0 {
		return VectorIndexReaderLease{}, errors.New("vector index reader lease is invalid")
	}
	leaseID, err := newUUIDv4()
	if err != nil {
		return VectorIndexReaderLease{}, err
	}
	lease := VectorIndexReaderLease{ID: leaseID, FencingToken: 1, ExpiresAt: at.UTC().Add(duration)}
	ctx = s.snapshotVectorCache(ctx)
	err = s.withReadTx(ctx, func(tx *sql.Tx) error {
		var generationID string
		if err := tx.QueryRowContext(ctx, `SELECT generation_id FROM vector_index_heads
			WHERE vector_space_id=$1`, vectorSpaceID).Scan(&generationID); errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		var err error
		lease.Generation, err = load(ctx, tx, generationID)
		if err != nil {
			return err
		}
		current, err := s.vectorIndexSourceChecksumTx(ctx, tx, vectorSpaceID)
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
	err = s.withBookkeepingTx(ctx, func(tx *sql.Tx) error {
		return insertVectorIndexReaderLeaseTx(ctx, tx, lease, owner, s.postgresSchema != "")
	})
	return lease, err
}

func insertVectorIndexReaderLeaseTx(ctx context.Context, tx *sql.Tx, lease VectorIndexReaderLease, owner string, postgres bool) error {
	result, err := tx.ExecContext(ctx, `INSERT INTO vector_index_reader_leases(
		lease_id,generation_id,owner,fencing_token,lease_expires_at)
		SELECT $1,generation_id,$2,$3,$4 FROM vector_index_heads WHERE vector_space_id=$5 AND generation_id=$6`,
		lease.ID, storedString(postgres, owner), lease.FencingToken, lease.ExpiresAt.Format(timestampLayout), lease.Generation.VectorSpaceID, lease.Generation.ID)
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

func (s *Store) ReleaseVectorIndexGeneration(ctx context.Context, leaseID string, fencingToken int64, at time.Time) error {
	return s.withBookkeepingTx(ctx, func(tx *sql.Tx) error {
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
		expires, parseErr := time.Parse(timestampLayout, rawExpiry)
		if parseErr != nil || token != fencingToken || !expires.After(at.UTC()) {
			_, _ = tx.ExecContext(ctx, `DELETE FROM vector_index_reader_leases WHERE lease_id=$1`, leaseID)
			return ErrVectorIndexLeaseFenced
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM vector_index_reader_leases
			WHERE lease_id=$1 AND fencing_token=$2`, leaseID, fencingToken)
		return err
	})
}

func (s *Store) ReclaimVectorIndexGenerations(ctx context.Context, at time.Time) (int, error) {
	removed := 0
	err := s.withBookkeepingTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM vector_index_reader_leases
			WHERE lease_expires_at<=$1`, at.UTC().Format(timestampLayout)); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `DELETE FROM vector_index_generations
			WHERE NOT EXISTS(SELECT 1 FROM vector_index_heads h WHERE h.generation_id=vector_index_generations.generation_id)
			  AND NOT EXISTS(SELECT 1 FROM vector_index_reader_leases l WHERE l.generation_id=vector_index_generations.generation_id)
			  AND NOT EXISTS(SELECT 1 FROM vector_index_build_jobs j
			      WHERE j.vector_space_id=vector_index_generations.vector_space_id
			        AND j.source_manifest_checksum=vector_index_generations.source_manifest_checksum
			        AND j.lease_expires_at>$1)`, at.UTC().Format(timestampLayout))
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		removed = int(count)
		return err
	})
	return removed, err
}

func (s *Store) ReplaceVectorIndexUnavailableCoverage(ctx context.Context, coverage []VectorIndexUnavailableCoverage, skipped ...string) error {
	return s.withBookkeepingTx(ctx, func(tx *sql.Tx) (retErr error) {
		rows, err := tx.QueryContext(ctx, `SELECT DISTINCT vector_space_id FROM vector_index_unavailable_coverage`)
		if err != nil {
			return err
		}
		defer func() { retErr = errors.Join(retErr, rows.Close()) }()
		var toClear []string
		for rows.Next() {
			var space string
			if err := rows.Scan(&space); err != nil {
				return err
			}
			if !slices.Contains(skipped, space) {
				toClear = append(toClear, space)
			}
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		for _, space := range toClear {
			if _, err := tx.ExecContext(ctx, `DELETE FROM vector_index_unavailable_coverage WHERE vector_space_id=$1`, space); err != nil {
				return err
			}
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

// VectorIndexPublicationPending reports work the recurring publisher can finish.
// Missing payloads already reported for this exact source require external
// re-embedding, so they do not keep background work active indefinitely.
func (s *Store) VectorIndexPublicationPending(ctx context.Context, space string) (bool, error) {
	source, err := s.CaptureVectorIndexSource(ctx, space)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := source.Preflight(vectorindex.Options{}); errors.Is(err, vectorindex.ErrGenerationTooLarge) || errors.Is(err, vectorindex.ErrGenerationTooManyRows) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	var pending bool
	err = s.db.QueryRowContext(ctx, `SELECT NOT EXISTS (
 SELECT 1 FROM vector_index_heads WHERE vector_space_id=$1 AND source_manifest_checksum=$2
 ) AND NOT EXISTS (
 SELECT 1 FROM vector_index_unavailable_coverage
 WHERE vector_space_id=$3 AND source_manifest_checksum=$4 AND external_reembedding_required=1
 )`, space, source.ManifestChecksum, space, source.ManifestChecksum).Scan(&pending)
	return pending, err
}

func (source VectorIndexSource) Preflight(options vectorindex.Options) error {
	seen := make(map[string]struct{}, len(source.Members))
	sets := make([]vectorindex.SourceSetSize, 0, len(source.Members))
	for _, member := range source.Members {
		if _, ok := seen[member.VectorSetID]; ok {
			continue
		}
		seen[member.VectorSetID] = struct{}{}
		sets = append(sets, vectorindex.SourceSetSize{Rows: member.RowCount, Dimensions: member.Dimensions, PayloadSize: member.PayloadSize})
	}
	_, err := vectorindex.PreflightSource(source.VectorSpaceID, source.Metric, source.Normalization, source.Dimensions, sets, options)
	return err
}
