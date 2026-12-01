// Package vectorindex builds disposable, deterministic search projections from
// canonical document vector sets.
package vectorindex

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"

	"go.kenn.io/docbank/document"
)

const (
	generationFormat        = "docbank-vector-index/v1"
	generationDomain        = generationFormat + "\x00"
	generationVersion       = uint32(1)
	generationLayout        = "exact-row-major-f32le/v1"
	generationChecksumBytes = 32
	maxIdentityBytes        = 1 << 16
	defaultMaxRows          = 1_000_000
	defaultMaxDimension     = 1_048_576
	defaultMaxBytes         = int64(512 << 20)
)

// ErrGenerationTooLarge identifies a generation that exceeds its byte limit.
var ErrGenerationTooLarge = errors.New("vector index generation exceeds byte bounds")

// ErrGenerationTooManyRows and ErrGenerationTooManySets identify capacity limits.
var (
	ErrGenerationTooManyRows = errors.New("vector index source allocation exceeds build bounds")
	ErrGenerationTooManySets = errors.New("vector index manifest membership exceeds bounds")
)

var generationHeaderSize = uint32(len(generationDomain) + 4 + 4 + 8*6 + 4)

// Manifest is the canonical logical membership authority for one projection.
// SetIDs are canonical vector-set/v1 checksums in strictly ascending order.
// Each member contributes every row of its source set, in source order. Row
// removal or replacement requires a new source set and a new manifest.
type Manifest struct {
	Checksum string
	SetIDs   []string
}

// Options bounds a build before it allocates or encodes a generation. Zero
// values select conservative defaults.
type Options struct {
	MaxRows      int
	MaxDimension int
	MaxBytes     int64
}

// RowIdentity remains stable across index-layout replacements.
type RowIdentity struct {
	SetID         string
	InputKey      string
	InputChecksum string
}

// Neighbor identifies a logical row without exposing its vector payload.
// Score is populated for cosine and dot product; Distance is populated for L2.
type Neighbor struct {
	RowIdentity

	SourceRow RowIdentity

	Score    float64
	Distance float64
}

// Generation is a completely validated disposable vector-index generation.
type Generation struct {
	rowLookupOnce sync.Once
	rowLookup     map[RowIdentity]int
	manifest      Manifest
	vectorSpaceID string
	metric        string
	normalization string
	dimension     int
	rows          []RowIdentity
	vectors       []float32
	sections      generationSections
}

// GenerationMetadata is the immutable validated identity and shape of an open
// projection. Metadata returns an independent copy of Manifest.SetIDs.
type GenerationMetadata struct {
	Format        string
	Layout        string
	Manifest      Manifest
	VectorSpaceID string
	Metric        string
	Normalization string
	Dimension     int
	RowCount      int
}

type buildProjection struct {
	space          string
	metric         string
	normalization  string
	dimension      int
	rowCount       int
	metadataLength uint64
	sections       generationSections
}

// NewManifest constructs sorted logical membership and its complete checksum.
func NewManifest(setIDs []string) (Manifest, error) {
	if len(setIDs) > defaultMaxRows {
		return Manifest{}, validateManifest(Manifest{SetIDs: setIDs})
	}
	canonical := append([]string(nil), setIDs...)
	slices.Sort(canonical)
	manifest := Manifest{SetIDs: canonical}
	manifest.Checksum = manifestChecksum(canonical)
	if err := validateManifest(manifest); err != nil {
		return Manifest{}, err
	}
	return manifest, nil
}

// BuildGeneration builds one deterministic exact row-major projection. Vector
// sets may arrive in any order; manifest membership determines encoded order.
func BuildGeneration(manifest Manifest, sets []document.VectorSetV1, options Options) (*Generation, error) {
	bounds, err := normalizeOptions(options)
	if err != nil {
		return nil, err
	}
	if err := validateManifest(manifest); err != nil {
		return nil, err
	}
	if len(sets) != len(manifest.SetIDs) {
		return nil, errors.New("vector index sets do not match manifest membership")
	}
	projection, err := preflightBuildProjection(manifest, sets, bounds)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]document.VectorSetV1, len(sets))
	for index, set := range sets {
		_, id, encodeErr := document.EncodeVectorSetV1(set)
		if encodeErr != nil {
			return nil, fmt.Errorf("vector index source set %d: %w", index, encodeErr)
		}
		if _, duplicate := byID[id]; duplicate {
			return nil, fmt.Errorf("vector index source set %s has duplicate logical membership", id)
		}
		byID[id] = set
	}
	generation := &Generation{
		manifest:      Manifest{Checksum: manifest.Checksum, SetIDs: slices.Clone(manifest.SetIDs)},
		vectorSpaceID: projection.space, metric: projection.metric, normalization: projection.normalization,
		dimension: projection.dimension, sections: projection.sections,
		rows:    make([]RowIdentity, 0, projection.rowCount),
		vectors: make([]float32, projection.rowCount*projection.dimension),
	}
	for _, setID := range manifest.SetIDs {
		set, exists := byID[setID]
		if !exists {
			return nil, fmt.Errorf("vector index manifest names a missing vector set %s", setID)
		}
		for index, vector := range set.Vectors {
			copy(generation.vector(len(generation.rows)), vector)
			generation.rows = append(generation.rows, RowIdentity{
				SetID: setID, InputKey: set.InputKeys[index], InputChecksum: set.InputChecksums[index],
			})
		}
	}
	return generation, nil
}

