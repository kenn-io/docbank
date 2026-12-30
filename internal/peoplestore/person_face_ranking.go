package peoplestore

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"slices"
	"strconv"
	"strings"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/vectorindex"
)

func (s *People) peopleForFaceTx(ctx context.Context, tx *sql.Tx, options PeopleSearchOptions, candidates string, args []any, afterName, afterID string, limit int, visibleOnly, hideLocked bool, prefix string) ([]PersonSearchResult, error) {
	if corestore.ValidateUUIDv4(options.FaceID) != nil || options.FaceReader == nil {
		return nil, processingstore.ErrInvalidPhotoFace
	}
	var version string
	if err := tx.QueryRowContext(ctx, `SELECT content_version_id FROM photo_faces WHERE face_id=$1`, options.FaceID).Scan(&version); errors.Is(err, sql.ErrNoRows) {
		return nil, corestore.ErrNotFound
	} else if err != nil {
		return nil, err
	}
	if err := s.FacePhotoQuery(ctx, tx, version); err != nil {
		return nil, err
	}
	snapshot, err := s.FaceRankingInputsTx(ctx, tx, options.FaceID, candidates, args)
	if err != nil {
		return nil, err
	}
	_, hiddenErr := s.HiddenSession(ctx, tx)
	if hiddenErr != nil && !errors.Is(hiddenErr, photostore.ErrHiddenLocked) {
		return nil, hiddenErr
	}
	var indexes []*processingstore.VectorIndexView
	var vectorReader *photostore.PhotoStackVectorReader
	if prefix == "" {
		heads, err := photostore.VectorHeads(ctx, tx, "face")
		if err != nil {
			return nil, err
		}
		vectorReader, err = s.OpenVectorReader(ctx, tx, heads)
		if err != nil {
			return nil, err
		}
		indexes = vectorReader.Indexes
	}
	vectors, err := s.FaceMatchingVectorsTx(ctx, tx, options.FaceReader, snapshot, hiddenErr == nil, indexes)
	closeErr := vectorReader.Close(ctx)
	if err != nil && !errors.Is(err, processingstore.ErrVectorSetUnavailable) {
		return nil, errors.Join(err, closeErr)
	}
	if closeErr != nil {
		return nil, closeErr
	}
	var source []float32
	var space, generationID string
	for _, v := range vectors {
		if v.Face.FaceID == options.FaceID {
			source = v.Values
			space = v.Space
		}
	}
	for _, item := range snapshot.Sets {
		for _, input := range item.Set.InputGeneration.Inputs {
			if input.ID == options.FaceID && item.Set.VectorSpace.ID == space {
				generationID = item.Set.InputGeneration.ID
			}
		}
	}
	if len(source) == 0 {
		if strings.Contains(options.AfterRecent, "#") {
			return nil, corestore.ErrStaleRevision
		}
		if options.RecentFirst {
			return s.peopleRecentTx(ctx, tx, candidates, args, afterName, afterID, options.AfterRecent, limit, visibleOnly, hideLocked, options.PhotoSummary, prefix)
		}
		return s.peopleByDisplayNameTx(ctx, tx, candidates, args, afterName, afterID, limit, visibleOnly, hideLocked)
	}
	var people []PersonSearchResult
	if options.RecentFirst {
		people, err = s.peopleRecentTx(ctx, tx, candidates, args, "", "", "", math.MaxInt32, visibleOnly, hideLocked, options.PhotoSummary, prefix)
	} else {
		people, err = s.peopleByDisplayNameTx(ctx, tx, candidates, args, "", "", math.MaxInt32, visibleOnly, hideLocked)
	}
	if err != nil {
		return nil, err
	}
	distances := map[string]float64{}
	for _, centroid := range photostore.FacePersonCentroids(vectors, hiddenErr == nil) {
		if centroid.Space == space {
			distances[centroid.Person] = vectorindex.Euclidean(source, centroid.Values)
		}
	}
	distance := func(id string) float64 {
		d, ok := distances[id]
		if !ok {
			return math.Inf(1)
		}
		return d
	}
	best := map[string]float64{}
	base := map[string]int{}
	for i, p := range people {
		if _, ok := base[p.DisplayNameFolded]; !ok {
			base[p.DisplayNameFolded] = i
		}
		d := distance(p.PersonID)
		if old, ok := best[p.DisplayNameFolded]; !ok || d < old {
			best[p.DisplayNameFolded] = d
		}
	}
	slices.SortStableFunc(people, func(a, b PersonSearchResult) int {
		if a.DisplayNameFolded != b.DisplayNameFolded {
			da, db := best[a.DisplayNameFolded], best[b.DisplayNameFolded]
			if da < db {
				return -1
			}
			if da > db {
				return 1
			}
			return base[a.DisplayNameFolded] - base[b.DisplayNameFolded]
		}
		da, db := distance(a.PersonID), distance(b.PersonID)
		if da < db {
			return -1
		}
		if da > db {
			return 1
		}
		return 0
	})
	// Bind the model, source, and full order so changed centroids cannot silently
	// move people across the continuation boundary.
	identity := []string{space, generationID, options.FaceID}
	for _, person := range people {
		identity = append(identity, person.PersonID)
	}
	binding, err := photostore.RequestDigest(identity)
	if err != nil {
		return nil, err
	}
	start := 0
	if afterID != "" {
		cursorBinding, position, ok := strings.Cut(options.AfterRecent, "#")
		if !ok || cursorBinding != binding {
			return nil, corestore.ErrStaleRevision
		}
		index, err := strconv.Atoi(position)
		if err != nil || index < 0 || index >= len(people) || people[index].PersonID != afterID || people[index].DisplayNameFolded != afterName {
			return nil, corestore.ErrStaleRevision
		}
		start = index + 1
	}
	end := min(start+limit, len(people))
	for i := start; i < end; i++ {
		people[i].RecentRank = binding + "#" + strconv.Itoa(i)
	}
	return people[start:end], nil
}
