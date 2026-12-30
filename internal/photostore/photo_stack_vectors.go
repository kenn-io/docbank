package photostore

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"time"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/vectorindex"
)

const photoStackVectorReaderLease = 5 * time.Minute

// PhotoStackVectorReader holds the published generations selected for one
// request, together with any PostgreSQL reader leases keeping their chunk
// tables alive until Close runs.
type PhotoStackVectorReader struct {
	store     *Photos
	Indexes   []*processingstore.VectorIndexView
	Heads     map[string]string
	leases    []string
	OnHydrate func(int)
}

func (s *Photos) hydratePhotoStackVectors(ctx context.Context, q corestore.MetadataQuerier, frames map[string]PhotoStackFrame) (err error) {
	if len(frames) == 0 {
		return nil
	}
	reader, err := s.NewPhotoStackVectorReader(ctx, q)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, reader.Close(ctx)) }()
	return reader.Hydrate(ctx, q, frames)
}

func VectorHeads(ctx context.Context, q corestore.MetadataQuerier, kind string) (heads map[string]string, err error) {
	metric := ""
	if kind == "image" {
		metric = " AND s.metric IN ('cosine','dot_product')"
	}
	rows, err := q.QueryContext(ctx, `SELECT h.vector_space_id,h.generation_id FROM vector_index_heads h JOIN embedding_vector_spaces s ON s.vector_space_id=h.vector_space_id WHERE ($1='' OR EXISTS(SELECT 1 FROM embedding_heads e WHERE e.vector_space_id=h.vector_space_id AND e.input_kind=$1))`+metric, kind)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	heads = make(map[string]string)
	for rows.Next() {
		var space, id string
		if err := rows.Scan(&space, &id); err != nil {
			return nil, err
		}
		heads[space] = id
	}
	return heads, rows.Err()
}

func (s *Photos) NewPhotoStackVectorReader(ctx context.Context, q corestore.MetadataQuerier) (*PhotoStackVectorReader, error) {
	heads, err := VectorHeads(ctx, q, "image")
	if err != nil {
		return nil, err
	}
	return s.OpenVectorReader(ctx, q, heads)
}

// OpenVectorReader opens a view of each head. Vector rows are immutable per
// identity, so a head updated while the reader runs still returns correct
// rows; rows it no longer holds are simply absent. On PostgreSQL, each open
// generation acquires a reader lease so concurrent retirement and reclamation
// cannot drop its per-generation chunk table before Close runs. A vault whose
// backend is unavailable reads no index vectors.
func (s *Photos) OpenVectorReader(ctx context.Context, q corestore.MetadataQuerier, heads map[string]string) (_ *PhotoStackVectorReader, retErr error) {
	reader := &PhotoStackVectorReader{store: s, Heads: heads}
	defer func() {
		if retErr != nil {
			retErr = errors.Join(retErr, reader.Close(ctx))
		}
	}()
	for _, space := range slices.Sorted(maps.Keys(heads)) {
		generationID := heads[space]
		view, err := s.VectorIndexViewIn(ctx, q, space, generationID, 0, 0)
		if errors.Is(err, processingstore.ErrVectorIndexBackendUnavailable) {
			if closeErr := reader.Close(ctx); closeErr != nil {
				return nil, closeErr
			}
			reader.Indexes = nil
			return reader, nil
		}
		if err != nil {
			return nil, err
		}
		if s.PostgresSchema != "" && s.WriteDB != nil {
			if s.IsStorageWriterTx(q) {
				// q already holds the store's PostgreSQL advisory writer lock,
				// which excludes ReclaimVectorIndexGenerations from starting a
				// new reclaim. Verify only that reclamation did not already
				// begin before q acquired the lock, and never open a nested
				// bookkeeping transaction.
				var live bool
				if err := q.QueryRowContext(ctx, `SELECT EXISTS(
					SELECT 1 FROM vector_index_generations
					WHERE generation_id=$1 AND reclaiming=0)`, generationID).Scan(&live); err != nil {
					return nil, err
				}
				if !live {
					continue
				}
			} else {
				leaseID, leased, err := s.acquirePhotoVectorReaderLease(ctx, generationID)
				if err != nil {
					return nil, err
				}
				if !leased {
					continue
				}
				reader.leases = append(reader.leases, leaseID)
			}
		}
		reader.Indexes = append(reader.Indexes, view)
	}
	return reader, nil
}