func preflightBuildProjection(manifest Manifest, sets []document.VectorSetV1, bounds Options) (buildProjection, error) {
	projection := buildProjection{}
	for setIndex, set := range sets {
		if !validFingerprint(set.VectorSpaceFingerprint) || !document.IsValidVectorMetric(set.Metric) ||
			!validNormalization(set.Normalization) {
			return buildProjection{}, errors.New("vector index source set has an invalid descriptor")
		}
		if set.Dimension < 1 || set.Dimension > bounds.MaxDimension {
			return buildProjection{}, errors.New("vector index source allocation exceeds build bounds")
		}
		if len(set.Vectors) == 0 || len(set.InputKeys) != len(set.Vectors) ||
			len(set.InputChecksums) != len(set.Vectors) {
			return buildProjection{}, errors.New("vector index source allocation exceeds build bounds")
		}
		if len(set.Vectors) > bounds.MaxRows-projection.rowCount {
			return buildProjection{}, fmt.Errorf("%w: needs at least %d rows, over the %d row limit", ErrGenerationTooManyRows, projection.rowCount+len(set.Vectors), bounds.MaxRows)
		}
		if setIndex == 0 {
			projection.space, projection.metric = set.VectorSpaceFingerprint, set.Metric
			projection.normalization, projection.dimension = set.Normalization, set.Dimension
		} else if set.VectorSpaceFingerprint != projection.space || set.Metric != projection.metric ||
			set.Normalization != projection.normalization || set.Dimension != projection.dimension {
			return buildProjection{}, errors.New("vector index source sets use incompatible vector spaces")
		}
		for rowIndex, vector := range set.Vectors {
			if len(vector) != set.Dimension {
				return buildProjection{}, errors.New("vector index source row dimension does not match descriptor")
			}
			if !validIdentity(set.InputKeys[rowIndex]) || !validFingerprint(set.InputChecksums[rowIndex]) {
				return buildProjection{}, errors.New("vector index source row has an invalid identity")
			}
			if err := validateMetricVector(set.Metric, set.Normalization, vector); err != nil {
				return buildProjection{}, err
			}
			if err := addFramedIdentityLength(&projection.metadataLength, sha256.Size*2); err != nil {
				return buildProjection{}, err
			}
			for _, value := range []string{set.InputKeys[rowIndex], set.InputChecksums[rowIndex]} {
				if err := addFramedStringLength(&projection.metadataLength, value); err != nil {
					return buildProjection{}, err
				}
			}
		}
		projection.rowCount += len(set.Vectors)
	}
	if projection.rowCount == 0 {
		return buildProjection{}, errors.New("vector index requires at least one logical row")
	}
	for _, value := range []string{generationLayout, manifest.Checksum, projection.space, projection.metric, projection.normalization} {
		if err := addFramedStringLength(&projection.metadataLength, value); err != nil {
			return buildProjection{}, err
		}
	}
	sections, err := computeSections(projection.metadataLength, projection.rowCount, projection.dimension, bounds.MaxBytes)
	if err != nil {
		return buildProjection{}, err
	}
	projection.sections = sections
	return projection, nil
}

// SourceSetSize describes a distinct canonical set without loading its payload.
type SourceSetSize struct {
	Rows, Dimensions int
	PayloadSize      int64
}

