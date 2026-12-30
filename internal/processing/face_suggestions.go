package processing

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/vectorindex"
)

type faceVector = photostore.FaceVector

const faceSuggestionComparisonBatch = 64_000

type faceSuggestionGroup struct {
	person, name, space string
	faces               []photostore.FaceSuggestionFace
	leader              []float32
}

type faceSuggestionPass struct {
	snapshot                       photostore.FaceMatchingSnapshot
	incomplete                     bool
	vectors                        []faceVector
	centroids                      []photostore.FaceCentroid
	visibleCentroids               []photostore.FaceCentroid
	groups                         []faceSuggestionGroup
	known                          map[string]int
	face, centroid, group, closest int
	distance                       float64
}

func newFaceSuggestionPass(vectors []faceVector) *faceSuggestionPass {
	slices.SortFunc(vectors, func(a, b faceVector) int { return strings.Compare(a.Face.FaceID, b.Face.FaceID) })
	// Accumulate both centroids in FaceID order before ranking possible leaders.
	pass := &faceSuggestionPass{vectors: vectors, centroids: photostore.FacePersonCentroids(vectors, true), visibleCentroids: photostore.FacePersonCentroids(vectors, false), known: map[string]int{}, closest: -1, distance: photostore.FaceMatchDistance}
	slices.SortFunc(vectors, func(a, b faceVector) int {
		return cmp.Or(cmp.Compare(b.Face.Box.Area(), a.Face.Box.Area()), strings.Compare(a.Face.FaceID, b.Face.FaceID))
	})
	return pass
}

// advance preserves the exact leader order while releasing the maintenance gate
// after at most budget comparisons. No partial candidates are published.
func (p *faceSuggestionPass) advance(ctx context.Context, budget int) (bool, error) {
nextFace:
	for p.face < len(p.vectors) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		v := p.vectors[p.face]
		if v.Face.AssertionID != "" || v.Face.Dismissed {
			p.face++
			continue
		}
		centroids := p.centroids
		if !v.Face.Hidden {
			centroids = p.visibleCentroids
		}
		for p.centroid < len(centroids) {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			if budget == 0 {
				return false, nil
			}
			budget--
			i := p.centroid
			p.centroid++
			c := centroids[i]
			if c.Space != v.Space || slices.Contains(v.Face.RejectedPersonIDs, c.Person) {
				continue
			}
			d := vectorindex.Euclidean(v.Values, c.Values)
			if d < p.distance || p.closest < 0 && d == p.distance {
				p.closest, p.distance = i, d
			}
		}
		if p.closest >= 0 {
			c := centroids[p.closest]
			key := c.Space + "\x00" + c.Person
			if v.Face.Hidden {
				key += "\x00hidden"
			}
			i, ok := p.known[key]
			if !ok {
				i = len(p.groups)
				p.known[key] = i
				p.groups = append(p.groups, faceSuggestionGroup{person: c.Person, name: c.Name, space: c.Space})
			}
			p.groups[i].faces = append(p.groups[i].faces, v.Face)
		} else {
			for p.group < len(p.groups) {
				if err := ctx.Err(); err != nil {
					return false, err
				}
				if budget == 0 {
					return false, nil
				}
				budget--
				i := p.group
				p.group++
				g := p.groups[i]
				if g.person == "" && g.space == v.Space && g.faces[0].Hidden == v.Face.Hidden && vectorindex.Euclidean(v.Values, g.leader) <= photostore.FaceMatchDistance {
					p.groups[i].faces = append(p.groups[i].faces, v.Face)
					p.face++
					p.centroid, p.group, p.closest, p.distance = 0, 0, -1, photostore.FaceMatchDistance
					continue nextFace
				}
			}
			p.groups = append(p.groups, faceSuggestionGroup{space: v.Space, leader: v.Values, faces: []photostore.FaceSuggestionFace{v.Face}})
		}
		p.face++
		p.centroid, p.group, p.closest, p.distance = 0, 0, -1, photostore.FaceMatchDistance
	}
	return true, nil
}