func (s *Photos) acquirePhotoVectorReaderLease(ctx context.Context, generationID string) (string, bool, error) {
	leaseID, err := corestore.NewUUIDv4()
	if err != nil {
		return "", false, err
	}
	expires := time.Now().UTC().Add(photoStackVectorReaderLease).Format(corestore.TimestampLayout)
	leased := false
	err = s.WithBookkeepingTx(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `INSERT INTO vector_index_reader_leases(
			lease_id,generation_id,owner,fencing_token,lease_expires_at)
			SELECT $1,g.generation_id,$2,1,$3 FROM vector_index_generations g
			WHERE g.generation_id=$4 AND g.reclaiming=0`,
			leaseID, corestore.StoredString(true, "photo-vector-reader"), expires, generationID)
		if err != nil {
			return err
		}
		rows, err := result.RowsAffected()
		if err != nil {
			return err
		}
		leased = rows == 1
		return nil
	})
	return leaseID, leased, err
}

// Close releases any reader leases acquired for this reader. It is safe to
// call multiple times or on a nil reader.
func (reader *PhotoStackVectorReader) Close(ctx context.Context) error {
	if reader == nil || reader.store == nil || len(reader.leases) == 0 {
		return nil
	}
	leases := reader.leases
	reader.leases = nil
	cleanupCtx := ctx
	if ctx.Err() != nil {
		var cancel context.CancelFunc
		cleanupCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
	}
	return reader.store.WithBookkeepingTx(cleanupCtx, func(tx *sql.Tx) error {
		return processingstore.ExecInChunks(cleanupCtx, tx, `DELETE FROM vector_index_reader_leases WHERE lease_id IN (`, leases)
	})
}

func (reader *PhotoStackVectorReader) Hydrate(ctx context.Context, q corestore.MetadataQuerier, frames map[string]PhotoStackFrame) error {
	if len(frames) == 0 {
		return nil
	}
	if reader.OnHydrate != nil {
		reader.OnHydrate(len(frames))
	}
	for _, index := range reader.Indexes {
		if err := hydratePhotoStackVectorSpace(ctx, q, index, frames); err != nil {
			return err
		}
	}
	return nil
}

func hydratePhotoStackVectorSpace(ctx context.Context, q corestore.MetadataQuerier, index *processingstore.VectorIndexView, frames map[string]PhotoStackFrame) error {
	ids := make([]string, 0, len(frames))
	for id := range frames {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	identities := map[vectorindex.RowIdentity]string{}
	err := processingstore.QueryInChunks(ctx, q, `SELECT a.asset_id,evr.vector_set_id,evr.input_id,evr.checksum,eig.source_version_id,eig.generation_id,eig.chunk_policy_fingerprint,eig.profile_fingerprint,eig.evidence_fingerprint,es.binding_id FROM photo_assets a JOIN photo_files f ON f.file_id=a.display_file_id JOIN nodes n ON n.id=f.node_id JOIN embedding_heads eh ON eh.content_version_id=n.current_version_id JOIN embedding_sets es ON es.embedding_set_id=eh.embedding_set_id JOIN embedding_input_generations eig ON eig.generation_id=es.input_generation_id JOIN embedding_vector_rows evr ON evr.vector_set_id=es.vector_set_id WHERE eh.input_kind='image' AND eh.vector_space_id=$1 AND `+processingstore.PhotoDescriptionEligibility+` AND EXISTS(SELECT 1 FROM visual_preview_generations image_preview WHERE image_preview.content_version_id=n.current_version_id AND image_preview.checksum=eig.evidence_fingerprint AND image_preview.state='ready') AND a.asset_id IN (`, ids, func(rows *sql.Rows) error {
		var id string
		var identity vectorindex.RowIdentity
		var record processingstore.EmbeddingInputGenerationRecord
		var bindingID string
		if err := rows.Scan(&id, &identity.SetID, &identity.InputKey, &identity.InputChecksum, &record.SourceVersionID, &record.ID, &record.ChunkPolicyFingerprint, &record.ProcessingProfileFingerprint, &record.EvidenceFingerprint, &bindingID); err != nil {
			return err
		}
		if processingstore.ValidateImageEmbeddingGeneration(record, bindingID) == nil {
			identities[identity] = id
		}
		return nil
	}, index.VectorSpaceID())
	if err != nil {
		return err
	}
	selected := make([]vectorindex.RowIdentity, 0, len(identities))
	for identity := range identities {
		selected = append(selected, identity)
	}
	// Multiple bindings may publish different vectors for one asset in this
	// space. Pick the lowest indexed row identity before hydrating its frame.
	slices.SortFunc(selected, vectorindex.CompareIdentity)
	vectors, err := index.RowVectorsTx(ctx, q, selected)
	if err != nil {
		return err
	}
	chosen := make(map[string][]float32)
	for _, identity := range selected {
		id := identities[identity]
		if vector, ok := vectors[identity]; ok && chosen[id] == nil {
			chosen[id] = vector
		}
	}
	for id, vector := range chosen {
		frame := frames[id]
		if frame.ImageVectors == nil {
			frame.ImageVectors = make(map[string][]float32)
		}
		frame.ImageVectors[index.VectorSpaceID()] = vector
		frames[id] = frame
	}
	return nil
}