// PreflightSource checks the exact encoded generation size from catalog metadata.
func PreflightSource(space, metric, normalization string, dimension int, sets []SourceSetSize, options Options) (uint64, error) {
	bounds, err := normalizeOptions(options)
	if err != nil {
		return 0, err
	}
	if !validFingerprint(space) || !document.IsValidVectorMetric(metric) || !validNormalization(normalization) || dimension < 1 || dimension > bounds.MaxDimension {
		return 0, errors.New("vector index source has an invalid descriptor")
	}
	if len(sets) == 0 {
		return 0, errors.New("vector index requires at least one logical row")
	}
	var metadata, rows uint64
	header := document.VectorSetV1HeaderLength(space, metric, normalization)
	for _, set := range sets {
		if set.Rows < 1 || set.Dimensions != dimension || set.PayloadSize < 1 {
			return 0, errors.New("vector index source has invalid set metadata")
		}
		vectors, ok := checkedProduct(uint64(set.Rows), uint64(dimension), 4)
		minimum, ok2 := checkedAdd(header, vectors)
		if !ok || !ok2 || uint64(set.PayloadSize) < minimum {
			return 0, errors.New("vector index source has inconsistent set size")
		}
		identities := uint64(set.PayloadSize) - minimum
		minIdentities, ok := checkedProduct(uint64(set.Rows), 4+1+4+sha256.Size*2)
		if !ok || identities < minIdentities {
			return 0, errors.New("vector index source has inconsistent identity size")
		}
		setIDs, ok := checkedProduct(uint64(set.Rows), 4+sha256.Size*2)
		metadata, ok2 = checkedAdd(metadata, identities)
		if !ok || !ok2 {
			return 0, errors.New("vector index source metadata overflows")
		}
		metadata, ok = checkedAdd(metadata, setIDs)
		rows, ok2 = checkedAdd(rows, uint64(set.Rows))
		if !ok || !ok2 {
			return 0, errors.New("vector index source metadata overflows")
		}
	}
	for _, value := range []string{generationLayout, strings.Repeat("0", sha256.Size*2), space, metric, normalization} {
		if err := addFramedStringLength(&metadata, value); err != nil {
			return 0, err
		}
	}
	if rows > uint64(maxInt()) {
		return 0, errors.New("vector index source metadata overflows")
	}
	sections, err := computeSections(metadata, int(rows), dimension, bounds.MaxBytes)
	if len(sets) > defaultMaxRows {
		err = errors.Join(fmt.Errorf("%w: needs %d sets, over the %d set limit", ErrGenerationTooManySets, len(sets), defaultMaxRows), err)
	}
	if rows > uint64(bounds.MaxRows) {
		err = errors.Join(fmt.Errorf("%w: needs %d rows, over the %d row limit", ErrGenerationTooManyRows, rows, bounds.MaxRows), err)
	}
	if err != nil {
		return 0, err
	}
	return sections.totalLength, nil
}

// OpenGeneration reads and completely validates one exact generation before
// returning a searchable value.
func OpenGeneration(reader io.ReaderAt, size int64) (*Generation, error) {
	if reader == nil {
		return nil, errors.New("vector index reader is required")
	}
	if size < int64(generationHeaderSize)+generationChecksumBytes || size > defaultMaxBytes || size > int64(maxInt()) {
		return nil, errors.New("vector index generation size exceeds bounds")
	}
	var trailing [1]byte
	if count, err := reader.ReadAt(trailing[:], size); count != 0 || err == nil {
		return nil, errors.New("vector index generation has trailing bytes")
	} else if !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("probe vector index generation boundary: %w", err)
	}
	encoded := make([]byte, int(size))
	if _, err := io.ReadFull(io.NewSectionReader(reader, 0, size), encoded); err != nil {
		return nil, errors.New("vector index generation is truncated")
	}
	return decodeGeneration(encoded)
}

// Bytes deterministically encodes an independent v1 generation. Encoded bytes
// are not retained by Generation; callers may retain them for persistence.
// A nil or uninitialized generation returns nil.
func (generation *Generation) Bytes() []byte {
	if generation == nil || len(generation.rows) == 0 {
		return nil
	}
	return encodeGeneration(generation)
}

func (generation *Generation) vector(row int) []float32 {
	start := row * generation.dimension
	return generation.vectors[start : start+generation.dimension : start+generation.dimension]
}

// RowVectors returns read-only views of exact stored rows for catalog identities.
// Callers must not modify the rows. Each view retains its immutable generation's
// vector storage and has no spare capacity.
func (generation *Generation) RowVectors(identities []RowIdentity) map[RowIdentity][]float32 {
	generation.rowLookupOnce.Do(func() {
		generation.rowLookup = make(map[RowIdentity]int, len(generation.rows))
		for i, identity := range generation.rows {
			generation.rowLookup[identity] = i
		}
	})
	result := make(map[RowIdentity][]float32, len(identities))
	for _, identity := range identities {
		if i, ok := generation.rowLookup[identity]; ok {
			result[identity] = generation.vector(i)
		}
	}
	return result
}

// VectorSpaceID returns the validated vector-space identity without copying the manifest.
func (generation *Generation) VectorSpaceID() string { return generation.vectorSpaceID }

// Metadata returns the validated authority identity, descriptor, and shape
// required to fence a persisted generation and supply exact search bounds.
func (generation *Generation) Metadata() GenerationMetadata {
	if generation == nil {
		return GenerationMetadata{}
	}
	return GenerationMetadata{
		Format: generationFormat,
		Layout: generationLayout,
		Manifest: Manifest{
			Checksum: generation.manifest.Checksum,
			SetIDs:   slices.Clone(generation.manifest.SetIDs),
		},
		VectorSpaceID: generation.vectorSpaceID,
		Metric:        generation.metric, Normalization: generation.normalization,
		Dimension: generation.dimension, RowCount: len(generation.rows),
	}
}

// Search scans the complete generation and returns the exact k nearest rows.
func (generation *Generation) Search(query []float32, k int) ([]Neighbor, error) {
	return generation.searchRows(query, nil, k)
}