func hasThreePhotos(faces []photostore.FaceSuggestionFace) bool {
	assets := make(map[string]bool)
	for _, f := range faces {
		if f.MatchingAssetID != "" {
			assets[f.MatchingAssetID] = true
			if len(assets) == 3 {
				return true
			}
		}
	}
	return false
}

func (p *faceSuggestionPass) candidates() ([]photostore.PersonMatchCandidate, error) {
	var candidates []photostore.PersonMatchCandidate
	for _, g := range p.groups {
		faces := g.faces
		slices.SortFunc(faces, func(a, b photostore.FaceSuggestionFace) int {
			return strings.Compare(a.FaceID, b.FaceID)
		})
		// 48 UUID occurrences fit the existing 16 KiB evidence limit.
		const size = 48
		n := (len(faces) + size - 1) / size
		for i := range n {
			start, end := i*size, min((i+1)*size, len(faces))
			if g.person == "" {
				start, end = i*len(faces)/n, (i+1)*len(faces)/n
			}
			chunk := faces[start:end]
			if g.person == "" && !hasThreePhotos(chunk) {
				continue
			}
			c, err := photostore.NewFaceCandidate(chunk, g.person, g.name)
			if err != nil {
				return nil, err
			}
			candidates = append(candidates, c)
		}
	}
	return candidates, nil
}

// rebuildFaceSuggestions publishes groups from every available vector. Its
// signature omits payload availability and queue capacity, so a pass that left
// either short is not cached.
func (service *Service) rebuildFaceSuggestions(ctx context.Context, budget int) error {
	pass := service.faceSuggestionsPending
	if pass == nil {
		if _, full, err := service.catalog.OpenPersonCandidateCount(ctx); err != nil || full {
			return err
		}
		snapshot, err := service.catalog.FaceMatchingInputs(ctx)
		if err != nil {
			return err
		}
		if snapshot.Signature == service.faceSuggestionsSignature {
			return nil
		}
		vectors, unavailable := service.catalog.FaceMatchingVectors(ctx, service.blobs, snapshot, true, nil)
		if unavailable != nil && !errors.Is(unavailable, processingstore.ErrVectorSetUnavailable) {
			return unavailable
		}
		pass = newFaceSuggestionPass(vectors)
		pass.snapshot, pass.incomplete = snapshot, unavailable != nil
		service.faceSuggestionsPending = pass
	}
	done, err := pass.advance(ctx, budget)
	if err != nil || !done {
		return err
	}
	service.faceSuggestionsPending = nil
	candidates, err := pass.candidates()
	if err != nil {
		return err
	}
	if err := service.catalog.ReplaceFaceSuggestions(ctx, pass.snapshot, candidates); err != nil {
		if errors.Is(err, corestore.ErrStaleRevision) {
			return nil
		}
		return err
	}
	if pass.incomplete {
		return processingstore.ErrVectorSetUnavailable
	}
	if _, full, err := service.catalog.OpenPersonCandidateCount(ctx); err != nil || full {
		return err
	}
	service.faceSuggestionsSignature = pass.snapshot.Signature
	return nil
}
func (service *Service) FaceSuggestionBackfill(ctx context.Context, logger *slog.Logger) error {
	settled, revision := ^uint64(0), uint64(0)
	lane := Backfill[string]{Name: "face-suggestions", Page: 1, IdleDelay: time.Second, WriteRevision: service.catalog.WriteRevision, Logger: logger, Mutate: service.gate.MutateContext,
		List: func(_ context.Context, after string, _ int) ([]string, error) {
			pending := service.faceSuggestionsPending != nil
			if after != "" && !pending || settled == service.catalog.WriteRevision() {
				return nil, nil
			}
			return []string{"faces"}, nil
		}, Key: func(s string) string { return s },
		Process: func(ctx context.Context, _ string) error {
			if service.faceSuggestionsPending == nil {
				revision = service.catalog.WriteRevision()
			}
			err := service.rebuildFaceSuggestions(ctx, faceSuggestionComparisonBatch)
			if err == nil && service.faceSuggestionsPending == nil {
				settled = revision
			}
			return err
		}}
	return lane.Run(ctx)
}