// SearchRows performs exact search over exactly the supplied logical rows.
// Every supplied identity must occur once in this generation, so callers can
// fence the ANN input before vector scoring begins.
func (generation *Generation) SearchRows(query []float32, identities []RowIdentity) ([]Neighbor, error) {
	if generation == nil || len(generation.rows) == 0 {
		return nil, errors.New("vector index generation is not open")
	}
	if len(identities) == 0 {
		return nil, nil
	}
	selected := make(map[RowIdentity]struct{}, len(identities))
	for _, identity := range identities {
		if _, duplicate := selected[identity]; duplicate {
			return nil, errors.New("vector index selected rows contain a duplicate identity")
		}
		selected[identity] = struct{}{}
	}
	rows := make([]int, 0, len(identities))
	for index, row := range generation.rows {
		if _, included := selected[row]; included {
			rows = append(rows, index)
		}
	}
	if len(rows) != len(selected) {
		return nil, errors.New("vector index selected row is absent from generation")
	}
	return generation.searchRows(query, rows, len(rows))
}

var ErrSimilarSearchScoringBudgetExceeded = errors.New("similar search scoring budget exceeded")

const maxSimilarScoringPairs = 1_000_000

// SearchSimilarRows scores candidates against every stored source row.
func (generation *Generation) SearchSimilarRows(ctx context.Context, sources, identities []RowIdentity) ([]Neighbor, error) {
	if generation == nil || len(generation.rows) == 0 {
		return nil, errors.New("vector index generation is not open")
	}
	if len(sources) == 0 {
		return nil, errors.New("vector index source rows are required")
	}
	selected := make(map[RowIdentity]bool, len(sources))
	for _, source := range sources {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if _, duplicate := selected[source]; duplicate {
			return nil, errors.New("vector index source rows contain a duplicate identity")
		}
		selected[source] = false
	}
	candidates := make(map[RowIdentity]struct{}, len(identities))
	for _, identity := range identities {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if _, duplicate := candidates[identity]; duplicate {
			return nil, errors.New("vector index selected rows contain a duplicate identity")
		}
		candidates[identity] = struct{}{}
	}
	var sourceRows, candidateRows []int
	for index, identity := range generation.rows {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if _, wanted := selected[identity]; wanted {
			selected[identity] = true
			sourceRows = append(sourceRows, index)
		}
		if _, wanted := candidates[identity]; wanted {
			candidateRows = append(candidateRows, index)
		}
	}
	if len(candidateRows) != len(candidates) {
		return nil, errors.New("vector index selected row is absent from generation")
	}
	for _, found := range selected {
		if !found {
			return nil, errors.New("vector index source row is absent from generation")
		}
	}
	if len(candidateRows) > 0 && len(sourceRows) > maxSimilarScoringPairs/len(candidateRows) {
		return nil, ErrSimilarSearchScoringBudgetExceeded
	}
	best := make([]Neighbor, len(candidateRows))
	// ponytail: exact source-by-candidate scoring; revisit its bounded cost after rerank evaluation.
	for sourcePosition, source := range sourceRows {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		for i, index := range candidateRows {
			candidate := generation.scoreRow(generation.vector(source), index)
			candidate.SourceRow = generation.rows[source]
			better := candidate.Score > best[i].Score
			tied := candidate.Score == best[i].Score
			if generation.metric == document.VectorMetricL2 {
				better = candidate.Distance < best[i].Distance
				tied = candidate.Distance == best[i].Distance
			}
			if sourcePosition == 0 || better || tied && CompareIdentity(candidate.SourceRow, best[i].SourceRow) < 0 {
				best[i] = candidate
			}
		}
	}
	slices.SortFunc(best, func(a, b Neighbor) int {
		if generation.metric == document.VectorMetricL2 {
			if a.Distance < b.Distance {
				return -1
			}
			if a.Distance > b.Distance {
				return 1
			}
		} else {
			if a.Score > b.Score {
				return -1
			}
			if a.Score < b.Score {
				return 1
			}
		}
		return CompareIdentity(a.RowIdentity, b.RowIdentity)
	})
	return best, ctx.Err()
}

func (generation *Generation) scoreRow(query []float32, index int) Neighbor {
	neighbor := Neighbor{RowIdentity: generation.rows[index]}
	switch generation.metric {
	case document.VectorMetricCosine:
		neighbor.Score = Cosine(query, generation.vector(index))
	case document.VectorMetricDotProduct:
		neighbor.Score = dot(query, generation.vector(index))
	case document.VectorMetricL2:
		neighbor.Distance = Euclidean(query, generation.vector(index))
	}
	return neighbor
}

func (generation *Generation) searchRows(query []float32, rows []int, k int) ([]Neighbor, error) {
	if generation == nil || len(generation.rows) == 0 {
		return nil, errors.New("vector index generation is not open")
	}
	rowCount := len(generation.rows)
	if rows != nil {
		rowCount = len(rows)
	}
	if k < 1 || k > rowCount {
		return nil, errors.New("vector index search k is outside row bounds")
	}
	if len(query) != generation.dimension {
		return nil, errors.New("vector index query dimension does not match generation")
	}
	if err := validateMetricVector(generation.metric, generation.normalization, query); err != nil {
		return nil, fmt.Errorf("vector index query: %w", err)
	}

	neighbors := make([]Neighbor, rowCount)
	for position := range rowCount {
		index := position
		if rows != nil {
			index = rows[position]
		}
		neighbors[position] = generation.scoreRow(query, index)
	}
	sort.Slice(neighbors, func(left, right int) bool {
		if generation.metric == document.VectorMetricL2 {
			if neighbors[left].Distance != neighbors[right].Distance {
				return neighbors[left].Distance < neighbors[right].Distance
			}
		} else if neighbors[left].Score != neighbors[right].Score {
			return neighbors[left].Score > neighbors[right].Score
		}
		return CompareIdentity(neighbors[left].RowIdentity, neighbors[right].RowIdentity) < 0
	})
	return append([]Neighbor(nil), neighbors[:k]...), nil
}

func normalizeOptions(options Options) (Options, error) {
	if options.MaxRows < 0 || options.MaxDimension < 0 || options.MaxBytes < 0 {
		return Options{}, errors.New("vector index build bounds cannot be negative")
	}
	if options.MaxRows == 0 {
		options.MaxRows = defaultMaxRows
	}
	if options.MaxDimension == 0 {
		options.MaxDimension = defaultMaxDimension
	}
	if options.MaxBytes == 0 {
		options.MaxBytes = defaultMaxBytes
	}
	if options.MaxRows > defaultMaxRows || options.MaxDimension > defaultMaxDimension || options.MaxBytes > defaultMaxBytes {
		return Options{}, errors.New("vector index build bounds exceed implementation limits")
	}
	return options, nil
}

func validateManifest(manifest Manifest) error {
	if len(manifest.SetIDs) == 0 {
		return errors.New("vector index manifest membership exceeds bounds")
	}
	if len(manifest.SetIDs) > defaultMaxRows {
		return fmt.Errorf("%w: needs %d sets, over the %d set limit", ErrGenerationTooManySets, len(manifest.SetIDs), defaultMaxRows)
	}
	for index, setID := range manifest.SetIDs {
		if !validFingerprint(setID) {
			return errors.New("vector index manifest contains an invalid set identity")
		}
		if index > 0 && manifest.SetIDs[index-1] >= setID {
			return errors.New("vector index manifest is not canonically sorted")
		}
	}
	if !validFingerprint(manifest.Checksum) || manifest.Checksum != manifestChecksum(manifest.SetIDs) {
		return errors.New("vector index source manifest checksum mismatch")
	}
	return nil
}

func manifestChecksum(setIDs []string) string {
	hash := sha256.New()
	for _, setID := range setIDs {
		_, _ = hash.Write([]byte(setID))
		_, _ = hash.Write([]byte{'\n'})
	}
	return hex.EncodeToString(hash.Sum(nil))
}

// generationSections is shared by build sizing, encoding, and header validation.
type generationSections struct {
	metadataOffset uint64
	metadataLength uint64
	vectorOffset   uint64
	vectorLength   uint64
	checksumOffset uint64
	totalLength    uint64
}

func computeSections(metadataLength uint64, rows, dimension int, maxBytes int64) (generationSections, error) {
	if rows < 1 || dimension < 1 || dimension > defaultMaxDimension {
		return generationSections{}, errors.New("vector index generation dimensions exceed bounds")
	}
	if maxBytes < 1 || maxBytes > defaultMaxBytes {
		return generationSections{}, errors.New("vector index generation exceeds byte bounds")
	}
	vectorLength, ok := checkedProduct(uint64(rows), uint64(dimension), 4)
	vectorOffset, metadataOK := checkedAdd(uint64(generationHeaderSize), metadataLength)
	checksumOffset, vectorOK := checkedAdd(vectorOffset, vectorLength)
	totalLength, totalOK := checkedAdd(checksumOffset, generationChecksumBytes)
	if !ok || !metadataOK || !vectorOK || !totalOK {
		return generationSections{}, errors.New("vector index generation exceeds byte bounds")
	}
	if totalLength > uint64(maxBytes) {
		return generationSections{}, fmt.Errorf("%w: needs %d bytes (%.1f MiB), over the %d byte (%g MiB) limit", ErrGenerationTooLarge, totalLength, float64(totalLength)/(1<<20), maxBytes, float64(maxBytes)/(1<<20))
	}
	return generationSections{uint64(generationHeaderSize), metadataLength, vectorOffset, vectorLength, checksumOffset, totalLength}, nil
}

func encodeGeneration(generation *Generation) []byte {
	sections := generation.sections
	output := make([]byte, 0, int(sections.totalLength)) //nolint:gosec // computeSections bounds total length to 512 MiB.
	output = append(output, generationDomain...)
	output = binary.LittleEndian.AppendUint32(output, generationVersion)
	output = binary.LittleEndian.AppendUint32(output, generationHeaderSize)
	for _, value := range []uint64{sections.metadataOffset, sections.metadataLength, sections.vectorOffset, sections.vectorLength, sections.checksumOffset, uint64(len(generation.rows))} {
		output = binary.LittleEndian.AppendUint64(output, value)
	}
	output = binary.LittleEndian.AppendUint32(output, uint32(generation.dimension)) //nolint:gosec // Validated dimension is at most 16,384.
	for _, value := range []string{generationLayout, generation.manifest.Checksum, generation.vectorSpaceID, generation.metric, generation.normalization} {
		output = appendString(output, value)
	}
	for _, row := range generation.rows {
		for _, value := range []string{row.SetID, row.InputKey, row.InputChecksum} {
			output = appendString(output, value)
		}
	}
	for _, value := range generation.vectors {
		if value == 0 {
			value = 0
		}
		output = binary.LittleEndian.AppendUint32(output, math.Float32bits(value))
	}
	checksum := generationChecksum(output)
	return append(output, checksum[:]...)
}

func appendString(output []byte, value string) []byte {
	output = binary.LittleEndian.AppendUint32(output, uint32(len(value))) //nolint:gosec // Validated strings are at most 64 KiB.
	return append(output, value...)
}

func addFramedStringLength(total *uint64, value string) error {
	if !validIdentity(value) {
		return errors.New("vector index identity must be bounded non-empty UTF-8")
	}
	return addFramedIdentityLength(total, len(value))
}

func addFramedIdentityLength(total *uint64, length int) error {
	if length < 1 || length > maxIdentityBytes {
		return errors.New("vector index identity length exceeds bounds")
	}
	framedLength, ok := checkedAdd(4, uint64(length))
	if !ok {
		return errors.New("vector index metadata length overflows")
	}
	updated, ok := checkedAdd(*total, framedLength)
	if !ok {
		return errors.New("vector index metadata length overflows")
	}
	*total = updated
	return nil
}

func decodeGeneration(encoded []byte) (*Generation, error) {
	sections, rows, dimension, err := decodeHeader(encoded)
	if err != nil {
		return nil, err
	}
	generation, err := decodeMetadata(encoded[sections.metadataOffset:sections.vectorOffset], rows, dimension)
	if err != nil {
		return nil, err
	}
	generation.sections = sections
	if err := generation.decodeVectors(encoded[sections.vectorOffset:sections.checksumOffset]); err != nil {
		return nil, err
	}
	if err := generation.verifySourceSetIdentities(); err != nil {
		return nil, err
	}
	return generation, nil
}

func decodeHeader(encoded []byte) (generationSections, int, int, error) {
	if len(encoded) < int(generationHeaderSize)+generationChecksumBytes {
		return generationSections{}, 0, 0, errors.New("vector index generation is truncated")
	}
	if string(encoded[:len(generationDomain)]) != generationDomain {
		return generationSections{}, 0, 0, errors.New("vector index generation has an invalid domain")
	}
	header := encoded[len(generationDomain):generationHeaderSize]
	if binary.LittleEndian.Uint32(header) != generationVersion {
		return generationSections{}, 0, 0, errors.New("vector index generation has an unsupported version")
	}
	if binary.LittleEndian.Uint32(header[4:]) != generationHeaderSize {
		return generationSections{}, 0, 0, errors.New("vector index generation has an invalid header size")
	}
	fields := header[8:]
	rowCount := binary.LittleEndian.Uint64(fields[40:])
	dimension := binary.LittleEndian.Uint32(fields[48:])
	if rowCount == 0 || rowCount > defaultMaxRows || dimension == 0 || dimension > defaultMaxDimension {
		return generationSections{}, 0, 0, errors.New("vector index generation dimensions exceed bounds")
	}
	metadataLength := binary.LittleEndian.Uint64(fields[8:])
	sections, err := computeSections(metadataLength, int(rowCount), int(dimension), defaultMaxBytes)
	if err != nil {
		return generationSections{}, 0, 0, err
	}
	if metadataLength == 0 || sections.metadataOffset != binary.LittleEndian.Uint64(fields) ||
		sections.vectorOffset != binary.LittleEndian.Uint64(fields[16:]) ||
		sections.vectorLength != binary.LittleEndian.Uint64(fields[24:]) ||
		sections.checksumOffset != binary.LittleEndian.Uint64(fields[32:]) || sections.totalLength != uint64(len(encoded)) {
		return generationSections{}, 0, 0, errors.New("vector index generation has invalid or overlapping sections")
	}
	checksum := generationChecksum(encoded[:sections.checksumOffset])
	if !bytes.Equal(checksum[:], encoded[sections.checksumOffset:]) {
		return generationSections{}, 0, 0, errors.New("vector index generation checksum mismatch")
	}
	return sections, int(rowCount), int(dimension), nil
}

func decodeMetadata(metadata []byte, rowCount, dimension int) (*Generation, error) {
	metadataReader := metadata
	layout, err := readString(&metadataReader)
	if err != nil || layout != generationLayout {
		return nil, errors.New("vector index generation has an unsupported layout")
	}
	manifestChecksumValue, err := readString(&metadataReader)
	if err != nil || !validFingerprint(manifestChecksumValue) {
		return nil, errors.New("vector index generation has an invalid manifest checksum")
	}
	space, err := readString(&metadataReader)
	if err != nil || !validFingerprint(space) {
		return nil, errors.New("vector index generation has an invalid vector-space identity")
	}
	metric, err := readString(&metadataReader)
	if err != nil || !document.IsValidVectorMetric(metric) {
		return nil, errors.New("vector index generation has an unsupported metric")
	}
	normalization, err := readString(&metadataReader)
	if err != nil || !validNormalization(normalization) {
		return nil, errors.New("vector index generation has an unsupported normalization")
	}

	rows := make([]RowIdentity, rowCount)
	setIDs := make([]string, 0)
	type logicalRowKey struct{ setID, inputKey string }
	seenRows := make(map[logicalRowKey]struct{}, rowCount)
	for index := range rows {
		setID, readErr := readString(&metadataReader)
		if readErr != nil || !validFingerprint(setID) {
			return nil, errors.New("vector index generation has an invalid row set identity")
		}
		inputKey, readErr := readString(&metadataReader)
		if readErr != nil || !validIdentity(inputKey) {
			return nil, errors.New("vector index generation has an invalid row input identity")
		}
		inputChecksum, readErr := readString(&metadataReader)
		if readErr != nil || !validFingerprint(inputChecksum) {
			return nil, errors.New("vector index generation has an invalid row checksum")
		}
		identity := RowIdentity{SetID: setID, InputKey: inputKey, InputChecksum: inputChecksum}
		logicalKey := logicalRowKey{setID: setID, inputKey: inputKey}
		if _, duplicate := seenRows[logicalKey]; duplicate {
			return nil, errors.New("vector index generation contains duplicate logical rows")
		}
		seenRows[logicalKey] = struct{}{}
		if len(setIDs) == 0 || setIDs[len(setIDs)-1] != setID {
			if len(setIDs) > 0 && setIDs[len(setIDs)-1] >= setID {
				return nil, errors.New("vector index generation rows are not canonically ordered")
			}
			setIDs = append(setIDs, setID)
		}
		rows[index] = identity
	}
	if len(metadataReader) != 0 {
		return nil, errors.New("vector index generation metadata has trailing bytes")
	}
	if manifestChecksum(setIDs) != manifestChecksumValue {
		return nil, errors.New("vector index generation manifest checksum does not match rows")
	}

	return &Generation{
		manifest:      Manifest{Checksum: manifestChecksumValue, SetIDs: setIDs},
		vectorSpaceID: space, metric: metric, normalization: normalization,
		dimension: dimension, rows: rows,
	}, nil
}

func (generation *Generation) decodeVectors(encoded []byte) error {
	generation.vectors = make([]float32, len(encoded)/4)
	for index := range generation.vectors {
		bits := binary.LittleEndian.Uint32(encoded[index*4:])
		value := math.Float32frombits(bits)
		if !finite(value) || value == 0 && bits != 0 {
			return fmt.Errorf("vector index row %d scalar %d: non-canonical vector scalars", index/generation.dimension, index%generation.dimension)
		}
		generation.vectors[index] = value
	}
	for index, row := range generation.rows {
		if err := validateMetricVector(generation.metric, generation.normalization, generation.vector(index)); err != nil {
			return fmt.Errorf("vector index set %s row %d (%q): %w", row.SetID, index, row.InputKey, err)
		}
	}
	return nil
}

func (generation *Generation) verifySourceSetIdentities() error {
	rows := generation.rows
	for start := 0; start < len(rows); {
		end := start + 1
		for end < len(rows) && rows[end].SetID == rows[start].SetID {
			end++
		}
		set := document.VectorSetV1{
			VectorSpaceFingerprint: generation.vectorSpaceID,
			Metric:                 generation.metric,
			Normalization:          generation.normalization,
			Dimension:              generation.dimension,
			InputKeys:              make([]string, end-start),
			InputChecksums:         make([]string, end-start),
			Vectors:                make([][]float32, end-start),
		}
		for index := start; index < end; index++ {
			setIndex := index - start
			set.InputKeys[setIndex] = rows[index].InputKey
			set.InputChecksums[setIndex] = rows[index].InputChecksum
			set.Vectors[setIndex] = generation.vector(index)
		}
		_, sourceSetID, err := document.EncodeVectorSetV1(set)
		if err != nil || sourceSetID != rows[start].SetID {
			return fmt.Errorf("vector index generation does not match source set identity %s (rows %d-%d)", rows[start].SetID, start, end-1)
		}
		start = end
	}
	return nil
}

func validateMetricVector(metric, normalization string, vector []float32) error {
	if !document.IsValidVectorMetric(metric) || !validNormalization(normalization) {
		return errors.New("vector index metric or normalization is unsupported")
	}
	normSquared := 0.0
	for _, value := range vector {
		if !finite(value) {
			return errors.New("vector index contains a non-finite scalar")
		}
		normSquared += float64(value) * float64(value)
	}
	if metric == document.VectorMetricCosine && normSquared == 0 {
		return errors.New("vector index cosine vectors must be non-zero")
	}
	if normalization == document.VectorNormalizationUnitLength && math.Abs(math.Sqrt(normSquared)-1) > 1e-4 {
		return errors.New("vector index unit-length vector does not match normalization contract")
	}
	return nil
}

func validNormalization(normalization string) bool {
	return normalization == document.VectorNormalizationNone || normalization == document.VectorNormalizationUnitLength
}

func validFingerprint(value string) bool {
	if len(value) != sha256.Size*2 {
		return false
	}
	for _, character := range value {
		if character < '0' || character > '9' && character < 'a' || character > 'f' {
			return false
		}
	}
	return true
}

func validIdentity(value string) bool {
	return value != "" && len(value) <= maxIdentityBytes && utf8.ValidString(value)
}

func finite(value float32) bool {
	return !math.IsNaN(float64(value)) && !math.IsInf(float64(value), 0)
}

func dot(left, right []float32) float64 {
	result := 0.0
	for index := range left {
		result += float64(left[index]) * float64(right[index])
	}
	return result
}

// Cosine returns the cosine similarity of equal-length vectors.
// Both vectors must be finite and non-zero.
func Cosine(left, right []float32) float64 {
	dotProduct, leftNorm, rightNorm := 0.0, 0.0, 0.0
	for index := range left {
		leftValue, rightValue := float64(left[index]), float64(right[index])
		dotProduct += leftValue * rightValue
		leftNorm += leftValue * leftValue
		rightNorm += rightValue * rightValue
	}
	return dotProduct / (math.Sqrt(leftNorm) * math.Sqrt(rightNorm))
}

// Euclidean returns the distance between vectors in the same space.
func Euclidean(left, right []float32) float64 {
	if len(left) != len(right) || len(left) == 0 {
		return math.Inf(1)
	}
	squared := 0.0
	for index := range left {
		delta := float64(left[index]) - float64(right[index])
		squared += delta * delta
	}
	return math.Sqrt(squared)
}

// CompareIdentity orders rows by vector set, input key, and input checksum.
func CompareIdentity(left, right RowIdentity) int {
	if comparison := strings.Compare(left.SetID, right.SetID); comparison != 0 {
		return comparison
	}
	if comparison := strings.Compare(left.InputKey, right.InputKey); comparison != 0 {
		return comparison
	}
	return strings.Compare(left.InputChecksum, right.InputChecksum)
}

func generationChecksum(data []byte) [sha256.Size]byte {
	hash := sha256.New()
	_, _ = hash.Write([]byte(generationDomain))
	_, _ = hash.Write(data)
	var result [sha256.Size]byte
	copy(result[:], hash.Sum(nil))
	return result
}

func readString(remaining *[]byte) (string, error) {
	data := *remaining
	if len(data) < 4 {
		return "", errors.New("vector index generation is truncated")
	}
	length := binary.LittleEndian.Uint32(data)
	data = data[4:]
	if length == 0 || length > maxIdentityBytes || uint64(length) > uint64(len(data)) {
		return "", errors.New("vector index generation has an invalid string length")
	}
	value := data[:length]
	if !utf8.Valid(value) {
		return "", errors.New("vector index generation contains invalid UTF-8")
	}
	*remaining = data[length:]
	return string(value), nil
}

func checkedAdd(left, right uint64) (uint64, bool) {
	if left > math.MaxUint64-right {
		return 0, false
	}
	return left + right, true
}

func checkedProduct(values ...uint64) (uint64, bool) {
	result := uint64(1)
	for _, value := range values {
		if value != 0 && result > math.MaxUint64/value {
			return 0, false
		}
		result *= value
	}
	return result, true
}

func maxInt() int {
	return int(^uint(0) >> 1)
}

// UnitCentroid returns the normalized sum of vectors from one vector space.
func UnitCentroid(vectors [][]float32) []float32 {
	if len(vectors) == 0 {
		return nil
	}
	sum := make([]float64, len(vectors[0]))
	for _, v := range vectors {
		for i, x := range v {
			sum[i] += float64(x)
		}
	}
	var norm float64
	for _, x := range sum {
		norm += x * x
	}
	if norm == 0 {
		return nil
	}
	norm = math.Sqrt(norm)
	result := make([]float32, len(sum))
	for i, x := range sum {
		result[i] = float32(x / norm)
	}
	return result
}
