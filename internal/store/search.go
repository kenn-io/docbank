package store

import (
	"cmp"
	"container/heap"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"go.kenn.io/docbank/document"
	querypkg "go.kenn.io/docbank/internal/query"
	"go.kenn.io/docbank/internal/vectorindex"
	"go.kenn.io/kit/search/lexical"
	"go.kenn.io/kit/search/sqlitefts"
	"go.kenn.io/kit/search/sqlquery"
)

// MaxSearchSourceFenceIDs is the shared hard bound for exact search authority.
const MaxSearchSourceFenceIDs = 4096

// SearchHit is a search result with its display path.
type SearchHit struct {
	Node  Node
	Path  string
	Match string
}

// ExplainedLexicalCandidate adds stable evidence identity and a bounded
// display excerpt for files under the requested lexical ordering.
type ExplainedLexicalCandidate struct {
	Node         Node
	Path         string
	Match        string
	EvidenceKind string
	BuildID      string
	SegmentID    string
	BlobHash     string
	Excerpt      string
	Locator      document.EvidenceLocatorV1

	excerptPrefix string
}

// SearchMediaEvidence retains the exact immutable artifacts needed to map one
// rendition-chunk embedding back to its normalized evidence unit.
type SearchMediaEvidence struct {
	BuildID               string
	GenerationBlobHash    string
	GenerationEncodedSize int64
	GenerationChecksum    string
	EvidenceFingerprint   string
	EvidenceEncodedSize   int64
	InputCount            int
}

const maxExplainedSearchExcerptRunes = 512

// currentRenditionChunkAuthoritySQL is the shared serving predicate for a
// rendition-chunk embedding. Every caller supplies embedding_sets as es and
// embedding_input_generations as eig.
const currentRenditionChunkAuthoritySQL = `EXISTS (
	SELECT 1 FROM rendition_heads current_rh
	JOIN rendition_attachments current_ra ON current_ra.attachment_id=current_rh.attachment_id
	 AND current_ra.content_version_id=current_rh.content_version_id
	 AND current_ra.profile_fingerprint=current_rh.profile_fingerprint
	JOIN rendition_builds current_rb ON current_rb.build_id=current_ra.build_id
	JOIN blobs current_evidence_blob ON current_evidence_blob.hash=eig.evidence_fingerprint
	WHERE current_rh.content_version_id=es.content_version_id
	 AND current_rh.profile_fingerprint=es.profile_fingerprint
	 AND current_rh.attachment_id=eig.attachment_id
	 AND current_rb.evidence_checksum=eig.evidence_fingerprint
)`

// SearchExplainedLexicalCandidates prefers filenames unless contentFirst is set.
// Content selection and evidence resolution share one lexical-generation read.
func (s *Store) SearchExplainedLexicalCandidates(ctx context.Context, query string, limit int,
	opts SearchOptions, contentFirst bool,
) ([]ExplainedLexicalCandidate, bool, error) {
	fq, _, _ := prepareSearch(query)
	textTerms := prepareContentTerms(query, fq)
	return s.searchExplainedLexicalCandidates(ctx, query, fq, textTerms, limit, opts, contentFirst, false)
}

func (s *Store) searchExplainedLexicalCandidates(ctx context.Context, query, fq string, textTerms contentTerms, limit int,
	opts SearchOptions, contentFirst, includeDirectories bool,
) ([]ExplainedLexicalCandidate, bool, error) {
	if limit <= 0 {
		limit = 50
	}
	var err error
	opts, err = s.NormalizeSearchOptions(ctx, opts)
	if err != nil {
		return nil, false, err
	}
	if opts.PhotoScope != nil {
		request := *opts.PhotoScope
		if opts.PhotoLexicalQuery == nil {
			return nil, false, ErrInvalidPhotoQuery
		}
		request.Query = *opts.PhotoLexicalQuery
		request.Query.Mode = querypkg.ModeLexical
		request.Query.Sort = querypkg.Sort{Field: "relevance", Direction: "desc"}
		request.PageSize = min(limit+1, MaxPhotoMapPageSize)
		request.Stacks = false
		request.Recipes = nil
		request.Facets = nil
		page, err := s.ListPhotoAssets(ctx, request, nil)
		if err != nil {
			return nil, false, err
		}
		hits := make([]ExplainedLexicalCandidate, 0, min(limit, len(page.Items)))
		for _, row := range page.Items[:min(limit, len(page.Items))] {
			hits = append(hits, ExplainedLexicalCandidate{Node: Node{ID: row.NodeID, CurrentVersionID: row.ContentVersionID, Name: row.Name, BlobHash: row.sourceHash}, EvidenceKind: "node_name"})
		}
		return hits, page.Total > int64(limit), nil
	}
	if fq == "" {
		return nil, false, nil
	}
	nameFilterSQL, filterSQL, renditionFilterSQL, filterArgs := searchCandidateFiltersSQL(opts)
	selectedCTE, selectedJoin, attachmentSelection, selectedArgs := "", "", "", []any(nil)
	if len(opts.SelectedBuilds) != 0 {
		encoded, err := json.Marshal(opts.SelectedBuilds)
		if err != nil {
			return nil, false, err
		}
		selectedCTE = `WITH selected AS MATERIALIZED (
			SELECT json_extract(value,'$.content_version_id') content_version_id,
			json_extract(value,'$.build_id') build_id FROM json_each(?)) `
		// Check each build's pairs before catalog joins to avoid repeating the fence scan.
		selectedJoin = ` CROSS JOIN selected ON selected.build_id=rendition_lexical_fts.build_id `
		attachmentSelection = ` AND a.content_version_id=selected.content_version_id `
		selectedArgs = []any{string(encoded)}
	}
	var nameHits []SearchHit
	if len(opts.SelectedBuilds) == 0 {
		names, err := nameSearchCandidates(fq)
		if s.postgresSchema != "" {
			names, err = postgresNameSearch(query, opts, limit, !includeDirectories)
		}
		if err != nil {
			return nil, false, err
		}
		nameQuery := sqlquery.Query{SQL: nameSearchPageSQL(names.SQL,
			"AND n.kind='file' AND cv.version_id IS NOT NULL "+nameFilterSQL),
			Args: append(append(names.Args, filterArgs...), limit+1)}
		if s.postgresSchema != "" {
			nameQuery = names
		}
		rows, err := s.db.QueryContext(ctx, nameQuery.SQL, nameQuery.Args...)
		if err != nil {
			return nil, false, err
		}
		nameHits, err = scanSearchRows(rows, SearchMatchName, query)
		if err != nil {
			return nil, false, err
		}
		if !contentFirst && len(nameHits) > limit {
			nameHits = nameHits[:limit]
			if err := s.addSearchPaths(ctx, nameHits); err != nil {
				return nil, false, err
			}
			return explainedNameCandidates(nameHits), true, nil
		}
		if err := s.addSearchPaths(ctx, nameHits); err != nil {
			return nil, false, err
		}
	}
	remaining := limit - len(nameHits)
	if contentFirst {
		remaining = limit
	}
	nameSeen := make(map[int64]struct{}, len(nameHits))
	for _, hit := range nameHits {
		nameSeen[hit.Node.ID] = struct{}{}
	}
	var content []ExplainedLexicalCandidate
	queryContent := func(queryer metadataQuerier, generationID string) (retErr error) {
		var indexRowIDs []int64
		if len(opts.SelectedBuilds) != 0 && generationID == "" {
			return errors.New("selected media builds have no lexical generation")
		}
		table := "content_fts"
		if generationID != "" {
			table = "rendition_lexical_fts"
		}
		condition, excerpt := textTerms.sqliteCondition(table), textTerms.sqliteExcerpt(table)
		args := slices.Concat(selectedArgs, excerpt.Args, condition.Args)
		contentQuery := `SELECT ` + nodeCols + `,'' AS build_id,'' AS segment_id,
			 ` + excerpt.SQL + ` AS excerpt,'' AS locator_json,'' AS headings_json,'' AS provider_id
			FROM content_fts CROSS JOIN content_versions matched_cv ON matched_cv.blob_hash=content_fts.blob_hash
			CROSS JOIN nodes n ON n.id=matched_cv.node_id AND n.current_version_id=matched_cv.version_id
			CROSS JOIN content_versions cv ON cv.version_id=matched_cv.version_id
			CROSS JOIN text_searchable_versions tsv ON tsv.version_id=matched_cv.version_id
			WHERE ` + condition.SQL + ` AND n.trashed_at IS NULL ` + filterSQL + `
			ORDER BY ` + textTerms.rank(table) + `,n.name,n.id,content_fts.rowid`
		if generationID != "" {
			contentQuery = selectedCTE + `SELECT ` + nodeCols + `,rendition_lexical_fts.build_id,
				 rendition_lexical_fts.segment_id,` + excerpt.SQL + `,
				 ru.locator_json,ru.heading_path_json,coalesce(json_extract(rb.provider_receipt_json,'$.provider_id'),'')
				FROM rendition_lexical_fts ` + selectedJoin + `
				CROSS JOIN rendition_lexical_generation_builds gb
				 ON gb.build_id=rendition_lexical_fts.build_id
				CROSS JOIN rendition_lexical_segments ls ON ls.build_id=rendition_lexical_fts.build_id
				 AND ls.segment_id=rendition_lexical_fts.segment_id
				CROSS JOIN rendition_units ru ON ru.build_id=ls.build_id AND ru.unit_id=ls.unit_id
				JOIN rendition_builds rb ON rb.build_id=ls.build_id
				JOIN rendition_attachments a
				 ON a.build_id=rendition_lexical_fts.build_id ` + attachmentSelection + `
				JOIN rendition_heads rh ON rh.content_version_id=a.content_version_id
				 AND rh.profile_fingerprint=a.profile_fingerprint AND rh.attachment_id=a.attachment_id
				JOIN content_versions cv ON cv.version_id=a.content_version_id
				JOIN nodes n ON n.id=cv.node_id AND n.current_version_id=cv.version_id
				WHERE ` + condition.SQL + ` AND gb.generation_id=?
				 AND n.trashed_at IS NULL ` + renditionFilterSQL + `
				ORDER BY ` + textTerms.rank(table) + `,n.name,n.id,
				 rendition_lexical_fts.build_id,rendition_lexical_fts.segment_id`
			args = append(args, generationID)
		}
		args = append(args, filterArgs...)
		if s.postgresSchema != "" {
			native, err := postgresContentSearch(textTerms, generationID, opts)
			if err != nil {
				return err
			}
			contentQuery, args = native.SQL, native.Args
		}
		rows, err := queryer.QueryContext(ctx, contentQuery, args...)
		if err != nil {
			return err
		}
		defer func() { retErr = errors.Join(retErr, rows.Close()) }()
		type candidateKey struct {
			nodeID  int64
			buildID string
		}
		seenContent := make(map[candidateKey]struct{}, remaining+1)
		for rows.Next() {
			var candidate ExplainedLexicalCandidate
			var indexRowID int64
			var extra []any
			if s.postgresSchema != "" {
				extra = []any{&indexRowID}
			}
			node, err := scanExplainedLexicalRow(rows, &candidate, extra...)
			if err != nil {
				return err
			}
			candidate.Node, candidate.Match = node, SearchMatchContent
			if _, duplicate := nameSeen[node.ID]; duplicate && !contentFirst {
				continue
			}
			key := candidateKey{nodeID: node.ID}
			if len(opts.SelectedBuilds) != 0 {
				key.buildID = candidate.BuildID
			}
			if _, duplicate := seenContent[key]; duplicate {
				continue
			}
			seenContent[key] = struct{}{}
			if generationID == "" {
				candidate.EvidenceKind = "content_blob"
				candidate.BlobHash = node.BlobHash
			} else {
				candidate.EvidenceKind = "rendition_segment"
			}
			content = append(content, candidate)
			if s.postgresSchema != "" {
				indexRowIDs = append(indexRowIDs, indexRowID)
			}
			if len(content) == remaining+1 {
				break
			}
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		if s.postgresSchema != "" {
			// The extra candidate detects truncation; it is never returned.
			excerpts, err := postgresContentExcerpts(ctx, queryer, textTerms, generationID, indexRowIDs[:min(len(indexRowIDs), remaining)])
			if err != nil {
				return err
			}
			for i, excerpt := range excerpts {
				content[i].setExcerpt(excerpt)
			}
		}
		if len(content) == 1 {
			content[0].Path, err = pathOf(ctx, queryer, content[0].Node.ID)
			return err
		}
		ids := make([]int64, len(content))
		for i, candidate := range content {
			ids[i] = candidate.Node.ID
		}
		paths, err := s.pathsOf(ctx, queryer, ids)
		if err != nil {
			return err
		}
		for i, path := range paths {
			content[i].Path = path
		}
		return nil
	}
	err = s.withLexicalGenerationRead(ctx, func(queryer metadataQuerier, generation LexicalGeneration) error {
		return queryContent(queryer, generation.ID)
	})
	if err != nil {
		return nil, false, err
	}
	truncated := len(content) > remaining
	if truncated {
		content = content[:remaining]
	}
	if contentFirst {
		result, namesTruncated := appendNameTail(content, nameHits, limit)
		return result, truncated || namesTruncated, nil
	}
	result := explainedNameCandidates(nameHits)
	result = append(result, content...)
	return result, truncated, nil
}

func appendNameTail(content []ExplainedLexicalCandidate, nameHits []SearchHit, limit int) ([]ExplainedLexicalCandidate, bool) {
	selected := make(map[int64]struct{}, len(content))
	for _, candidate := range content {
		selected[candidate.Node.ID] = struct{}{}
	}
	for _, candidate := range explainedNameCandidates(nameHits) {
		if _, duplicate := selected[candidate.Node.ID]; duplicate {
			continue
		}
		if len(content) == limit {
			return content, true
		}
		content = append(content, candidate)
	}
	return content, false
}

func explainedNameCandidates(hits []SearchHit) []ExplainedLexicalCandidate {
	result := make([]ExplainedLexicalCandidate, len(hits))
	for index, hit := range hits {
		result[index] = ExplainedLexicalCandidate{Node: hit.Node, Path: hit.Path,
			Match: SearchMatchName, EvidenceKind: "node_name", Excerpt: boundedExplainedSearchExcerpt(hit.Node.Name, maxExplainedSearchExcerptRunes)}
	}
	return result
}

func scanExplainedLexicalRow(row interface{ Scan(dest ...any) error }, candidate *ExplainedLexicalCandidate, extra ...any) (Node, error) {
	var node Node
	var locatorJSON, headingsJSON, providerID string
	if err := row.Scan(append([]any{&node.ID, &node.ParentID, &node.Name, &node.Kind,
		&node.CurrentVersionID, &node.BlobHash, &node.MD5, &node.Size, &node.MimeType,
		&node.Revision, &node.CreatedAt, &node.ModifiedAt, &node.TrashedAt,
		&candidate.BuildID, &candidate.SegmentID, &candidate.Excerpt, &locatorJSON, &headingsJSON, &providerID}, extra...)...); err != nil {
		return Node{}, err
	}
	if locatorJSON != "" {
		if err := json.Unmarshal([]byte(locatorJSON), &candidate.Locator); err != nil {
			return Node{}, fmt.Errorf("decoding lexical evidence locator: %w", err)
		}
	}
	if providerID == document.ImageUnderstandingProviderID {
		var headings []string
		if err := json.Unmarshal([]byte(headingsJSON), &headings); err != nil {
			return Node{}, fmt.Errorf("decoding lexical evidence headings: %w", err)
		}
		candidate.excerptPrefix = document.FormatRenditionHeadingContext(headings, "")
	}
	candidate.setExcerpt(strings.ToValidUTF8(candidate.Excerpt, ""))
	return node, nil
}

// setExcerpt bounds an excerpt, keeping room for the candidate's heading prefix.
func (c *ExplainedLexicalCandidate) setExcerpt(excerpt string) {
	limit := max(0, maxExplainedSearchExcerptRunes-utf8.RuneCountInString(c.excerptPrefix))
	c.Excerpt = c.excerptPrefix + boundedExplainedSearchExcerpt(excerpt, limit)
}

func boundedExplainedSearchExcerpt(value string, limit int) string {
	runes := []rune(value)
	if len(runes) > limit {
		match := max(slices.Index(runes, rune(1)), 0)
		start := max(0, min(match-limit/2, len(runes)-limit))
		runes = runes[start : start+limit]
	}
	runes = slices.DeleteFunc(runes, func(value rune) bool { return value == 1 || value == 2 })
	return string(runes)
}

// SearchOptions selects a filter-only page or narrows ranked search without
// changing ordinary node search ordering. TagID identifies one required
// assignment; MIMEType selects the current file version's parameter-free base
// media type; UnderNodeID or UnderPath selects
// descendants of one live directory. ModifiedSince is inclusive and
// ModifiedBefore is exclusive; both accept absolute RFC3339 timestamps.
type SearchOptions struct {
	PDFFilter           string
	pdfPredicate        compiledQueryFragment
	SourcePresent       bool
	VectorSpaceID       string
	EmbeddingDescriptor *document.EmbeddingDescriptor
	PhotoScope          *PhotoBrowseRequest
	// PhotoLexicalQuery retains the authored syntax independently of the vector filter scope.
	PhotoLexicalQuery *querypkg.Query
	photoFilter       compiledQueryFragment
	photoLexical      compiledQueryFragment
	SelectedBuilds    []SearchSelectedBuild
	TagID             string
	MIMEType          string
	UnderNodeID       int64
	UnderPath         string
	ModifiedSince     string
	ModifiedBefore    string
	ContentVersionIDs []string
}

type SearchSelectedBuild struct {
	ContentVersionID string `json:"content_version_id"`
	BuildID          string `json:"build_id"`
}

// SearchNeedsQuery reports whether the normalized options leave an empty FTS
// query without the tag or time anchor required for a bounded filter page.
func SearchNeedsQuery(query string, opts SearchOptions) bool {
	return ftsQuery(query) == "" && opts.PDFFilter == "" && opts.TagID == "" &&
		opts.ModifiedSince == "" && opts.ModifiedBefore == ""
}

// SearchCandidateIdentity identifies one current scoped head for a final
// retrieval fence without retaining any query or document text. Node changes
// such as tag edits leave its evidence valid; each evidence item states what
// it depends on.
type SearchCandidateIdentity struct {
	BuildID          string
	NodeID           int64
	ContentVersionID string
	Evidence         []SearchEvidenceIdentity
}

// SearchCoverageSnapshot is the current semantic coverage captured with the
// final candidate/evidence fence.
type SearchCoverageSnapshot struct {
	// Populated only for exact selected-build searches, in the same snapshot.
	CompleteContentVersionIDs []string
	ScopedDocuments           int
	CompleteDocuments         int
}

// SearchCandidateRevalidation returns allowed candidates and, when semantic
// authority was supplied, coverage from the same storage snapshot.
type SearchCandidateRevalidation struct {
	Candidates []RevalidatedSearchCandidate
	Coverage   *SearchCoverageSnapshot
}

// RevalidatedSearchCandidate includes the current path captured with its evidence.
type RevalidatedSearchCandidate struct {
	SearchCandidateIdentity

	Path string
}

// SearchEvidenceIdentity is the stable authority needed to prove that one
// result still cites current serving evidence. NodeName is the name a
// node_name match was read with; a rename invalidates that evidence. Each item
// names its own file version when duplicate photos contribute different signals.
type SearchEvidenceIdentity struct {
	NodeID                 int64                       `json:"node_id"`
	ContentVersionID       string                      `json:"version_id"`
	Kind                   string                      `json:"kind"`
	NodeName               string                      `json:"node_name,omitempty"`
	VectorSpaceID          string                      `json:"vector_space_id,omitempty"`
	EmbeddingSetID         string                      `json:"embedding_set_id,omitempty"`
	InputGenerationID      string                      `json:"input_generation_id,omitempty"`
	InputID                string                      `json:"input_id,omitempty"`
	InputKind              document.EmbeddingInputKind `json:"input_kind,omitempty"`
	BuildID                string                      `json:"build_id,omitempty"`
	SegmentID              string                      `json:"segment_id,omitempty"`
	BlobHash               string                      `json:"blob_hash,omitempty"`
	SourceManifestChecksum string                      `json:"source_manifest_checksum,omitempty"`
}

type searchCandidateRevalidationJSON struct {
	BuildID          string                   `json:"-"`
	NodeID           int64                    `json:"node_id"`
	ContentVersionID string                   `json:"version_id"`
	Evidence         []SearchEvidenceIdentity `json:"evidence"`
}

// RevalidateSearchCandidates retains only supplied identities that remain live,
// current, and inside the operator scope at this final check.
func (s *Store) RevalidateSearchCandidates(ctx context.Context, candidates []SearchCandidateIdentity,
	opts SearchOptions, semanticProfileFingerprint, semanticBindingID string,
) (SearchCandidateRevalidation, error) {
	if len(candidates) > document.MaxRetrievalCandidateLimit {
		return SearchCandidateRevalidation{}, errors.New("search candidate revalidation exceeds the retrieval limit")
	}
	normalized, err := s.NormalizeSearchOptions(ctx, opts)
	if err != nil {
		return SearchCandidateRevalidation{}, err
	}
	if len(candidates) == 0 && semanticProfileFingerprint == "" && semanticBindingID == "" {
		return SearchCandidateRevalidation{}, nil
	}
	payload := make([]searchCandidateRevalidationJSON, len(candidates))
	semanticSpace, semanticSource := "", ""
	hasRenditionEvidence := false
	for i, candidate := range candidates {
		if len(candidate.Evidence) == 0 || len(candidate.Evidence) > 32 {
			return SearchCandidateRevalidation{}, errors.New("search candidate evidence is invalid")
		}
		payload[i] = searchCandidateRevalidationJSON(candidate)
		if s.postgresSchema != "" {
			payload[i].Evidence = slices.Clone(candidate.Evidence)
			for j := range payload[i].Evidence {
				evidence := &payload[i].Evidence[j]
				evidence.InputID = hex.EncodeToString([]byte(evidence.InputID))
				evidence.SegmentID = hex.EncodeToString([]byte(evidence.SegmentID))
			}
		}
		for _, evidence := range candidate.Evidence {
			if evidence.NodeID <= 0 || evidence.ContentVersionID == "" {
				return SearchCandidateRevalidation{}, errors.New("search evidence document identity is incomplete")
			}
			if evidence.Kind == "rendition_segment" {
				hasRenditionEvidence = true
			}
			if evidence.Kind != "embedding" {
				continue
			}
			if evidence.VectorSpaceID == "" || evidence.SourceManifestChecksum == "" {
				return SearchCandidateRevalidation{}, errors.New("semantic search evidence authority is incomplete")
			}
			if semanticSpace == "" {
				semanticSpace, semanticSource = evidence.VectorSpaceID, evidence.SourceManifestChecksum
			}
			if semanticSpace != evidence.VectorSpaceID || semanticSource != evidence.SourceManifestChecksum {
				return SearchCandidateRevalidation{}, errors.New("semantic search evidence authority is incompatible")
			}
		}
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return SearchCandidateRevalidation{}, err
	}
	var result SearchCandidateRevalidation
	var allowedPositions []int
	err = s.withSearchOptionsTx(ctx, normalized, func(tx *sql.Tx, normalized SearchOptions) error {
		filterSQL, filterArgs := searchFilterSQL(normalized, s.postgresSchema != "", 1)
		if semanticProfileFingerprint != "" || semanticBindingID != "" {
			if semanticProfileFingerprint == "" || semanticBindingID == "" {
				return errors.New("semantic search coverage authority is incomplete")
			}
			binding, fingerprints, authorityErr := embeddingProfileBindingAuthority(ctx, tx,
				semanticProfileFingerprint, semanticBindingID)
			if authorityErr != nil {
				return authorityErr
			}
			expectedSpace := fingerprints.VectorSpace[semanticBindingID]
			if normalized.VectorSpaceID != "" {
				expectedSpace = normalized.VectorSpaceID
			}
			if semanticSpace != "" && semanticSpace != expectedSpace {
				return errors.New("semantic search evidence does not match coverage authority")
			}
			semanticSpace = expectedSpace
			if len(normalized.SelectedBuilds) != 0 {
				scoped, coverageErr := s.liveSearchScopeCount(ctx, tx, normalized)
				if coverageErr != nil {
					return coverageErr
				}
				versions, coverageErr := s.selectedSemanticCompleteVersionsTx(ctx, tx,
					semanticProfileFingerprint, semanticBindingID, binding.InputKind, semanticSpace, normalized)
				if coverageErr != nil {
					return coverageErr
				}
				result.Coverage = &SearchCoverageSnapshot{ScopedDocuments: scoped, CompleteDocuments: len(versions), CompleteContentVersionIDs: versions}
			} else {
				scoped, complete, coverageErr := s.semanticSearchCoverageTx(ctx, tx,
					semanticProfileFingerprint, semanticBindingID, binding.InputKind, semanticSpace, normalized)
				if coverageErr != nil {
					return coverageErr
				}
				result.Coverage = &SearchCoverageSnapshot{ScopedDocuments: scoped, CompleteDocuments: complete}
			}
		} else if semanticSpace != "" {
			return errors.New("semantic search evidence lacks coverage authority")
		}
		renditionEvidenceSQL := `WHEN 'rendition_segment' THEN TRUE`
		if hasRenditionEvidence {
			lexicalProjection := s.postgresSchema != ""
			if !lexicalProjection {
				if schemaErr := tx.QueryRowContext(ctx, `SELECT EXISTS(
				SELECT 1 FROM sqlite_schema WHERE type='table' AND name='rendition_lexical_heads'
			)`).Scan(&lexicalProjection); schemaErr != nil {
					return schemaErr
				}
			}
			if lexicalProjection {
				segment := searchEvidenceTextSQL(s.postgresSchema != "", "segment_id")
				if s.postgresSchema != "" {
					segment = "decode(" + segment + ",'hex')"
				}
				renditionEvidenceSQL = `WHEN 'rendition_segment' THEN NOT EXISTS (
					SELECT 1 FROM rendition_lexical_heads lh
					JOIN rendition_lexical_generation_builds gb ON gb.generation_id=lh.generation_id
					JOIN rendition_lexical_segments ls ON ls.build_id=gb.build_id
					JOIN rendition_attachments ra ON ra.build_id=ls.build_id
					JOIN rendition_heads rh ON rh.content_version_id=ra.content_version_id
					 AND rh.profile_fingerprint=ra.profile_fingerprint AND rh.attachment_id=ra.attachment_id
					WHERE lh.singleton=1 AND ra.content_version_id=source.version_id
					 AND ls.build_id=` + searchEvidenceTextSQL(s.postgresSchema != "", "build_id") + `
                     AND ls.segment_id=` + segment + `)`
			}
		}
		if semanticSource != "" {
			current, captureErr := s.vectorIndexSourceChecksumTx(ctx, tx, semanticSpace)
			if captureErr != nil {
				if errors.Is(captureErr, ErrNotFound) {
					return ErrVectorIndexSourceStale
				}
				return captureErr
			}
			if current != semanticSource {
				return ErrVectorIndexSourceStale
			}
		}
		var selectedArgs []any
		if len(normalized.SelectedBuilds) != 0 {
			selected, marshalErr := json.Marshal(normalized.SelectedBuilds)
			if marshalErr != nil {
				return marshalErr
			}
			selectedArgs = []any{string(selected)}
		}
		args := slices.Concat([]any{string(encoded)}, filterArgs, selectedArgs, normalized.photoLexical.args, []any{semanticProfileFingerprint, semanticBindingID})
		rows, queryErr := tx.QueryContext(ctx, searchCandidateRevalidationSQL(filterSQL, renditionEvidenceSQL, normalized, s.postgresSchema != "", 1+len(filterArgs), len(normalized.photoLexical.args)), args...)
		if queryErr != nil {
			return queryErr
		}
		err = func() (retErr error) {
			defer func() { retErr = errors.Join(retErr, rows.Close()) }()
			for rows.Next() {
				var position int
				if scanErr := rows.Scan(&position); scanErr != nil {
					return scanErr
				}
				allowedPositions = append(allowedPositions, position)
			}
			return rows.Err()
		}()
		if err != nil {
			return err
		}
		result.Candidates = make([]RevalidatedSearchCandidate, len(allowedPositions))
		ids := make([]int64, len(allowedPositions))
		for i, position := range allowedPositions {
			candidate := candidates[position]
			ids[i] = candidate.NodeID
			result.Candidates[i].SearchCandidateIdentity = candidate
		}
		// A single survivor needs no batch query or position mapping.
		if len(ids) == 1 {
			result.Candidates[0].Path, err = pathOf(ctx, tx, ids[0])
			return err
		}
		paths, pathErr := s.pathsOf(ctx, tx, ids)
		if pathErr != nil {
			return pathErr
		}
		for i, path := range paths {
			result.Candidates[i].Path = path
		}
		return nil
	})
	if err != nil {
		return SearchCandidateRevalidation{}, err
	}
	return result, nil
}

// Use json so unrelated NUL-bearing evidence is not decoded as PostgreSQL text.
func searchEvidenceTextSQL(postgres bool, key string) string {
	if postgres {
		return "(evidence.value::json ->> '" + key + "')"
	}
	return "json_extract(evidence.value,'$." + key + "')"
}

func searchCandidateRevalidationSQL(filterSQL, renditionEvidenceSQL string, opts SearchOptions, postgres bool, filterEnd, photoArgCount int) string {
	text := func(key string) string { return searchEvidenceTextSQL(postgres, key) }
	requested := `SELECT CAST(key AS INTEGER) AS position,
                   CAST(json_extract(value,'$.node_id') AS INTEGER) AS node_id,
                   json_extract(value,'$.version_id') AS version_id,
                   json_extract(value,'$.evidence') AS evidence
                FROM json_each($1)`
	array := func(expression string) string { return "json_each(" + expression + ")" }
	staleName := "source.current_name IS NOT " + text("node_name")
	input := text("input_id")
	selectedEvidenceSQL := ""
	selectedArgCount := 0
	if len(opts.SelectedBuilds) != 0 {
		selectedArgCount = 1
		if postgres {
			selectedEvidenceSQL = ` OR (source.version_id,COALESCE(` + text("build_id") + `,'')) NOT IN (
   SELECT value->>'content_version_id',value->>'build_id' FROM json_array_elements($` + strconv.Itoa(filterEnd+1) + `::json)) `
		} else {
			selectedEvidenceSQL = ` OR (source.version_id,COALESCE(json_extract(evidence.value,'$.build_id'),'')) NOT IN (
   SELECT json_extract(value,'$.content_version_id'),json_extract(value,'$.build_id') FROM json_each(?)) `
		}
	}
	offset := filterEnd + selectedArgCount + photoArgCount
	profile, binding := "?", "?"
	if postgres {
		requested = `SELECT ordinality-1 AS position,
                       CAST(value->>'node_id' AS BIGINT) AS node_id,
                       value->>'version_id' AS version_id, value->'evidence' AS evidence
                    FROM json_array_elements($1::json) WITH ORDINALITY AS items(value,ordinality)`
		array = func(expression string) string { return "json_array_elements(" + expression + "::json)" }
		staleName = "source.current_name IS DISTINCT FROM " + text("node_name")
		input = "decode(" + input + ",'hex')"
		profile, binding = "$"+strconv.Itoa(offset+1), "$"+strconv.Itoa(offset+2)
	}
	if opts.photoLexical.sql != "" {
		lexical := opts.photoLexical.sql
		if postgres {
			lexical = bindCompiledPostgresRead(lexical, filterEnd+selectedArgCount)
		}
		staleName += " OR source.node_id NOT IN (" + lexical + ")"
	}
	differentSourceSQL := "source.node_id<>scoped.node_id"
	if opts.CollapsesPhotoDuplicates() {
		differentSourceSQL += " AND source.blob_hash<>scoped.blob_hash"
	}
	return `WITH requested AS (` + requested + `
        ), identities AS (
			SELECT node_id,version_id FROM requested
			UNION
			SELECT CAST(` + text("node_id") + ` AS BIGINT),
			       ` + text("version_id") + `
			FROM requested,` + array("requested.evidence") + ` evidence
		), live AS (
			SELECT n.id AS node_id,cv.version_id,cv.blob_hash,n.name AS current_name
			FROM identities JOIN nodes n ON n.id=identities.node_id
			JOIN content_versions cv ON cv.node_id=n.id AND cv.version_id=n.current_version_id
			 AND cv.version_id=identities.version_id
			WHERE n.kind='file' AND n.trashed_at IS NULL ` + filterSQL + `
		), scoped AS (
			SELECT requested.*,live.blob_hash FROM requested JOIN live
			 ON live.node_id=requested.node_id AND live.version_id=requested.version_id
		)
		SELECT scoped.position FROM scoped
		WHERE NOT EXISTS (
			SELECT 1 FROM ` + array("scoped.evidence") + ` evidence
			LEFT JOIN live source ON source.node_id=CAST(` + text("node_id") + ` AS BIGINT)
			 AND source.version_id=` + text("version_id") + `
			WHERE source.node_id IS NULL OR (` + differentSourceSQL + `)` + selectedEvidenceSQL + ` OR CASE ` + text("kind") + `
			WHEN 'node_name' THEN ` + staleName + `
			WHEN 'content_blob' THEN NOT (
				COALESCE(` + text("blob_hash") + `,'')<>'' AND
				` + text("blob_hash") + `=source.blob_hash)
			` + renditionEvidenceSQL + `
			WHEN 'embedding' THEN NOT EXISTS (
				SELECT 1 FROM embedding_heads eh
				JOIN embedding_sets es ON es.embedding_set_id=eh.embedding_set_id
				 AND es.content_version_id=eh.content_version_id AND es.binding_id=eh.binding_id
				 AND es.input_kind=eh.input_kind AND es.vector_space_id=eh.vector_space_id
				 AND es.profile_fingerprint=eh.profile_fingerprint
				JOIN embedding_vector_rows evr ON evr.vector_set_id=es.vector_set_id
				JOIN embedding_generation_inputs egi ON egi.generation_id=es.input_generation_id
				 AND egi.input_id=evr.input_id AND egi.rendered_checksum=evr.checksum
				JOIN embedding_input_generations eig ON eig.generation_id=es.input_generation_id
				WHERE eh.content_version_id=source.version_id
				 AND eh.vector_space_id=` + text("vector_space_id") + `
				 AND eh.embedding_set_id=` + text("embedding_set_id") + `
				 AND eh.input_kind=` + text("input_kind") + `
				 AND es.profile_fingerprint=` + profile + ` AND es.binding_id=` + binding + `
				 AND es.input_generation_id=` + text("input_generation_id") + `
				 AND (COALESCE(` + text("build_id") + `,'')='' OR EXISTS (
				  SELECT 1 FROM rendition_attachments selected_ra
				  WHERE selected_ra.attachment_id=eig.attachment_id
				   AND selected_ra.build_id=` + text("build_id") + `))
				 AND evr.input_id=` + input + `
				 AND (es.input_kind='original_file' OR (es.input_kind='image' AND ` + currentImageEmbeddingSQL("es.content_version_id", "eig.evidence_fingerprint") + `) OR (es.input_kind='rendition_chunk' AND ` + currentRenditionChunkAuthoritySQL + `)))
			ELSE TRUE END
		) ORDER BY scoped.position`
}

// SemanticSearchCandidate is one vector neighbor reduced to a current,
// scope-eligible document with bounded original-file text when available.
// Retrieval resolves rendition-chunk text from the exact retained input.
type SemanticSearchCandidate struct {
	BlobHash          string
	modifiedAt        string
	VaultID           string
	NodeID            int64
	NodeRevision      int64
	ContentVersionID  string
	Path              string
	VectorSpaceID     string
	EmbeddingSetID    string
	InputGenerationID string
	InputID           string
	InputKind         document.EmbeddingInputKind
	Score             float64
	Excerpt           string
	MediaEvidence     SearchMediaEvidence
}

// SemanticSearchResolution binds ranked candidates to the
// current-head snapshot after query embedding and vector search complete.
type SemanticSearchResolution struct {
	SourceManifestChecksum string
	Candidates             []SemanticSearchCandidate
	Truncated              bool
	// NextNeighbor resumes an unfinished row, including index zero, or equals the neighbor count when exhausted.
	NextNeighbor int
}

// SemanticSearchAuthority pins the exact persisted vector-space descriptor and
// one published index generation for a query. WholeSpace permits searching the
// entire generation; otherwise ANNRows limits scoring to the source-fenced scope.
// Opened reads the leased generation.
type SemanticSearchAuthority struct {
	VectorSpace     EmbeddingVectorSpaceRecord
	Opened          *VectorIndexView
	Lease           VectorIndexReaderLease
	InputKind       document.EmbeddingInputKind
	BindingRequired bool
	ANNRows         []vectorindex.RowIdentity
	WholeSpace      bool
}

// AcquireSemanticSearchAuthority resolves the query contract from durable E1
// authority, never from a runtime default, and leases one exact active index.
func (s *Store) AcquireSemanticSearchAuthority(ctx context.Context, profileFingerprint,
	bindingID, owner string, at time.Time, duration time.Duration, opts SearchOptions,
) (SemanticSearchAuthority, error) {
	return s.acquireSemanticSearchAuthority(ctx, profileFingerprint, bindingID, owner, at, duration, opts, nil)
}

func (s *Store) acquireSemanticSearchAuthority(ctx context.Context, profileFingerprint,
	bindingID, owner string, at time.Time, duration time.Duration, opts SearchOptions, similar *similarSourceCapture,
) (SemanticSearchAuthority, error) {
	normalized, err := s.NormalizeSearchOptions(ctx, opts)
	if err != nil {
		return SemanticSearchAuthority{}, err
	}
	if available, err := s.VectorIndexAvailable(ctx); err != nil {
		return SemanticSearchAuthority{}, err
	} else if !available {
		return SemanticSearchAuthority{}, ErrVectorIndexBackendUnavailable
	}
	binding, fingerprints, err := embeddingProfileBindingAuthority(ctx, s.db, profileFingerprint, bindingID)
	if errors.Is(err, ErrNotFound) && fingerprints.Profile == "" {
		// A configured profile can be searched before processing persists it.
		return SemanticSearchAuthority{}, ErrVectorIndexUnavailable
	}
	if err != nil {
		return SemanticSearchAuthority{}, err
	}
	vectorSpaceID := fingerprints.VectorSpace[bindingID]
	if normalized.VectorSpaceID != "" {
		vectorSpaceID = normalized.VectorSpaceID
	}
	if similar != nil {
		err := s.withReadTx(ctx, func(tx *sql.Tx) error {
			return similar.load(ctx, s, tx, profileFingerprint, bindingID, binding.InputKind, vectorSpaceID, normalized)
		})
		if err != nil {
			return SemanticSearchAuthority{}, err
		}
	}
	space, err := loadVectorSpaceTx(ctx, s.db, vectorSpaceID)
	if errors.Is(err, ErrNotFound) {
		return SemanticSearchAuthority{}, ErrVectorIndexUnavailable
	}
	if err != nil {
		return SemanticSearchAuthority{}, err
	}
	if space.ID != vectorSpaceID || (space.ContractVersion == EmbeddingVectorSpaceContractV1 && space.DescriptorFingerprint != binding.Descriptor.Fingerprint) ||
		space.CompatibilityID != binding.CompatibilityID || space.Dimensions != binding.Dimensions ||
		space.Metric != binding.Metric || space.Normalization != binding.Normalization ||
		space.ScalarEncoding != binding.ScalarEncoding || space.DocumentFormatter != binding.DocumentFormatter ||
		space.QueryFormatter != binding.QueryFormatter || space.ModelInputFingerprint != binding.ModelInput.Fingerprint {
		return SemanticSearchAuthority{}, errors.New("semantic search vector space does not match profile binding authority")
	}
	lease, err := s.AcquireVectorIndexGeneration(ctx, vectorSpaceID, owner, at, duration)
	if errors.Is(err, ErrNotFound) {
		return SemanticSearchAuthority{}, ErrVectorIndexUnavailable
	}
	if err != nil {
		return SemanticSearchAuthority{}, err
	}
	release := func() {
		_ = s.ReleaseVectorIndexGeneration(context.WithoutCancel(ctx), lease.ID, lease.FencingToken, at)
	}
	opened, err := s.OpenVectorIndexView(ctx, lease.Generation)
	if err != nil {
		release()
		return SemanticSearchAuthority{}, err
	}
	current, annRows, wholeSpace, err := s.semanticSearchAuthorityFence(ctx,
		profileFingerprint, bindingID, binding.InputKind, vectorSpaceID, normalized, similar)
	if err != nil || current != lease.Generation.SourceManifestChecksum {
		release()
		if err != nil {
			return SemanticSearchAuthority{}, err
		}
		return SemanticSearchAuthority{}, ErrVectorIndexSourceStale
	}
	if normalized.EmbeddingDescriptor != nil {
		descriptor := *normalized.EmbeddingDescriptor
		if descriptor.Fingerprint != binding.Descriptor.Fingerprint || !sameEmbeddingVectorSemantics(space.Descriptor, descriptor) {
			release()
			return SemanticSearchAuthority{}, errors.New("query runtime differs from profile")
		}
		space.Descriptor = descriptor
	}
	return SemanticSearchAuthority{VectorSpace: space, Opened: opened, Lease: lease, InputKind: binding.InputKind,
		BindingRequired: binding.Activation == document.EmbeddingRequired,
		ANNRows:         annRows, WholeSpace: wholeSpace}, nil
}

func (s *Store) semanticSearchAuthorityFence(ctx context.Context, profileFingerprint, bindingID string,
	inputKind document.EmbeddingInputKind, vectorSpaceID string, opts SearchOptions, similar *similarSourceCapture,
) (source string, annRows []vectorindex.RowIdentity, wholeSpace bool, retErr error) {
	err := s.withSearchOptionsTx(ctx, opts, func(tx *sql.Tx, opts SearchOptions) error {
		var err error
		if similar != nil {
			if err := similar.load(ctx, s, tx, profileFingerprint, bindingID, inputKind, vectorSpaceID, opts); err != nil {
				return err
			}
		}
		source, err = s.vectorIndexSourceChecksumTx(ctx, tx, vectorSpaceID)
		if err != nil {
			return err
		}
		annRows, wholeSpace, err = s.semanticANNRowsForSourceTx(ctx, tx, profileFingerprint, bindingID, inputKind, vectorSpaceID, opts)
		return err
	})
	return source, annRows, wholeSpace, err
}

func (s *Store) semanticANNRowsForSourceTx(ctx context.Context, tx metadataQuerier, profile, binding string,
	kind document.EmbeddingInputKind, space string, opts SearchOptions,
) ([]vectorindex.RowIdentity, bool, error) {
	filterSQL, _ := semanticSearchFilterSQL(opts, s.postgresSchema != "", 0)
	if filterSQL == "" && !opts.CollapsesPhotoDuplicates() {
		return nil, true, nil
	}
	rows, err := s.semanticANNRowsTx(ctx, tx, profile, binding, kind, space, opts)
	return rows, false, err
}

// SelectedSemanticRowsAvailable checks the same exact profile/build row
// allowlist used for ANN scoring, before a selected-media query needs egress.
func (s *Store) SelectedSemanticRowsAvailable(ctx context.Context, profile, binding string, opts SearchOptions) (bool, error) {
	if len(opts.SelectedBuilds) == 0 {
		return false, ErrInvalidProcessingSourceFence
	}
	if err := validateCatalogSHA256(profile, "embedding processing profile fingerprint"); err != nil {
		return false, err
	}
	if err := validateEmbeddingCatalogText(binding, "embedding binding ID"); err != nil {
		return false, err
	}
	normalized, err := s.NormalizeSearchOptions(ctx, opts)
	if err != nil {
		return false, err
	}
	available := false
	err = s.withSearchOptionsTx(ctx, normalized, func(tx *sql.Tx, scope SearchOptions) error {
		selected, fingerprints, err := embeddingProfileBindingAuthority(ctx, tx, profile, binding)
		if errors.Is(err, ErrNotFound) && fingerprints.Profile == "" {
			return nil
		} else if err != nil {
			return err
		}
		space := scope.VectorSpaceID
		if space == "" {
			space = fingerprints.VectorSpace[binding]
		}
		return s.scanSemanticRowsLimit(ctx, tx, profile, binding, selected.InputKind, space,
			scope, nil, len(scope.ContentVersionIDs) != 0, false, true,
			func(semanticEligibilityKey, int64, string) { available = true })
	})
	return available, err
}

// semanticANNRowsTx reads eligible rows in the requested scope for SearchRows.
// This allowlist excludes other bindings, trashed, non-current,
// out-of-scope, and non-representative rows before scoring.
func (s *Store) semanticANNRowsTx(ctx context.Context, tx metadataQuerier, profileFingerprint, bindingID string,
	inputKind document.EmbeddingInputKind, vectorSpaceID string, opts SearchOptions,
) ([]vectorindex.RowIdentity, error) {
	annRows := make([]vectorindex.RowIdentity, 0)
	var lastHash string
	var representative int64
	err := s.scanSemanticRows(ctx, tx, profileFingerprint, bindingID, inputKind, vectorSpaceID,
		opts, nil, len(opts.ContentVersionIDs) != 0, opts.CollapsesPhotoDuplicates(), func(key semanticEligibilityKey, nodeID int64, hash string) {
			if opts.CollapsesPhotoDuplicates() {
				if hash != lastHash {
					lastHash, representative = hash, nodeID
				}
				if nodeID != representative {
					return
				}
			}
			annRows = append(annRows, vectorindex.RowIdentity{SetID: key.VectorSetID, InputKey: key.InputID, InputChecksum: key.InputChecksum})
		})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(annRows, vectorindex.CompareIdentity)
	uniqueRows := slices.Compact(annRows)
	annRows = make([]vectorindex.RowIdentity, len(uniqueRows))
	copy(annRows, uniqueRows)
	return annRows, nil
}

// LiveSearchScopeExists reports whether normalized search filters match a live file.
func (s *Store) LiveSearchScopeExists(ctx context.Context, opts SearchOptions) (bool, error) {
	scopeSQL, args := liveSearchScopeSQL(searchFilterSQL(opts, s.postgresSchema != "", 0))
	var exists bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 `+scopeSQL+` LIMIT 1)`, args...).Scan(&exists)
	return exists, err
}

func (s *Store) liveSearchScopeCount(ctx context.Context, q metadataQuerier, opts SearchOptions) (int, error) {
	scopeSQL, args := liveSearchScopeSQL(searchFilterSQL(opts, s.postgresSchema != "", 0))
	var count int
	err := q.QueryRowContext(ctx, `SELECT COUNT(*) `+scopeSQL, args...).Scan(&count)
	return count, err
}

func liveSearchScopeSQL(filterSQL string, filterArgs []any) (string, []any) {
	return `FROM ` + nodeFrom + `
		WHERE n.kind='file' AND n.trashed_at IS NULL AND cv.version_id IS NOT NULL ` + filterSQL, filterArgs
}

// currentEmbeddingHeadsSQL keeps coverage and semantic retrieval on the same
// current-source, binding and rendition authority.
func currentEmbeddingHeadsSQL() string {
	return `FROM ` + nodeFrom + `
		JOIN embedding_heads eh ON eh.content_version_id=cv.version_id
		JOIN embedding_sets es ON es.embedding_set_id=eh.embedding_set_id
		 AND es.content_version_id=eh.content_version_id AND es.binding_id=eh.binding_id
		 AND es.input_kind=eh.input_kind AND es.vector_space_id=eh.vector_space_id
		 AND es.profile_fingerprint=eh.profile_fingerprint
		JOIN embedding_input_generations eig ON eig.generation_id=es.input_generation_id
		WHERE n.kind='file' AND n.trashed_at IS NULL
		  AND (es.input_kind='original_file' OR (es.input_kind='image' AND ` + currentImageEmbeddingSQL("es.content_version_id", "eig.evidence_fingerprint") + `) OR (es.input_kind='rendition_chunk' AND ` + currentRenditionChunkAuthoritySQL + `))`
}

// semanticSearchFilterSQL fences retained embedding inputs to exact selected
// builds before ANN scoring and candidate reduction. It deliberately retains
// the ordinary profile/binding/current-rendition predicates.
func semanticSearchFilterSQL(opts SearchOptions, postgres bool, offset int) (string, []any) {
	selected := opts.SelectedBuilds
	opts.SelectedBuilds = nil
	filter, args := searchFilterSQL(opts, postgres, offset)
	if len(selected) == 0 {
		return filter, args
	}
	encoded, err := json.Marshal(selected)
	if err != nil {
		panic(err)
	}
	param := "?"
	if postgres {
		param = "$" + strconv.Itoa(offset+len(args)+1)
	}
	if postgres {
		filter += ` AND es.input_kind='rendition_chunk' AND (es.content_version_id,eig.attachment_id) IN (
  SELECT selected.value->>'content_version_id',selected_ra.attachment_id
  FROM json_array_elements(` + param + `::json) AS selected(value) JOIN rendition_attachments selected_ra
   ON selected_ra.build_id=selected.value->>'build_id'
   AND selected_ra.content_version_id=selected.value->>'content_version_id')`
	} else {
		filter += ` AND es.input_kind='rendition_chunk' AND (es.content_version_id,eig.attachment_id) IN (
  SELECT json_extract(selected.value,'$.content_version_id'),selected_ra.attachment_id
  FROM json_each(` + param + `) selected JOIN rendition_attachments selected_ra
   ON selected_ra.build_id=json_extract(selected.value,'$.build_id')
   AND selected_ra.content_version_id=json_extract(selected.value,'$.content_version_id'))`
	}
	return filter, append(args, string(encoded))
}

func (s *Store) selectedSemanticCompleteVersionsTx(ctx context.Context, tx metadataQuerier, profileFingerprint, bindingID string,
	inputKind document.EmbeddingInputKind, vectorSpaceID string, opts SearchOptions,
) (_ []string, retErr error) {
	postgres := s.postgresSchema != ""
	encoded, err := json.Marshal(opts.SelectedBuilds)
	if err != nil {
		return nil, err
	}
	scope := opts
	scope.SelectedBuilds = nil
	filterSQL, filterArgs := searchFilterSQL(scope, postgres, 5)
	// A content version is complete only when every selected build for that
	// version matches the same build and has a current chunk embedding head.
	selectedCTE := `WITH selected_builds AS MATERIALIZED (
  SELECT json_extract(value,'$.content_version_id') AS version_id,
   MIN(json_extract(value,'$.build_id')) AS build_id
  FROM json_each($1)
  GROUP BY version_id
  HAVING MIN(json_extract(value,'$.build_id'))=MAX(json_extract(value,'$.build_id'))
 ) `
	if postgres {
		selectedCTE = `WITH selected_builds AS MATERIALIZED (
  SELECT value->>'content_version_id' AS version_id,
   MIN(value->>'build_id') AS build_id
  FROM json_array_elements($1::json)
  GROUP BY value->>'content_version_id'
  HAVING MIN(value->>'build_id')=MAX(value->>'build_id')
 ) `
	}
	args := slices.Concat([]any{string(encoded), profileFingerprint, bindingID, inputKind, vectorSpaceID}, filterArgs)
	rows, err := tx.QueryContext(ctx, selectedCTE+`SELECT DISTINCT cv.version_id
  FROM selected_builds selected
  JOIN content_versions cv ON cv.version_id=selected.version_id
  JOIN nodes n ON n.id=cv.node_id AND n.current_version_id=cv.version_id
  JOIN rendition_attachments selected_ra
   ON selected_ra.content_version_id=selected.version_id AND selected_ra.build_id=selected.build_id
  JOIN embedding_heads eh ON eh.content_version_id=cv.version_id
  JOIN embedding_sets es ON es.embedding_set_id=eh.embedding_set_id
   AND es.content_version_id=eh.content_version_id AND es.binding_id=eh.binding_id
   AND es.input_kind=eh.input_kind AND es.vector_space_id=eh.vector_space_id
   AND es.profile_fingerprint=eh.profile_fingerprint
  JOIN embedding_input_generations eig ON eig.generation_id=es.input_generation_id
   AND eig.attachment_id=selected_ra.attachment_id
  WHERE n.kind='file' AND n.trashed_at IS NULL
   AND eh.profile_fingerprint=$2 AND eh.binding_id=$3 AND eh.input_kind=$4 AND eh.vector_space_id=$5
   AND es.input_kind='rendition_chunk' AND `+currentRenditionChunkAuthoritySQL+` `+filterSQL+`
  ORDER BY cv.version_id`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { retErr = errors.Join(retErr, rows.Close()) }()
	result := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		result = append(result, id)
	}
	return result, rows.Err()
}

func (s *Store) semanticSearchCoverageTx(ctx context.Context, tx metadataQuerier, profileFingerprint, bindingID string,
	inputKind document.EmbeddingInputKind, vectorSpaceID string, opts SearchOptions,
) (required, complete int, retErr error) {
	var err error
	if opts.PhotoScope != nil && inputKind == document.EmbeddingInputImage {
		required, err = s.photoSearchScopeCountTx(ctx, tx, opts)
	} else {
		required, err = s.liveSearchScopeCount(ctx, tx, opts)
	}
	if err != nil {
		return 0, 0, err
	}
	filterSQL, filterArgs := searchFilterSQL(opts, s.postgresSchema != "", 4)
	args := []any{profileFingerprint, bindingID, inputKind, vectorSpaceID}
	args = append(args, filterArgs...)
	err = tx.QueryRowContext(ctx, `SELECT COUNT(DISTINCT n.id) `+currentEmbeddingHeadsSQL()+`
		AND eh.profile_fingerprint=$1 AND eh.binding_id=$2 AND eh.input_kind=$3 AND eh.vector_space_id=$4 `+filterSQL,
		args...).Scan(&complete)
	return required, complete, err
}

func (s *Store) photoSearchScopeCountTx(ctx context.Context, tx metadataQuerier, opts SearchOptions) (int, error) {
	scopeSQL, args := liveSearchScopeSQL(searchFilterSQL(opts, s.postgresSchema != "", 0))
	quality, err := document.CurrentPhotoQualityFingerprints()
	if err != nil {
		return 0, err
	}
	args = append(args, quality.GridRecipe)
	var count int
	err = tx.QueryRowContext(ctx, `SELECT COUNT(*) `+scopeSQL+`
		AND EXISTS (SELECT 1 FROM photo_files f JOIN photo_assets a ON a.display_file_id=f.file_id WHERE f.node_id=n.id AND a.kind='photo' AND a.hidden_at IS NULL)
		AND NOT EXISTS (SELECT 1 FROM visual_preview_generations g WHERE g.content_version_id=n.current_version_id AND g.recipe_fingerprint=`+fmt.Sprintf("$%d", len(args))+` AND g.state IN ('unsupported','failed'))`, args...).Scan(&count)
	return count, err
}

// PhotoSearchScopeCount counts the indexable photos in a search scope, even
// before a vector index exists.
func (s *Store) PhotoSearchScopeCount(ctx context.Context, opts SearchOptions) (int, error) {
	normalized, err := s.NormalizeSearchOptions(ctx, opts)
	if err != nil {
		return 0, err
	}
	var count int
	err = s.withSearchOptionsTx(ctx, normalized, func(tx *sql.Tx, normalized SearchOptions) error {
		var err error
		count, err = s.photoSearchScopeCountTx(ctx, tx, normalized)
		return err
	})
	return count, err
}

// ResolveSemanticCandidates applies current-version, live-head, and operator
// scope fencing before reducing ordered vector rows to bounded documents.
func (s *Store) ResolveSemanticCandidates(ctx context.Context, profileFingerprint, bindingID string,
	inputKind document.EmbeddingInputKind, vectorSpaceID, expectedSourceManifest string,
	neighbors []vectorindex.Neighbor, limit int, opts SearchOptions, excludedNodes map[int64]struct{},
) (_ SemanticSearchResolution, retErr error) {
	if err := validateCatalogSHA256(vectorSpaceID, "semantic search vector-space ID"); err != nil {
		return SemanticSearchResolution{}, err
	}
	if err := validateCatalogSHA256(expectedSourceManifest, "semantic search source manifest"); err != nil {
		return SemanticSearchResolution{}, err
	}
	if limit < 1 || limit > document.MaxRetrievalCandidateLimit {
		return SemanticSearchResolution{}, fmt.Errorf("semantic search limit must be between 1 and %d", document.MaxRetrievalCandidateLimit)
	}
	normalized, err := s.NormalizeSearchOptions(ctx, opts)
	if err != nil {
		return SemanticSearchResolution{}, err
	}
	var result SemanticSearchResolution
	err = s.withSearchOptionsTx(ctx, normalized, func(tx *sql.Tx, normalized SearchOptions) error {
		current, captureErr := s.vectorIndexSourceChecksumTx(ctx, tx, vectorSpaceID)
		if captureErr != nil {
			if errors.Is(captureErr, ErrNotFound) {
				return ErrVectorIndexSourceStale
			}
			return captureErr
		}
		if current != expectedSourceManifest {
			return ErrVectorIndexSourceStale
		}
		result.SourceManifestChecksum = current
		return s.semanticCandidatesTx(ctx, tx, profileFingerprint, bindingID, inputKind, vectorSpaceID, neighbors, limit, normalized, excludedNodes, &result)
	})
	if err != nil {
		return SemanticSearchResolution{}, err
	}
	return result, nil
}

func (s *Store) semanticCandidatesTx(ctx context.Context, tx metadataQuerier, profileFingerprint, bindingID string,
	inputKind document.EmbeddingInputKind, vectorSpaceID string, neighbors []vectorindex.Neighbor, limit int,
	normalized SearchOptions, excludedNodes map[int64]struct{}, result *SemanticSearchResolution,
) error {
	var err error
	eligible := make(map[semanticEligibilityKey][]SemanticSearchCandidate)
	representatives := make(map[string]int64)
	prefix, walked := min(limit+1, len(neighbors)), 0
	for {
		members, err := s.loadSemanticMemberships(ctx, tx, profileFingerprint, bindingID, inputKind, vectorSpaceID,
			normalized, semanticNeighborKeys(neighbors[walked:prefix]))
		if err != nil {
			return err
		}
		if normalized.CollapsesPhotoDuplicates() {
			hashes := []string{}
			for _, entries := range members {
				for _, entry := range entries {
					if _, seen := representatives[entry.BlobHash]; !seen {
						representatives[entry.BlobHash] = 0
						hashes = append(hashes, entry.BlobHash)
					}
				}
			}
			err := s.scanSemanticRows(ctx, tx, profileFingerprint, bindingID, inputKind, vectorSpaceID,
				normalized, hashes, false, true, func(_ semanticEligibilityKey, nodeID int64, hash string) {
					if representatives[hash] == 0 {
						representatives[hash] = nodeID
					}
				})
			if err != nil {
				return err
			}
		}
		for key, entries := range members {
			if normalized.CollapsesPhotoDuplicates() {
				entries = slices.DeleteFunc(entries, func(entry SemanticSearchCandidate) bool {
					return entry.NodeID != representatives[entry.BlobHash]
				})
			}
			eligible[key] = entries
		}
		result.Candidates, result.Truncated, result.NextNeighbor = reduceSemanticCandidates(s.vaultID, vectorSpaceID,
			neighbors[:prefix], limit, eligible, excludedNodes)
		if result.Truncated || prefix == len(neighbors) {
			break
		}
		walked, prefix = prefix, min(prefix*2, len(neighbors))
	}
	for index := range result.Candidates {
		candidate := &result.Candidates[index]
		candidate.Path, err = pathOf(ctx, tx, candidate.NodeID)
		if err != nil {
			return err
		}
		if candidate.InputKind == document.EmbeddingInputOriginalFile {
			candidate.Excerpt, err = s.searchExcerptByVersionTx(ctx, tx, candidate.ContentVersionID)
			if err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Store) searchExcerptSQL() string {
	if s.postgresSchema != "" {
		prefix := "substring(text,1,CAST($1 AS INTEGER)*4)"
		return "substring(" + prefix + ",1,CASE WHEN position('\\x00'::bytea in " + prefix + ")>0 THEN position('\\x00'::bytea in " + prefix + ")-1 ELSE length(" + prefix + ") END)"
	}
	return "substr(text,1,$1)"
}

func (s *Store) searchExcerptByVersionTx(ctx context.Context, queryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}, versionID string) (string, error) {
	var excerpt string
	err := queryer.QueryRowContext(ctx, `SELECT `+s.searchExcerptSQL()+` FROM extracted_text
		WHERE status='ok' AND blob_hash=(SELECT blob_hash FROM content_versions WHERE version_id=$2 LIMIT 1)
		ORDER BY extractor LIMIT 1`, maxExplainedSearchExcerptRunes, versionID).Scan(&excerpt)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if s.postgresSchema != "" {
		// SQLite's substr limits runes before match-marker handling.
		count := 0
		for offset := range excerpt {
			if count == maxExplainedSearchExcerptRunes {
				excerpt = excerpt[:offset]
				break
			}
			count++
		}
	}
	return boundedExplainedSearchExcerpt(excerpt, maxExplainedSearchExcerptRunes), nil
}

type semanticEligibilityKey struct {
	VectorSetID   string `json:"VectorSetID"`
	InputID       string `json:"InputID"`
	InputChecksum string `json:"InputChecksum"`
}

// semanticNeighborKeys preserves the unique row identities returned by vector search.
func semanticNeighborKeys(neighbors []vectorindex.Neighbor) []semanticEligibilityKey {
	keys := make([]semanticEligibilityKey, len(neighbors))
	for i, neighbor := range neighbors {
		keys[i] = semanticEligibilityKey{neighbor.SetID, neighbor.InputKey, neighbor.InputChecksum}
	}
	return keys
}

// semanticMembershipSQL shares current-source and input authority across keyed
// candidate loads and streaming row scans. The caller chooses the driving index.
func semanticMembershipSQL(driver string, offset int) string {
	parameters := strings.Split(numberedPlaceholders(4, offset), ",")
	return driver + `
 JOIN content_versions cv ON cv.version_id=es.content_version_id
 JOIN nodes n ON n.id=cv.node_id
 JOIN embedding_heads eh ON eh.content_version_id=es.content_version_id
  AND eh.binding_id=es.binding_id AND eh.input_kind=es.input_kind
  AND eh.embedding_set_id=es.embedding_set_id AND eh.vector_space_id=es.vector_space_id
  AND eh.profile_fingerprint=es.profile_fingerprint
 JOIN embedding_vector_rows evr ON evr.vector_set_id=es.vector_set_id
 JOIN embedding_generation_inputs egi ON egi.generation_id=es.input_generation_id
  AND egi.input_id=evr.input_id AND egi.rendered_checksum=evr.checksum
 JOIN embedding_input_generations eig ON eig.generation_id=es.input_generation_id
 LEFT JOIN rendition_attachments ra ON ra.attachment_id=eig.attachment_id
  AND ra.content_version_id=es.content_version_id AND ra.profile_fingerprint=es.profile_fingerprint
 LEFT JOIN blobs evidence_blob ON evidence_blob.hash=eig.evidence_fingerprint
 WHERE es.vector_space_id=` + parameters[0] + `
  AND es.profile_fingerprint=` + parameters[1] + ` AND es.binding_id=` + parameters[2] + ` AND es.input_kind=` + parameters[3] + `
  AND n.current_version_id=es.content_version_id AND n.trashed_at IS NULL
  AND (es.input_kind='original_file' OR (es.input_kind='image' AND ` + currentImageEmbeddingSQL("es.content_version_id", "eig.evidence_fingerprint") + `) OR (es.input_kind='rendition_chunk' AND ` + currentRenditionChunkAuthoritySQL + `))
 `
}

// scanSemanticRows reads the whole space when blobHashes is nil, else only
// rows whose current content has one of those hashes.
func (s *Store) scanSemanticRows(ctx context.Context, tx metadataQuerier, profile, binding string,
	kind document.EmbeddingInputKind, space string, opts SearchOptions,
	blobHashes []string, versionFence, representativeOrder bool, visit func(semanticEligibilityKey, int64, string),
) error {
	return s.scanSemanticRowsLimit(ctx, tx, profile, binding, kind, space, opts, blobHashes, versionFence, representativeOrder, false, visit)
}

func (s *Store) scanSemanticRowsLimit(ctx context.Context, tx metadataQuerier, profile, binding string,
	kind document.EmbeddingInputKind, space string, opts SearchOptions,
	blobHashes []string, versionFence, representativeOrder, firstOnly bool, visit func(semanticEligibilityKey, int64, string),
) (retErr error) {
	postgres := s.postgresSchema != ""
	driver := `FROM embedding_sets es`
	filterSQL, filterArgs := semanticSearchFilterSQL(opts, postgres, 4)
	prefix := ""
	var args []any
	if blobHashes != nil {
		encoded, err := json.Marshal(blobHashes)
		if err != nil {
			return err
		}
		args = append(args, string(encoded))
		driver = `FROM json_each($1) k CROSS JOIN content_versions cv_key INDEXED BY content_versions_blob ON cv_key.blob_hash=k.value
   CROSS JOIN embedding_sets es ON es.content_version_id=cv_key.version_id`
		if postgres {
			driver = `FROM jsonb_array_elements_text($1::jsonb) AS k(value)
            JOIN content_versions cv_key ON cv_key.blob_hash=k.value
            JOIN embedding_sets es ON es.content_version_id=cv_key.version_id`
		}
		filterSQL, filterArgs = semanticSearchFilterSQL(opts, postgres, 5)
	} else if len(opts.SelectedBuilds) != 0 {
		encoded, err := json.Marshal(opts.SelectedBuilds)
		if err != nil {
			return err
		}
		args = append(args, string(encoded))
		join := "CROSS JOIN"
		index := " INDEXED BY embedding_sets_content_version"
		prefix = `WITH scoped_versions AS MATERIALIZED (
   SELECT DISTINCT json_extract(value,'$.content_version_id') AS version_id FROM json_each($1)) `
		if postgres {
			join, index = "JOIN", ""
			prefix = `WITH scoped_versions AS MATERIALIZED (
   SELECT DISTINCT value->>'content_version_id' AS version_id FROM json_array_elements($1::json)) `
		}
		driver = `FROM scoped_versions scope ` + join + ` embedding_sets es` + index + `
   ON es.content_version_id=scope.version_id`
		filterSQL, filterArgs = semanticSearchFilterSQL(opts, postgres, 5)
	} else if versionFence {
		filterSQL, filterArgs = semanticSearchFilterSQL(opts, postgres, 0)
		join := "CROSS JOIN"
		index := " INDEXED BY embedding_sets_content_version"
		if postgres {
			join, index = "JOIN", ""
		}
		// Explicit version fences are bounded to 4096 IDs. Other filters keep
		// the embedding scan so unembedded files do not drive their cost.
		prefix = `WITH scoped_versions AS MATERIALIZED (
   SELECT cv.version_id FROM content_versions cv
   ` + join + ` nodes n ON n.id=cv.node_id WHERE 1=1 ` + filterSQL + `) `
		driver = `FROM scoped_versions scope ` + join + ` embedding_sets es` + index + `
   ON es.content_version_id=scope.version_id`
		args = append(args, filterArgs...)
		filterSQL, filterArgs = "", nil
	}
	offset := len(args)
	args = append(args, space, profile, binding, kind)
	args = append(args, filterArgs...)
	order := ""
	if representativeOrder {
		order = " ORDER BY cv.blob_hash," + DuplicateRepresentativeOrder
	}
	if firstOnly {
		order += " LIMIT 1"
	}
	rows, err := tx.QueryContext(ctx, prefix+`SELECT evr.vector_set_id,evr.input_id,evr.checksum,n.id AS node_id,cv.blob_hash `+
		semanticMembershipSQL(driver, offset)+filterSQL+order, args...)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, rows.Close()) }()
	for rows.Next() {
		var key semanticEligibilityKey
		var nodeID int64
		var hash string
		if err := rows.Scan(&key.VectorSetID, &key.InputID, &key.InputChecksum, &nodeID, &hash); err != nil {
			return err
		}
		visit(key, nodeID, hash)
	}
	return rows.Err()
}

func (s *Store) loadSemanticMemberships(ctx context.Context, tx metadataQuerier, profileFingerprint, bindingID string,
	inputKind document.EmbeddingInputKind, vectorSpaceID string, opts SearchOptions, keys []semanticEligibilityKey,
) (_ map[semanticEligibilityKey][]SemanticSearchCandidate, retErr error) {
	postgres := s.postgresSchema != ""
	if postgres {
		keys = slices.Clone(keys)
		for i := range keys {
			keys[i].InputID = hex.EncodeToString([]byte(keys[i].InputID))
		}
	}
	encoded, err := json.Marshal(keys)
	if err != nil {
		return nil, err
	}
	filterSQL, filterArgs := semanticSearchFilterSQL(opts, postgres, 5)
	dialect := metadataJSONDialect{postgres}
	driver := `FROM json_each($1) k CROSS JOIN embedding_sets es INDEXED BY embedding_sets_vector_set ON es.vector_set_id=json_extract(k.value,'$.VectorSetID')`
	inputSQL := dialect.text("k.value", "InputID")
	if postgres {
		driver = `FROM json_array_elements($1::json) AS k(value) JOIN embedding_sets es ON es.vector_set_id=k.value->>'VectorSetID'`
		inputSQL = `decode(k.value->>'InputID','hex')`
	}
	args := append([]any{string(encoded), vectorSpaceID, profileFingerprint, bindingID, inputKind}, filterArgs...)
	rows, err := tx.QueryContext(ctx, `SELECT n.id,n.revision,n.current_version_id,
			es.embedding_set_id,es.input_generation_id,es.input_kind,
			evr.vector_set_id,evr.input_id,evr.checksum,
			COALESCE(ra.build_id,''),COALESCE(eig.generation_blob_hash,''),
			eig.generation_encoded_size,eig.generation_checksum,eig.evidence_fingerprint,
			COALESCE(evidence_blob.size,0),eig.input_count,cv.blob_hash,n.modified_at
  `+semanticMembershipSQL(driver, 1)+
		` AND evr.input_id=`+inputSQL+` AND evr.checksum=`+dialect.text("k.value", "InputChecksum")+
		filterSQL+` ORDER BY es.vector_set_id,es.embedding_set_id`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { retErr = errors.Join(retErr, rows.Close()) }()
	eligible := make(map[semanticEligibilityKey][]SemanticSearchCandidate)
	for rows.Next() {
		var (
			entry SemanticSearchCandidate
			key   semanticEligibilityKey
		)
		if err := rows.Scan(&entry.NodeID, &entry.NodeRevision, &entry.ContentVersionID, &entry.EmbeddingSetID,
			&entry.InputGenerationID, &entry.InputKind, &key.VectorSetID, &key.InputID, &key.InputChecksum,
			&entry.MediaEvidence.BuildID, &entry.MediaEvidence.GenerationBlobHash,
			&entry.MediaEvidence.GenerationEncodedSize, &entry.MediaEvidence.GenerationChecksum,
			&entry.MediaEvidence.EvidenceFingerprint, &entry.MediaEvidence.EvidenceEncodedSize,
			&entry.MediaEvidence.InputCount, &entry.BlobHash, &entry.modifiedAt); err != nil {
			return nil, err
		}
		eligible[key] = append(eligible[key], entry)
	}
	return eligible, rows.Err()
}

func reduceSemanticCandidates(vaultID, vectorSpaceID string, neighbors []vectorindex.Neighbor,
	limit int, eligible map[semanticEligibilityKey][]SemanticSearchCandidate, excludedNodes map[int64]struct{},
) ([]SemanticSearchCandidate, bool, int) {
	seen := make(map[int64]struct{}, limit+1)
	candidates := make([]SemanticSearchCandidate, 0, min(limit+1, len(eligible)))
	for index, neighbor := range neighbors {
		entries := eligible[semanticEligibilityKey{VectorSetID: neighbor.SetID,
			InputID: neighbor.InputKey, InputChecksum: neighbor.InputChecksum}]
		for _, entry := range entries {
			if _, excluded := excludedNodes[entry.NodeID]; excluded {
				continue
			}
			if _, duplicate := seen[entry.NodeID]; duplicate {
				continue
			}
			seen[entry.NodeID] = struct{}{}
			candidate := entry
			candidate.VaultID = vaultID
			candidate.VectorSpaceID = vectorSpaceID
			candidate.InputID = neighbor.InputKey
			candidate.Score = neighbor.Score
			candidates = append(candidates, candidate)
			if len(candidates) == limit+1 {
				return candidates[:limit], true, index
			}
		}
	}
	return candidates, false, len(neighbors)
}

const (
	SearchMatchName    = "name"
	SearchMatchContent = "content"
	SearchMatchFilter  = "filter"
)

// ErrSearchQueryRequired reports an unanchored search without query text.
// Queryless search requires a tag or modification-time filter. The result
// limit bounds the response, not the database work.
var ErrSearchQueryRequired = errors.New(
	"search query is required unless a tag or modification-time bound is supplied",
)

// LexicalGeneration identifies one complete, immutable FTS projection. Rows
// remain unreachable until rendition and lexical heads are flipped together.
type LexicalGeneration struct {
	ID             string
	SegmentCount   int
	ManifestDigest string
	BuildCount     int
}

// ErrLexicalGenerationStale reports a complete immutable generation that no
// longer covers every rendition head current in the publication transaction.
// Callers may safely stage a fresh generation; no provider egress is needed.
var ErrLexicalGenerationStale = errors.New("lexical generation is stale")

// LexicalGenerationRoot is one exact immutable generation currently retained
// by in-process readers. Task 8 garbage collection consumes these roots in
// addition to the active database head.
type LexicalGenerationRoot struct {
	GenerationID string
	ReaderCount  int
}

// LexicalGenerationLease pins one exact generation until Release. Generation
// does not follow later head flips.
type LexicalGenerationLease struct {
	Generation LexicalGeneration
	store      *Store
	snapshot   bool
	released   bool
}

type lexicalReaderState struct {
	readers    map[string]int // Active reader leases (AcquireLexicalGeneration, in-flight reads).
	snapshots  map[string]int // Cached query snapshot leases; yield to explicit PurgeDerivatives.
	collectors map[*sql.Tx]struct{}
}

// lexicalGenerationReaders tracks live reader leases, cached snapshot leases,
// and in-flight collection transactions per store. The mutex guards only these
// maps and is held briefly, never while waiting on SQLite. Ordering against
// collection comes from three paths: a standalone lease is pinned inside a
// storage write transaction, a request-scoped read-bound lease is pinned inside
// the read snapshot it serves, and a retained snapshot lease tracks whether any
// collector overlapped its read-to-pin window and confirms retention under a
// serialized read transaction when one did. Cached snapshot leases block
// routine supersession and GC but yield to explicit derivative purges.
var lexicalGenerationReaders = struct {
	sync.Mutex

	stores map[*Store]*lexicalReaderState
}{stores: make(map[*Store]*lexicalReaderState)}

func lexicalReaderStateLocked(s *Store) *lexicalReaderState {
	state := lexicalGenerationReaders.stores[s]
	if state == nil {
		state = &lexicalReaderState{
			readers:    make(map[string]int),
			snapshots:  make(map[string]int),
			collectors: make(map[*sql.Tx]struct{}),
		}
		lexicalGenerationReaders.stores[s] = state
	}
	return state
}

func pruneLexicalReaderStateLocked(s *Store, state *lexicalReaderState) {
	if state != nil && len(state.readers) == 0 && len(state.snapshots) == 0 && len(state.collectors) == 0 {
		delete(lexicalGenerationReaders.stores, s)
	}
}

// RecordRenditionBlob grants catalog authority to one verified Docbank blob
// receipt without creating a document version or conferring visibility.
func (s *Store) RecordRenditionBlob(
	ctx context.Context, hash string, size int64, physical BlobPhysical,
) error {
	return s.withStorageTx(ctx, func(tx *sql.Tx) error {
		if err := s.EnsureBlobTx(ctx, tx, hash, size, physical); err != nil {
			return err
		}
		if physical.Created {
			if _, err := tx.ExecContext(ctx, `INSERT INTO rendition_blob_staging(blob_hash)
				VALUES($1) ON CONFLICT(blob_hash) DO NOTHING`, hash); err != nil {
				return fmt.Errorf("marking rendition blob %s as uncommitted staging: %w", hash, err)
			}
		}
		return nil
	})
}

// StageLexicalGeneration builds a complete unreachable lexical projection over
// every immutable rendition build currently staged in this vault.
func (s *Store) StageLexicalGeneration(
	ctx context.Context, generationID string,
) (LexicalGeneration, error) {
	if err := validateCatalogSHA256(generationID, "lexical generation ID"); err != nil {
		return LexicalGeneration{}, err
	}
	var generation LexicalGeneration
	err := s.withStorageTx(ctx, func(tx *sql.Tx) error {
		var err error
		generation, err = stageLexicalGenerationTx(ctx, tx, generationID, s.postgresSchema != "")
		return err
	})
	if err != nil {
		return LexicalGeneration{}, err
	}
	return generation, nil
}

// StageLexicalGenerationWithRoot atomically records a complete immutable
// projection and the exact fenced authority protecting it from maintenance.
func (s *Store) StageLexicalGenerationWithRoot(
	ctx context.Context, generationID string, root CurrentRenditionRoot,
) (LexicalGeneration, error) {
	if err := validateCatalogSHA256(generationID, "lexical generation ID"); err != nil {
		return LexicalGeneration{}, err
	}
	if err := validateCurrentRenditionRoot(root); err != nil {
		return LexicalGeneration{}, err
	}
	if root.TargetKind != RenditionRootLexicalGeneration || root.TargetID != generationID {
		return LexicalGeneration{}, errors.New(
			"rooted lexical generation requires a root for the staged generation")
	}
	var generation LexicalGeneration
	err := s.withStorageTx(ctx, func(tx *sql.Tx) error {
		var err error
		generation, err = stageLexicalGenerationTx(ctx, tx, generationID, s.postgresSchema != "")
		if err != nil {
			return err
		}
		return putCurrentRenditionRootTx(ctx, tx, root, s.postgresSchema != "")
	})
	if err != nil {
		return LexicalGeneration{}, err
	}
	return generation, nil
}

func stageLexicalGenerationTx(
	ctx context.Context, tx *sql.Tx, generationID string,
	postgres bool,
) (LexicalGeneration, error) {
	segments, err := readCatalogLexicalManifestRowsTx(ctx, tx, "")
	if err != nil {
		return LexicalGeneration{}, err
	}
	buildIDs, err := lexicalCatalogBuildIDsTx(ctx, tx)
	if err != nil {
		return LexicalGeneration{}, err
	}
	return stageLexicalGenerationRowsTx(ctx, tx, generationID, buildIDs, segments, postgres)
}

func stageLexicalGenerationExcludingTx(
	ctx context.Context, tx *sql.Tx, excludedBuildIDs map[string]struct{},
	postgres bool,
) (LexicalGeneration, error) {
	segments, err := readCatalogLexicalManifestRowsTx(ctx, tx, "")
	if err != nil {
		return LexicalGeneration{}, err
	}
	segments = slices.DeleteFunc(segments, func(row lexicalManifestRow) bool {
		_, excluded := excludedBuildIDs[row.buildID]
		return excluded
	})
	buildIDs, err := lexicalCatalogBuildIDsTx(ctx, tx)
	if err != nil {
		return LexicalGeneration{}, err
	}
	buildIDs = slices.DeleteFunc(buildIDs, func(buildID string) bool {
		_, excluded := excludedBuildIDs[buildID]
		return excluded
	})
	if len(buildIDs) == 0 {
		return LexicalGeneration{}, nil
	}
	generationID := lexicalReplacementGenerationID(segments, buildIDs)
	return stageLexicalGenerationRowsTx(ctx, tx, generationID, buildIDs, segments, postgres)
}

func stageLexicalGenerationRowsTx(
	ctx context.Context, tx *sql.Tx, generationID string,
	buildIDs []string,
	segments []lexicalManifestRow,
	postgres bool,
) (LexicalGeneration, error) {
	stored, err := loadAndValidateLexicalGenerationTx(ctx, tx, generationID)
	if err == nil {
		return stored, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return LexicalGeneration{}, err
	}
	if _, err := extendLexicalStreamTx(ctx, tx, uuid.New().String(), LexicalGeneration{}, buildIDs, segments, generationID, nowRFC3339(), postgres); err != nil {
		return LexicalGeneration{}, err
	}
	return loadAndValidateLexicalGenerationTx(ctx, tx, generationID)
}

// lexicalChain extends an ordered digest with one build, including empty builds.
func lexicalChain(previous, buildID string, segments []lexicalManifestRow) string {
	hash := sha256.New()
	ordered := slices.Clone(segments)
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].segmentID != ordered[j].segmentID {
			return ordered[i].segmentID < ordered[j].segmentID
		}
		return ordered[i].text < ordered[j].text
	})
	for _, field := range []string{previous, buildID} {
		_, _ = io.WriteString(hash, strconv.Itoa(len(field))+":"+field)
	}
	for _, row := range ordered {
		for _, field := range []string{row.segmentID, row.text} {
			_, _ = io.WriteString(hash, strconv.Itoa(len(field))+":"+field)
		}
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func insertLexicalGenerationTx(ctx context.Context, tx *sql.Tx, generation LexicalGeneration, streamID, builtAt string) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO rendition_lexical_generations
		(generation_id,stream_id,segment_count,build_count,built_at) VALUES($1,$2,$3,$4,$5)`, generation.ID, streamID, generation.SegmentCount, generation.BuildCount, builtAt); err != nil {
		return fmt.Errorf("recording lexical generation %s: %w", generation.ID, err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO rendition_lexical_generation_manifests
		(generation_id,manifest_digest) VALUES($1,$2)`, generation.ID, generation.ManifestDigest); err != nil {
		return fmt.Errorf("recording lexical generation %s manifest: %w", generation.ID, err)
	}
	return nil
}

// extendLexicalStreamTx shares indexing and ordered membership for staging and append.
// A supplied generation ID preserves full-stage and metadata restore identities.
func extendLexicalStreamTx(ctx context.Context, tx *sql.Tx, streamID string, from LexicalGeneration, buildIDs []string, rows []lexicalManifestRow, generationID, builtAt string, postgres bool) (LexicalGeneration, error) {
	byBuild := make(map[string][]lexicalManifestRow)
	for _, row := range rows {
		byBuild[row.buildID] = append(byBuild[row.buildID], row)
	}
	generation := from
	for _, buildID := range buildIDs {
		segments := byBuild[buildID]
		if err := indexLexicalSegmentsTx(ctx, tx, segments, postgres); err != nil {
			return LexicalGeneration{}, err
		}
		generation.BuildCount++
		generation.SegmentCount += len(segments)
		generation.ManifestDigest = lexicalChain(generation.ManifestDigest, buildID, segments)
		if _, err := tx.ExecContext(ctx, `INSERT INTO rendition_lexical_stream_builds
			(stream_id,ordinal,build_id) VALUES($1,$2,$3)`, streamID, generation.BuildCount, buildID); err != nil {
			return LexicalGeneration{}, fmt.Errorf("recording lexical stream %s build %s: %w", streamID, buildID, err)
		}
	}
	if generationID == "" {
		digest := sha256.Sum256([]byte("docbank-lexical-append/v1\x00" + streamID + "\x00" +
			strconv.Itoa(generation.BuildCount) + "\x00" + generation.ManifestDigest))
		generationID = hex.EncodeToString(digest[:])
	}
	generation.ID = generationID
	if err := insertLexicalGenerationTx(ctx, tx, generation, streamID, builtAt); err != nil {
		return LexicalGeneration{}, err
	}
	return generation, nil
}

func appendLexicalGenerationTx(ctx context.Context, tx *sql.Tx, buildIDs []string, postgres bool) (LexicalGeneration, error) {
	head, err := readActiveLexicalGeneration(ctx, tx)
	if err != nil {
		return LexicalGeneration{}, err
	}
	var streamID string
	if err := tx.QueryRowContext(ctx, `SELECT stream_id FROM rendition_lexical_generations
		WHERE generation_id=$1`, head.ID).Scan(&streamID); err != nil {
		return LexicalGeneration{}, fmt.Errorf("reading lexical head stream: %w", err)
	}
	var added []string
	for _, buildID := range buildIDs {
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM rendition_lexical_stream_builds
			WHERE stream_id=$1 AND build_id=$2 AND ordinal<=$3)`, streamID, buildID, head.BuildCount).Scan(&exists); err != nil {
			return LexicalGeneration{}, fmt.Errorf("checking lexical stream membership: %w", err)
		}
		if !exists {
			added = append(added, buildID)
		}
	}
	if len(added) == 0 {
		return head, nil
	}
	var tip int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(ordinal),0)
		FROM rendition_lexical_stream_builds WHERE stream_id=$1`, streamID).Scan(&tip); err != nil {
		return LexicalGeneration{}, fmt.Errorf("reading lexical stream tip: %w", err)
	}
	if tip > head.BuildCount {
		return LexicalGeneration{}, ErrNotFound
	}
	var segments []lexicalManifestRow
	for _, buildID := range added {
		rows, err := readCatalogLexicalManifestRowsTx(ctx, tx, buildID)
		if err != nil {
			return LexicalGeneration{}, err
		}
		segments = append(segments, rows...)
	}
	return extendLexicalStreamTx(ctx, tx, streamID, head, added, segments, "", nowRFC3339(), postgres)
}

// dropLexicalGenerationTx trims only the tail no retained generation can read.
// A completed job's record of the generation it published is history, not a
// reader, so it is cleared rather than left dangling.
func dropLexicalGenerationTx(ctx context.Context, tx *sql.Tx, generationID string) (int, error) {
	if _, err := tx.ExecContext(ctx, `UPDATE rendition_jobs SET lexical_generation_id=NULL
		WHERE phase='published' AND lexical_generation_id=$1`, generationID); err != nil {
		return 0, fmt.Errorf("releasing collected lexical generation %s from completed jobs: %w",
			generationID, err)
	}
	var streamID string
	if err := tx.QueryRowContext(ctx, `SELECT stream_id FROM rendition_lexical_generations
		WHERE generation_id=$1`, generationID).Scan(&streamID); err != nil {
		return 0, fmt.Errorf("reading collected lexical stream: %w", err)
	}
	for _, statement := range []string{
		`DELETE FROM rendition_lexical_generation_manifests WHERE generation_id=$1`,
		`DELETE FROM rendition_lexical_generations WHERE generation_id=$1`,
	} {
		if _, err := tx.ExecContext(ctx, statement, generationID); err != nil {
			return 0, fmt.Errorf("collecting lexical generation %s: %w", generationID, err)
		}
	}
	var cutoff int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(build_count),0)
		FROM rendition_lexical_generations WHERE stream_id=$1`, streamID).Scan(&cutoff); err != nil {
		return 0, fmt.Errorf("reading retained lexical stream cutoff: %w", err)
	}
	result, err := tx.ExecContext(ctx, `DELETE FROM rendition_lexical_index
		WHERE build_id IN (SELECT build_id FROM rendition_lexical_stream_builds
		                   WHERE stream_id=$1 AND ordinal>$2)
		AND NOT EXISTS (SELECT 1 FROM rendition_lexical_generation_builds gb
		                WHERE gb.build_id=rendition_lexical_index.build_id)`, streamID, cutoff)
	if err != nil {
		return 0, fmt.Errorf("collecting trimmed lexical index rows: %w", err)
	}
	removed, err := rowsAffectedInt(result)
	if err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM rendition_lexical_stream_builds
		WHERE stream_id=$1 AND ordinal>$2`, streamID, cutoff); err != nil {
		return 0, fmt.Errorf("trimming lexical stream membership: %w", err)
	}
	return removed, nil
}

func lexicalReplacementGenerationID(rows []lexicalManifestRow, buildIDs []string) string {
	digest := sha256.Sum256([]byte("docbank-lexical-gc-replacement/v1\x00" +
		lexicalManifestDigest(rows) + lexicalBuildDigest(buildIDs)))
	return hex.EncodeToString(digest[:])
}

type lexicalManifestRow struct {
	buildID   string
	segmentID string
	text      string
}

func readCatalogLexicalManifestRowsTx(
	ctx context.Context, tx metadataQuerier, buildID string,
) (_ []lexicalManifestRow, retErr error) {
	query := `
		SELECT s.build_id,s.segment_id,s.text,b.provider_operation_id
		FROM rendition_lexical_segments s
		JOIN rendition_builds b ON b.build_id=s.build_id
		ORDER BY s.build_id,s.segment_order,s.segment_id`
	var (
		rows *sql.Rows
		err  error
	)
	if buildID == "" {
		rows, err = tx.QueryContext(ctx, query)
	} else {
		rows, err = tx.QueryContext(ctx, `
			SELECT s.build_id,s.segment_id,s.text,b.provider_operation_id
			FROM rendition_lexical_segments s
			JOIN rendition_builds b ON b.build_id=s.build_id
			WHERE s.build_id=$1
			ORDER BY s.build_id,s.segment_order,s.segment_id`, buildID)
	}
	if err != nil {
		return nil, fmt.Errorf("reading staged lexical manifest: %w", err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("closing staged lexical manifest: %w", err))
		}
	}()

	var result []lexicalManifestRow
	for rows.Next() {
		var (
			row               lexicalManifestRow
			providerOperation string
		)
		if err := rows.Scan(&row.buildID, &row.segmentID, &row.text, &providerOperation); err != nil {
			return nil, fmt.Errorf("reading staged lexical manifest row: %w", err)
		}
		if providerOperation == legacyPlainTextProvider && len(result) > 0 &&
			result[len(result)-1].buildID == row.buildID {
			result[len(result)-1].text += row.text
			continue
		}
		result = append(result, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading staged lexical manifest rows: %w", err)
	}
	return result, nil
}

// indexLexicalSegmentsTx adds segment text for builds that no generation has
// indexed yet. Builds are immutable, so rows already present are exact.
func indexLexicalSegmentsTx(
	ctx context.Context, tx *sql.Tx, segments []lexicalManifestRow,
	postgres bool,
) error {
	indexed := make(map[string]bool)
	for _, segment := range segments {
		done, known := indexed[segment.buildID]
		if !known {
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
				SELECT 1 FROM rendition_lexical_index WHERE build_id=$1)`, segment.buildID,
			).Scan(&done); err != nil {
				return fmt.Errorf("checking lexical index for build %s: %w", segment.buildID, err)
			}
			indexed[segment.buildID] = done
		}
		if done {
			continue
		}
		// The store writer lock serializes allocation. These rebuildable row IDs
		// follow SQLite's INTEGER PRIMARY KEY behavior on both backends.
		column, value := "", ""
		args := []any{segment.buildID, storedString(postgres, segment.segmentID), storedString(postgres, segment.text)}
		if postgres {
			column, value = ",search_text", ",$4"
			args = append(args, lexicalSearchText(segment.text))
		}
		if _, err := tx.ExecContext(ctx, `
            INSERT INTO rendition_lexical_index(row_id,build_id,segment_id,text`+column+`)
            SELECT COALESCE(MAX(row_id),0)+1,$1,$2,$3`+value+` FROM rendition_lexical_index`, args...); err != nil {
			return fmt.Errorf("indexing lexical segment %s of build %s: %w",
				segment.segmentID, segment.buildID, err)
		}
	}
	return nil
}

// publishLexicalHeadTx moves the lexical head to generationID, records the
// generation it replaced as superseded, and collects every superseded
// generation nothing can read any more. Running collection inside the flip
// keeps the projection proportional to the catalog instead of to the number
// of publications.
func (s *Store) publishLexicalHeadTx(ctx context.Context, tx *sql.Tx, generationID string) error {
	var previous string
	err := tx.QueryRowContext(ctx,
		`SELECT generation_id FROM rendition_lexical_heads WHERE singleton=1`).Scan(&previous)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("reading current lexical head: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO rendition_lexical_heads(singleton,generation_id) VALUES(1,$1)
		ON CONFLICT(singleton) DO UPDATE SET generation_id=excluded.generation_id`,
		generationID); err != nil {
		return fmt.Errorf("publishing lexical head: %w", err)
	}
	if previous != "" && previous != generationID {
		if _, err := tx.ExecContext(ctx, `INSERT INTO rendition_lexical_superseded(generation_id)
			VALUES($1) ON CONFLICT(generation_id) DO NOTHING`, previous); err != nil {
			return fmt.Errorf("recording superseded lexical generation %s: %w", previous, err)
		}
	}
	_, err = s.collectSupersededLexicalGenerationsTx(ctx, tx)
	return err
}

// lexicalCollectionBatch bounds how many superseded generations one head flip
// collects. A large backlog then drains across later publications instead of
// holding the writer for one long transaction.
const lexicalCollectionBatch = 64

// collectSupersededLexicalGenerationsTx removes up to lexicalCollectionBatch
// superseded generations nothing can read any more: not the head, not held by
// an active root, not pinned by a live reader lease, and not the staged
// generation of an unfinished rendition job. Index rows for builds that no
// remaining generation names go with them.
func (s *Store) collectSupersededLexicalGenerationsTx(
	ctx context.Context, tx *sql.Tx,
) (int, error) {
	candidates, err := stringColumnTx(ctx, tx, "superseded lexical generations", `
		SELECT g.generation_id FROM rendition_lexical_superseded g
		WHERE NOT EXISTS (SELECT 1 FROM rendition_lexical_heads h
		                  WHERE h.generation_id=g.generation_id)
		  AND NOT EXISTS (SELECT 1 FROM current_rendition_roots r
		                  WHERE r.target_kind='lexical_generation' AND r.target_id=g.generation_id
		                    AND r.active=1 AND (r.expires_at IS NULL OR r.expires_at>$1))
		  AND NOT EXISTS (SELECT 1 FROM rendition_jobs j
		                  WHERE j.lexical_generation_id=g.generation_id
		                    AND j.phase<>'published')
		ORDER BY g.generation_id`, nowRFC3339())
	if err != nil {
		return 0, err
	}
	pinned := s.beginLexicalCollection(tx, true)
	removed := 0
	for _, generationID := range candidates {
		if removed == lexicalCollectionBatch {
			break
		}
		if _, live := pinned[generationID]; live {
			continue
		}
		if _, err := dropLexicalGenerationTx(ctx, tx, generationID); err != nil {
			return removed, err
		}
		removed++
	}
	return removed, nil
}

func (s *Store) beginLexicalCollection(tx *sql.Tx, includeSnapshots bool) map[string]struct{} {
	lexicalGenerationReaders.Lock()
	defer lexicalGenerationReaders.Unlock()
	state := lexicalReaderStateLocked(s)
	if _, active := state.collectors[tx]; !active {
		state.collectors[tx] = struct{}{}
		s.activeLexicalCollectors.Add(1)
	}
	s.lexicalCollectSeq++
	return pinnedLexicalGenerationIDsLocked(state, includeSnapshots)
}

func pinnedLexicalGenerationIDsLocked(state *lexicalReaderState, includeSnapshots bool) map[string]struct{} {
	pinned := make(map[string]struct{}, len(state.readers)+len(state.snapshots))
	for generationID, readers := range state.readers {
		if readers > 0 {
			pinned[generationID] = struct{}{}
		}
	}
	if includeSnapshots {
		for generationID, snapshots := range state.snapshots {
			if snapshots > 0 {
				pinned[generationID] = struct{}{}
			}
		}
	}
	return pinned
}

func (s *Store) finishLexicalCollection(tx *sql.Tx) {
	if s.activeLexicalCollectors.Load() == 0 {
		return
	}
	lexicalGenerationReaders.Lock()
	defer lexicalGenerationReaders.Unlock()
	state := lexicalGenerationReaders.stores[s]
	if state == nil {
		return
	}
	if _, active := state.collectors[tx]; !active {
		return
	}
	delete(state.collectors, tx)
	s.activeLexicalCollectors.Add(-1)
	s.lexicalCollectSeq++
	pruneLexicalReaderStateLocked(s, state)
}

func (s *Store) lexicalCollectionState() (bool, uint64) {
	lexicalGenerationReaders.Lock()
	defer lexicalGenerationReaders.Unlock()
	state := lexicalGenerationReaders.stores[s]
	return state != nil && len(state.collectors) > 0, s.lexicalCollectSeq
}

func (s *Store) pinnedLexicalGenerationIDs() map[string]struct{} {
	lexicalGenerationReaders.Lock()
	defer lexicalGenerationReaders.Unlock()
	state := lexicalGenerationReaders.stores[s]
	if state == nil {
		return make(map[string]struct{})
	}
	return pinnedLexicalGenerationIDsLocked(state, true)
}

func readLexicalManifestRowsTx(
	ctx context.Context, tx metadataQuerier, generationID, buildID string,
) ([]lexicalManifestRow, error) {
	var (
		rows *sql.Rows
		err  error
	)
	if buildID == "" {
		rows, err = tx.QueryContext(ctx, `
			SELECT i.build_id,i.segment_id,i.text
			FROM rendition_lexical_generation_builds gb
			JOIN rendition_lexical_index i ON i.build_id=gb.build_id
			WHERE gb.generation_id=$1`, generationID)
	} else {
		rows, err = tx.QueryContext(ctx, `
			SELECT i.build_id,i.segment_id,i.text
			FROM rendition_lexical_generation_builds gb
			JOIN rendition_lexical_index i ON i.build_id=gb.build_id
			WHERE gb.generation_id=$1 AND gb.build_id=$2`, generationID, buildID)
	}
	if err != nil {
		return nil, fmt.Errorf("reading lexical generation %s manifest: %w", generationID, err)
	}
	return scanLexicalManifestRows(rows, "lexical generation "+generationID+" manifest")
}

func scanLexicalManifestRows(
	rows *sql.Rows, description string,
) (_ []lexicalManifestRow, retErr error) {
	defer func() {
		if err := rows.Close(); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("closing %s: %w", description, err))
		}
	}()
	var result []lexicalManifestRow
	for rows.Next() {
		var row lexicalManifestRow
		if err := rows.Scan(&row.buildID, &row.segmentID, &row.text); err != nil {
			return nil, fmt.Errorf("reading %s row: %w", description, err)
		}
		result = append(result, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading %s rows: %w", description, err)
	}
	return result, nil
}

func lexicalManifestDigest(rows []lexicalManifestRow) string {
	ordered := append([]lexicalManifestRow(nil), rows...)
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].buildID != ordered[j].buildID {
			return ordered[i].buildID < ordered[j].buildID
		}
		if ordered[i].segmentID != ordered[j].segmentID {
			return ordered[i].segmentID < ordered[j].segmentID
		}
		return ordered[i].text < ordered[j].text
	})
	hash := sha256.New()
	for _, row := range ordered {
		for _, field := range [...]string{row.buildID, row.segmentID, row.text} {
			_, _ = io.WriteString(hash, strconv.Itoa(len(field)))
			_, _ = io.WriteString(hash, ":")
			_, _ = io.WriteString(hash, field)
		}
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func lexicalCatalogBuildIDsTx(ctx context.Context, tx *sql.Tx) ([]string, error) {
	return lexicalBuildIDsTx(ctx, tx,
		`SELECT build_id FROM rendition_builds ORDER BY build_id`, nil)
}

func lexicalGenerationBuildIDsTx(
	ctx context.Context, tx metadataQuerier, generationID string,
) ([]string, error) {
	return lexicalBuildIDsTx(ctx, tx, `
		SELECT build_id FROM rendition_lexical_generation_builds
		WHERE generation_id=$1 ORDER BY build_id`, []any{generationID})
}

func lexicalBuildIDsTx(
	ctx context.Context, tx metadataQuerier, query string, args []any,
) (_ []string, retErr error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("reading lexical generation build membership: %w", err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf(
				"closing lexical generation build membership: %w", err))
		}
	}()
	var buildIDs []string
	for rows.Next() {
		var buildID string
		if err := rows.Scan(&buildID); err != nil {
			return nil, fmt.Errorf("scanning lexical generation build membership: %w", err)
		}
		buildIDs = append(buildIDs, buildID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading lexical generation build membership: %w", err)
	}
	return buildIDs, nil
}

func lexicalBuildDigest(buildIDs []string) string {
	ordered := append([]string(nil), buildIDs...)
	sort.Strings(ordered)
	hash := sha256.New()
	for _, buildID := range ordered {
		_, _ = io.WriteString(hash, strconv.Itoa(len(buildID)))
		_, _ = io.WriteString(hash, ":")
		_, _ = io.WriteString(hash, buildID)
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func loadAndValidateLexicalGenerationTx(
	ctx context.Context, tx *sql.Tx, generationID string,
) (LexicalGeneration, error) {
	generation, streamID, err := readLexicalGenerationTx(ctx, tx, generationID)
	if err != nil {
		return LexicalGeneration{}, err
	}
	if err := validateLexicalStreamTx(ctx, tx, generation, streamID, LexicalGeneration{}); err != nil {
		return LexicalGeneration{}, err
	}
	return generation, nil
}

// readLexicalGenerationTx reads a generation's recorded counts and digest
// without checking them against its stream.
func readLexicalGenerationTx(
	ctx context.Context, tx *sql.Tx, generationID string,
) (LexicalGeneration, string, error) {
	generation := LexicalGeneration{ID: generationID}
	var streamID string
	var manifestDigest sql.NullString
	err := tx.QueryRowContext(ctx, `
		SELECT g.stream_id,g.segment_count,g.build_count,m.manifest_digest
		FROM rendition_lexical_generations g
		LEFT JOIN rendition_lexical_generation_manifests m
		  ON m.generation_id=g.generation_id
		WHERE g.generation_id=$1`, generationID,
	).Scan(&streamID, &generation.SegmentCount, &generation.BuildCount, &manifestDigest)
	if errors.Is(err, sql.ErrNoRows) {
		return LexicalGeneration{}, "", ErrNotFound
	}
	if err != nil {
		return LexicalGeneration{}, "", fmt.Errorf("reading lexical generation %s: %w", generationID, err)
	}
	if !manifestDigest.Valid {
		return LexicalGeneration{}, "", fmt.Errorf(
			"lexical generation %s has a different immutable manifest", generationID)
	}
	generation.ManifestDigest = manifestDigest.String
	return generation, streamID, nil
}

// validateLexicalStreamTx recomputes a generation's counts and manifest chain
// from its stream. Validation resumes after base, an already validated
// generation on the same stream that generation extends; an empty base
// validates every build.
func validateLexicalStreamTx(
	ctx context.Context, tx *sql.Tx, generation LexicalGeneration, streamID string,
	base LexicalGeneration,
) (retErr error) {
	segmentRows, err := tx.QueryContext(ctx, `
		SELECT i.build_id,i.segment_id,i.text
		FROM rendition_lexical_stream_builds b
		JOIN rendition_lexical_index i ON i.build_id=b.build_id
		WHERE b.stream_id=$1 AND b.ordinal>$2 AND b.ordinal<=$3`,
		streamID, base.BuildCount, generation.BuildCount)
	if err != nil {
		return fmt.Errorf("reading lexical generation %s manifest: %w", generation.ID, err)
	}
	segments, err := scanLexicalManifestRows(segmentRows, "lexical generation "+generation.ID+" manifest")
	if err != nil {
		return err
	}
	byBuild := make(map[string][]lexicalManifestRow)
	for _, row := range segments {
		byBuild[row.buildID] = append(byBuild[row.buildID], row)
	}
	rows, err := tx.QueryContext(ctx, `SELECT ordinal,build_id
		FROM rendition_lexical_stream_builds
		WHERE stream_id=$1 AND ordinal>$2 AND ordinal<=$3 ORDER BY ordinal`,
		streamID, base.BuildCount, generation.BuildCount)
	if err != nil {
		return fmt.Errorf("reading lexical stream manifest: %w", err)
	}
	defer func() { retErr = errors.Join(retErr, rows.Close()) }()
	count := base.BuildCount
	manifestChain := base.ManifestDigest
	for rows.Next() {
		var ordinal int
		var buildID string
		if err := rows.Scan(&ordinal, &buildID); err != nil {
			return fmt.Errorf("reading lexical stream manifest row: %w", err)
		}
		count++
		manifestChain = lexicalChain(manifestChain, buildID, byBuild[buildID])
		if ordinal != count {
			return fmt.Errorf("lexical generation %s has a different immutable manifest", generation.ID)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("reading lexical stream manifest rows: %w", err)
	}
	if base.SegmentCount+len(segments) != generation.SegmentCount ||
		count != generation.BuildCount || manifestChain != generation.ManifestDigest {
		return fmt.Errorf("lexical generation %s has a different immutable manifest", generation.ID)
	}
	return nil
}

// ActiveLexicalGeneration returns the exact complete projection selected by
// the lexical head. Call AcquireLexicalGeneration when the generation must
// remain rooted after this lookup returns.
func (s *Store) ActiveLexicalGeneration(ctx context.Context) (LexicalGeneration, error) {
	return readActiveLexicalGeneration(ctx, s.db)
}

func readActiveLexicalGeneration(
	ctx context.Context, queryer rowQuerier,
) (LexicalGeneration, error) {
	var generation LexicalGeneration
	err := queryer.QueryRowContext(ctx, `
		SELECT g.generation_id,g.segment_count,m.manifest_digest,g.build_count
		FROM rendition_lexical_heads h
		JOIN rendition_lexical_generations g ON g.generation_id=h.generation_id
		JOIN rendition_lexical_generation_manifests m ON m.generation_id=g.generation_id
		WHERE h.singleton=1`).Scan(
		&generation.ID, &generation.SegmentCount, &generation.ManifestDigest,
		&generation.BuildCount,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return LexicalGeneration{}, ErrNotFound
	}
	if err != nil {
		return LexicalGeneration{}, fmt.Errorf("reading active lexical generation: %w", err)
	}
	return generation, nil
}

// AcquireLexicalGeneration pins the exact generation selected by the current
// lexical head. The caller must release the returned lease. The pin is taken
// inside a write transaction so it cannot interleave with a publication or
// purge that is deciding which generations nothing reads any more.
func (s *Store) AcquireLexicalGeneration(ctx context.Context) (*LexicalGenerationLease, error) {
	var lease *LexicalGenerationLease
	err := s.withStorageTx(ctx, func(tx *sql.Tx) error {
		var err error
		lease, err = s.acquireLexicalGeneration(ctx, tx)
		return err
	})
	if err != nil {
		return nil, err
	}
	return lease, nil
}

func (s *Store) pinLexicalGeneration(generation LexicalGeneration, snapshot bool) (*LexicalGenerationLease, bool, uint64) {
	lexicalGenerationReaders.Lock()
	defer lexicalGenerationReaders.Unlock()
	state := lexicalReaderStateLocked(s)
	if snapshot {
		state.snapshots[generation.ID]++
	} else {
		state.readers[generation.ID]++
	}
	return &LexicalGenerationLease{Generation: generation, store: s, snapshot: snapshot},
		len(state.collectors) > 0, s.lexicalCollectSeq
}

func (s *Store) acquireLexicalGeneration(
	ctx context.Context, queryer rowQuerier,
) (*LexicalGenerationLease, error) {
	generation, err := readActiveLexicalGeneration(ctx, queryer)
	if err != nil {
		return nil, err
	}
	lease, _, _ := s.pinLexicalGeneration(generation, false)
	return lease, nil
}

func (s *Store) withLexicalGenerationRead(
	ctx context.Context, fn func(queryer metadataQuerier, generation LexicalGeneration) error,
) error {
	_, _, err := s.withLexicalGenerationReadLease(ctx, false, fn)
	return err
}

func (s *Store) withLexicalGenerationReadLease(
	ctx context.Context, retainLease bool,
	fn func(queryer metadataQuerier, generation LexicalGeneration) error,
) (retLease *LexicalGenerationLease, needsConfirm bool, retErr error) {
	if s.photoSearchTest != nil && s.photoSearchTest.beforeLexicalReadHook != nil {
		s.photoSearchTest.beforeLexicalReadHook()
	}
	var lease *LexicalGenerationLease
	defer func() {
		if lease != nil && (retLease == nil || retErr != nil) {
			retErr = errors.Join(retErr, lease.Release())
			retLease = nil
			needsConfirm = false
		}
	}()
	var activeBefore bool
	var seqBefore uint64
	if retainLease {
		activeBefore, seqBefore = s.lexicalCollectionState()
	}
	err := s.withReadTx(ctx, func(tx *sql.Tx) error {
		generation, err := readActiveLexicalGeneration(ctx, tx)
		if errors.Is(err, ErrNotFound) {
			generationID, generationErr := collectionGenerationTx(ctx, tx)
			if generationErr != nil {
				return generationErr
			}
			if generationID != "" {
				return errors.New("lexical generation changed inside one read snapshot")
			}
		} else if err != nil {
			return err
		} else {
			if retainLease && s.beforeLexicalPinHook != nil {
				s.beforeLexicalPinHook()
			}
			var activeAfter bool
			var seqAfter uint64
			lease, activeAfter, seqAfter = s.pinLexicalGeneration(generation, retainLease)
			needsConfirm = retainLease && (activeBefore || activeAfter || seqBefore != seqAfter)
		}
		if s.photoSearchTest != nil && s.photoSearchTest.afterLexicalPinHook != nil {
			s.photoSearchTest.afterLexicalPinHook()
		}
		return fn(tx, generation)
	})
	if err != nil {
		return nil, false, err
	}
	if retainLease {
		retLease = lease
	}
	return retLease, needsConfirm, nil
}

// confirmLexicalGenerationRetained serializes against storage writers after a
// read-bound lease is pinned in memory, proving the generation still exists and
// therefore cannot be collected until the caller releases its lease.
func (s *Store) confirmLexicalGenerationRetained(ctx context.Context, generationID string) (bool, error) {
	var exists bool
	err := s.withSerializedReadTx(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx,
			`SELECT EXISTS(SELECT 1 FROM rendition_lexical_generations WHERE generation_id=$1)`,
			generationID,
		).Scan(&exists)
	})
	return exists, err
}

// Release removes this lease's generation root. Repeated release is safe.
func (l *LexicalGenerationLease) Release() error {
	if l == nil {
		return nil
	}
	lexicalGenerationReaders.Lock()
	defer lexicalGenerationReaders.Unlock()
	if l.released {
		return nil
	}
	l.released = true
	state := lexicalGenerationReaders.stores[l.store]
	if state == nil {
		return nil
	}
	counts := state.readers
	if l.snapshot {
		counts = state.snapshots
	}
	counts[l.Generation.ID]--
	if counts[l.Generation.ID] == 0 {
		delete(counts, l.Generation.ID)
	}
	pruneLexicalReaderStateLocked(l.store, state)
	return nil
}

// LeasedLexicalGenerationRoots returns a deterministic snapshot of exact
// generations pinned by this store's current readers and cached snapshots.
func (s *Store) LeasedLexicalGenerationRoots() []LexicalGenerationRoot {
	lexicalGenerationReaders.Lock()
	defer lexicalGenerationReaders.Unlock()

	state := lexicalGenerationReaders.stores[s]
	if state == nil {
		return nil
	}
	combined := make(map[string]int, len(state.readers)+len(state.snapshots))
	for generationID, readerCount := range state.readers {
		combined[generationID] += readerCount
	}
	for generationID, snapshotCount := range state.snapshots {
		combined[generationID] += snapshotCount
	}
	roots := make([]LexicalGenerationRoot, 0, len(combined))
	for generationID, readerCount := range combined {
		roots = append(roots, LexicalGenerationRoot{
			GenerationID: generationID,
			ReaderCount:  readerCount,
		})
	}
	sort.Slice(roots, func(i, j int) bool {
		return roots[i].GenerationID < roots[j].GenerationID
	})
	return roots
}

// PublishRenditionAndLexicalHeads inserts one version-scoped attachment and
// flips its rendition head together with the complete lexical generation.
// Any failure rolls back all three visibility changes.
func (s *Store) PublishRenditionAndLexicalHeads(
	ctx context.Context, attachment RenditionAttachmentRecord,
	head RenditionHeadRecord, generationID string,
) error {
	return s.publishRenditionAndLexicalHeads(ctx, attachment, head, generationID, nil)
}

// PublishAuthorizedRenditionAndLexicalHeads binds the verified provider
// operation and exact retained outputs to a grant in the transaction that
// makes its rendition and lexical heads visible.
func (s *Store) PublishAuthorizedRenditionAndLexicalHeads(
	ctx context.Context, attachment RenditionAttachmentRecord,
	head RenditionHeadRecord, generationID string,
	authorization ProviderOperationAuthorizationRequest,
	operation document.RenditionAuthorization,
) error {
	if authorization.PriorAuthorization == nil {
		return fmt.Errorf("publishing authorized rendition: %w", ErrProcessingConsentRequired)
	}
	operationChecksum, err := operation.Fingerprint()
	if err != nil {
		return fmt.Errorf("fingerprinting rendition authorization: %w", err)
	}
	return s.publishRenditionAndLexicalHeads(
		ctx, attachment, head, generationID, &providerPublicationAuthorization{
			consent: authorization, operationChecksum: operationChecksum,
			inputClass: string(operation.InputKind), sourceSHA256: operation.SourceSHA256,
			renditionRequestFingerprint: operation.RenditionRequestFingerprint,
		},
	)
}

type providerPublicationAuthorization struct {
	consent                     ProviderOperationAuthorizationRequest
	operationChecksum           string
	inputClass                  string
	sourceSHA256                string
	renditionRequestFingerprint string
}

// PublishRendition inserts one version-scoped attachment and flips its
// rendition head together with a lexical generation that adds the
// attachment's build to the current head. The generation is created under
// the publication writer lock, so a concurrent publication cannot make it
// stale, and the text of builds the head already serves is not read again.
func (s *Store) PublishRendition(
	ctx context.Context, attachment RenditionAttachmentRecord, head RenditionHeadRecord,
) (LexicalGeneration, error) {
	normalized, err := s.normalizeRenditionPublication(attachment, head, nil)
	if err != nil {
		return LexicalGeneration{}, err
	}
	var generation LexicalGeneration
	err = s.withStorageTx(ctx, func(tx *sql.Tx) error {
		var err error
		generation, err = extendLexicalHeadTx(ctx, tx, []string{normalized.BuildID}, s.postgresSchema != "")
		if err != nil {
			return err
		}
		return s.publishRenditionAttachmentsAndLexicalHeadsTx(ctx, tx,
			[]renditionPublicationPair{{attachment: normalized, head: head}}, generation.ID, nil)
	})
	if err != nil {
		return LexicalGeneration{}, err
	}
	return generation, nil
}

// extendLexicalHeadTx returns a generation that serves the current head plus
// buildIDs. It appends to the head's stream when it can. Without a head, or
// when another generation already extends the head's stream, it stages a
// complete generation instead.
func extendLexicalHeadTx(
	ctx context.Context, tx *sql.Tx, buildIDs []string, postgres bool,
) (LexicalGeneration, error) {
	generation, err := appendLexicalGenerationTx(ctx, tx, buildIDs, postgres)
	if errors.Is(err, ErrNotFound) {
		return stageLexicalGenerationExcludingTx(ctx, tx, nil, postgres)
	}
	return generation, err
}

func (s *Store) publishRenditionAndLexicalHeads(
	ctx context.Context, attachment RenditionAttachmentRecord,
	head RenditionHeadRecord, generationID string,
	authorization *providerPublicationAuthorization,
) error {
	if err := validateCatalogSHA256(generationID, "lexical generation ID"); err != nil {
		return err
	}
	normalized, err := s.normalizeRenditionPublication(attachment, head, authorization)
	if err != nil {
		return err
	}
	return s.withStorageTx(ctx, func(tx *sql.Tx) error {
		return s.publishRenditionAttachmentsAndLexicalHeadsTx(ctx, tx,
			[]renditionPublicationPair{{attachment: normalized, head: head}}, generationID, authorization)
	})
}

func (s *Store) normalizeRenditionPublication(
	attachment RenditionAttachmentRecord, head RenditionHeadRecord,
	authorization *providerPublicationAuthorization,
) (RenditionAttachmentRecord, error) {
	normalized, err := normalizeRenditionAttachmentRecord(attachment)
	if err != nil {
		return RenditionAttachmentRecord{}, fmt.Errorf("publishing rendition attachment: %w", err)
	}
	if err := validateRenditionHeadRecord(head); err != nil {
		return RenditionAttachmentRecord{}, fmt.Errorf("publishing rendition head: %w", err)
	}
	if head.ContentVersionID != normalized.ContentVersionID ||
		head.ProcessingProfileFingerprint != normalized.Profile.Fingerprint ||
		head.AttachmentID != normalized.ID {
		return RenditionAttachmentRecord{}, errors.New("rendition head does not resolve through its exact attachment")
	}
	if normalized.VaultID != s.vaultID {
		return RenditionAttachmentRecord{}, fmt.Errorf(
			"publishing rendition attachment: vault %q does not match store vault %q",
			normalized.VaultID, s.vaultID)
	}
	if authorization != nil &&
		(authorization.consent.ProfileFingerprint != normalized.Profile.Fingerprint ||
			authorization.consent.DisclosureFingerprint != normalized.Profile.RenditionDisclosureFingerprint) {
		return RenditionAttachmentRecord{}, errors.New("provider authorization does not match rendition publication policy")
	}
	return normalized, nil
}

type renditionPublicationPair struct {
	attachment RenditionAttachmentRecord
	head       RenditionHeadRecord
}

// publishRenditionAttachmentsAndLexicalHeadsTx is the multi-waiter form used
// by durable rendition jobs. Every attachment/head pair and the lexical head
// become visible in this caller-owned transaction or none of them do.
func (s *Store) publishRenditionAttachmentsAndLexicalHeadsTx(
	ctx context.Context, tx *sql.Tx, pairs []renditionPublicationPair, generationID string,
	authorization *providerPublicationAuthorization,
) error {
	allEmailPDF := true
	if len(pairs) == 0 {
		return errors.New("rendition publication requires at least one attachment")
	}
	if err := validateCatalogSHA256(generationID, "lexical generation ID"); err != nil {
		return err
	}
	for _, pair := range pairs {
		normalized, err := normalizeRenditionAttachmentRecord(pair.attachment)
		if err != nil {
			return fmt.Errorf("publishing rendition attachment: %w", err)
		}
		if err := validateRenditionHeadRecord(pair.head); err != nil {
			return fmt.Errorf("publishing rendition head: %w", err)
		}
		if pair.head.ContentVersionID != normalized.ContentVersionID ||
			pair.head.ProcessingProfileFingerprint != normalized.Profile.Fingerprint ||
			pair.head.AttachmentID != normalized.ID {
			return errors.New("rendition head does not resolve through its exact attachment")
		}
		if err := ensureProcessingProfileTx(ctx, tx, normalized.Profile, s.postgresSchema != ""); err != nil {
			return err
		}
		build, err := validateRenditionPublicationTx(ctx, tx, normalized, generationID, authorization)
		if err != nil {
			return err
		}
		pdf, err := validateEmailPDFPublication(ctx, tx, normalized, build)
		if err != nil {
			return err
		}
		allEmailPDF = allEmailPDF && pdf != nil
		if authorization != nil {
			if err := s.authorizeRenditionPublicationTx(ctx, tx, build, authorization); err != nil {
				return err
			}
		}
		if err := insertRenditionAttachmentAndHeadTx(ctx, tx, normalized, pair.head, s.postgresSchema != ""); err != nil {
			return err
		}
	}
	if allEmailPDF {
		return nil
	}
	if err := validateLexicalPublicationTx(ctx, tx, generationID); err != nil {
		return err
	}
	return s.publishLexicalHeadTx(ctx, tx, generationID)
}

// validateLexicalPublicationTx proves that generationID may become the
// lexical head. Full validation reads every segment the generation serves,
// so doing it on every publication makes each one slower as the vault grows.
// A generation that extends the current head on the head's stream shares the
// builds the head was validated with. Only the builds after the head's cutoff
// are read again, and current rendition heads are checked by membership.
// validateRenditionPublicationTx has already checked the exact text of the
// builds this publication makes current. Any other generation is validated
// in full.
func validateLexicalPublicationTx(ctx context.Context, tx *sql.Tx, generationID string) error {
	generation, streamID, err := readLexicalGenerationTx(ctx, tx, generationID)
	if errors.Is(err, ErrNotFound) {
		return fmt.Errorf("lexical generation %s: %w", generationID, ErrNotFound)
	}
	if err != nil {
		return err
	}
	var headID string
	err = tx.QueryRowContext(ctx,
		`SELECT generation_id FROM rendition_lexical_heads WHERE singleton=1`).Scan(&headID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("reading current lexical head: %w", err)
	}
	if err == nil {
		head, headStreamID, err := readLexicalGenerationTx(ctx, tx, headID)
		if err != nil {
			return err
		}
		if headStreamID == streamID && head.BuildCount <= generation.BuildCount {
			if err := validateLexicalStreamTx(ctx, tx, generation, streamID, head); err != nil {
				return err
			}
			return validateLexicalStreamCoversCurrentHeadsTx(ctx, tx, generation, streamID)
		}
	}
	if err := validateLexicalStreamTx(ctx, tx, generation, streamID, LexicalGeneration{}); err != nil {
		return err
	}
	return validateLexicalGenerationCoversCurrentHeadsTx(ctx, tx, generationID)
}

// validateLexicalStreamCoversCurrentHeadsTx proves that every current
// rendition head's build is a member of generation, without reading text.
func validateLexicalStreamCoversCurrentHeadsTx(
	ctx context.Context, tx *sql.Tx, generation LexicalGeneration, streamID string,
) error {
	var missing string
	err := tx.QueryRowContext(ctx, `
		SELECT a.build_id FROM rendition_heads h
		JOIN rendition_attachments a ON a.attachment_id=h.attachment_id
		WHERE NOT EXISTS (SELECT 1 FROM rendition_lexical_stream_builds b
		                  WHERE b.stream_id=$1 AND b.build_id=a.build_id AND b.ordinal<=$2)
		ORDER BY a.build_id LIMIT 1`, streamID, generation.BuildCount).Scan(&missing)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("checking lexical generation %s coverage: %w", generation.ID, err)
	}
	return fmt.Errorf("lexical generation %s does not cover published rendition build %s (current rendition head build): %w",
		generation.ID, missing, ErrLexicalGenerationStale)
}

// validateRenditionPublicationTx proves that one attachment names an exact
// build whose source, profile, artifacts, and lexical rows all agree with the
// catalog and the generation about to become the head.
func validateRenditionPublicationTx(
	ctx context.Context, tx *sql.Tx, normalized RenditionAttachmentRecord, generationID string,
	authorization *providerPublicationAuthorization,
) (RenditionBuildRecord, error) {
	build, err := loadRenditionBuild(ctx, tx, normalized.BuildID)
	if err != nil {
		return build, fmt.Errorf("reading rendition build %s: %w", normalized.BuildID, err)
	}
	if build.VaultID != normalized.VaultID {
		return build, errors.New("rendition attachment and build belong to different vaults")
	}
	if build.RenditionRequestFingerprint != normalized.Profile.RenditionRequestFingerprint ||
		build.EvidenceLexicalFingerprint != normalized.Profile.EvidenceLexicalFingerprint {
		return build, errors.New("rendition attachment profile does not match build component identity")
	}
	if authorization != nil &&
		(authorization.operationChecksum != build.AuthorizationChecksum ||
			authorization.sourceSHA256 != build.SourceSHA256 ||
			authorization.renditionRequestFingerprint != build.RenditionRequestFingerprint) {
		return build, errors.New("provider authorization does not match rendition build operation")
	}
	if err := validateRenditionArtifactRolesForProfile(normalized.Profile, build); err != nil {
		return build, err
	}
	var sourceSHA256 string
	if err := tx.QueryRowContext(ctx,
		`SELECT blob_hash FROM content_versions WHERE version_id=$1`, normalized.ContentVersionID,
	).Scan(&sourceSHA256); errors.Is(err, sql.ErrNoRows) {
		return build, fmt.Errorf("content version %s: %w", normalized.ContentVersionID, ErrNotFound)
	} else if err != nil {
		return build, fmt.Errorf("reading content version %s: %w", normalized.ContentVersionID, err)
	}
	if sourceSHA256 != build.SourceSHA256 {
		return build, errors.New("rendition attachment source does not match content version")
	}
	suppressed, err := derivativeAttachmentSuppressedTx(
		ctx, tx, build.SourceSHA256, normalized.ContentVersionID,
		normalized.Profile.Fingerprint, build.ID)
	if err != nil {
		return build, fmt.Errorf("checking rendition attachment purge suppression: %w", err)
	}
	if suppressed {
		return build, fmt.Errorf("rendition attachment for build %s has an active purge suppression", build.ID)
	}
	if err := validateRenditionBuildStateTx(ctx, tx, build.ID); err != nil {
		return build, err
	}
	var containsBuild bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM rendition_lexical_generation_builds
		WHERE generation_id=$1 AND build_id=$2
	)`, generationID, build.ID).Scan(&containsBuild); err != nil {
		return build, fmt.Errorf("checking lexical generation %s build membership: %w", generationID, err)
	}
	if !containsBuild {
		return build, fmt.Errorf("lexical generation %s does not exactly contain build %s",
			generationID, build.ID)
	}
	expectedBuildRows, err := readCatalogLexicalManifestRowsTx(ctx, tx, build.ID)
	if err != nil {
		return build, err
	}
	indexedBuildRows, err := readLexicalManifestRowsTx(ctx, tx, generationID, build.ID)
	if err != nil {
		return build, err
	}
	if len(indexedBuildRows) != len(expectedBuildRows) ||
		lexicalManifestDigest(indexedBuildRows) != lexicalManifestDigest(expectedBuildRows) {
		return build, fmt.Errorf("lexical generation %s does not exactly contain build %s",
			generationID, build.ID)
	}
	return build, nil
}

// authorizeRenditionPublicationTx binds a provider-authorized publication to
// the consent that admitted the provider call and records the operation.
func (s *Store) authorizeRenditionPublicationTx(
	ctx context.Context, tx *sql.Tx, build RenditionBuildRecord,
	authorization *providerPublicationAuthorization,
) error {
	authority, err := normalizeConsentAuthority(authorization.consent)
	if err != nil {
		return err
	}
	if !slices.Equal(authority.inputs, []string{authorization.inputClass}) {
		return errors.New("processing consent input classes do not match rendition build input")
	}
	retained := make([]string, len(build.Artifacts))
	for index, artifact := range build.Artifacts {
		retained[index] = artifact.Role
	}
	slices.Sort(retained)
	retained = slices.Compact(retained)
	if !slices.Equal(authority.retained, retained) {
		return errors.New("processing consent retained artifact classes do not match rendition build artifacts")
	}
	if _, err := s.authorizeProviderOperationTx(
		ctx, tx, authorization.consent, Now().UTC(),
	); err != nil {
		return fmt.Errorf("authorizing rendition publication: %w", err)
	}
	return nil
}

// insertRenditionAttachmentAndHeadTx records the immutable attachment, or
// proves an existing one names the same metadata, then moves the head.
func insertRenditionAttachmentAndHeadTx(
	ctx context.Context, tx *sql.Tx, normalized RenditionAttachmentRecord, head RenditionHeadRecord, postgres bool,
) error {
	result, err := tx.ExecContext(ctx, `
			INSERT INTO rendition_attachments(
				attachment_id,vault_uid,content_version_id,build_id,profile_fingerprint,
				retention_disclosure_fingerprint,attachment_policy_fingerprint,
				consent_fingerprint,rendition_disclosure_fingerprint,trust_boundary,attached_at
			) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11) ON CONFLICT DO NOTHING`,
		normalized.ID, normalized.VaultID, normalized.ContentVersionID, normalized.BuildID,
		normalized.Profile.Fingerprint, normalized.Profile.RetentionDisclosureFingerprint,
		normalized.Profile.AttachmentPolicyFingerprint, normalized.Profile.ConsentFingerprint,
		normalized.Profile.RenditionDisclosureFingerprint, storedString(postgres, normalized.Profile.TrustBoundary),
		normalized.AttachedAt)
	if err != nil {
		return fmt.Errorf("inserting rendition attachment %s: %w", normalized.ID, err)
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("checking rendition attachment %s insertion: %w", normalized.ID, err)
	}
	if inserted == 0 {
		stored, err := loadRenditionAttachment(ctx, tx, normalized.ID)
		if err != nil {
			return fmt.Errorf("reading rendition attachment %s: %w", normalized.ID, err)
		}
		// A deterministic attachment may be republished after a later head
		// superseded it. The first observation keeps its timestamp.
		normalized.AttachedAt = stored.AttachedAt
		if !reflect.DeepEqual(stored, normalized) {
			return fmt.Errorf("rendition attachment %s names different immutable metadata", normalized.ID)
		}
	}
	if binding, err := emailPDFBinding(normalized.Profile); err != nil {
		return err
	} else if binding != nil {
		if inserted != 0 {
			return recordProcessedTx(ctx, tx, normalized.ContentVersionID, "")
		}
		return nil
	}
	if err := publishRenditionHeadTx(ctx, tx, head, postgres); err != nil {
		return err
	}
	if _, err := deleteEmbeddingHeadsTx(ctx, tx, postgres, `content_version_id=$1 AND profile_fingerprint=$2 AND EXISTS (
			SELECT 1 FROM embedding_sets s
			JOIN embedding_input_generations g ON g.generation_id=s.input_generation_id
			WHERE s.embedding_set_id=embedding_heads.embedding_set_id
			  AND g.attachment_id IS NOT NULL AND g.attachment_id<>$3
		)`, head.ContentVersionID, head.ProcessingProfileFingerprint, head.AttachmentID); err != nil {
		return fmt.Errorf("revoking stale chunk embedding heads: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM embedding_failures
		WHERE content_version_id=$1 AND profile_fingerprint=$2
		  AND attachment_id<>'' AND attachment_id<>$3`,
		head.ContentVersionID, head.ProcessingProfileFingerprint, head.AttachmentID); err != nil {
		return fmt.Errorf("clearing stale chunk embedding failures: %w", err)
	}
	return nil
}

func validateLexicalGenerationCoversCurrentHeadsTx(
	ctx context.Context, tx metadataQuerier, generationID string,
) error {
	buildIDs, err := currentRenditionHeadBuildIDsTx(ctx, tx)
	if err != nil {
		return err
	}
	generationBuildIDs, err := lexicalGenerationBuildIDsTx(ctx, tx, generationID)
	if err != nil {
		return err
	}
	generationBuildSet := stringSet(generationBuildIDs)
	for _, buildID := range buildIDs {
		if _, ok := generationBuildSet[buildID]; !ok {
			return fmt.Errorf("lexical generation %s does not cover published rendition build %s (current rendition head build): %w",
				generationID, buildID, ErrLexicalGenerationStale)
		}
		expected, err := readCatalogLexicalManifestRowsTx(ctx, tx, buildID)
		if err != nil {
			return err
		}
		indexed, err := readLexicalManifestRowsTx(ctx, tx, generationID, buildID)
		if err != nil {
			return err
		}
		if len(indexed) != len(expected) || lexicalManifestDigest(indexed) != lexicalManifestDigest(expected) {
			return fmt.Errorf("lexical generation %s does not exactly contain current rendition head build %s",
				generationID, buildID)
		}
	}
	return nil
}

func currentRenditionHeadBuildIDsTx(
	ctx context.Context, tx metadataQuerier,
) (_ []string, retErr error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT a.build_id
		FROM rendition_heads h
		JOIN rendition_attachments a ON a.attachment_id=h.attachment_id
		ORDER BY a.build_id`)
	if err != nil {
		return nil, fmt.Errorf("reading current rendition head builds: %w", err)
	}
	defer func() { retErr = errors.Join(retErr, rows.Close()) }()
	var buildIDs []string
	for rows.Next() {
		var buildID string
		if err := rows.Scan(&buildID); err != nil {
			return nil, fmt.Errorf("scanning current rendition head build: %w", err)
		}
		buildIDs = append(buildIDs, buildID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading current rendition head builds: %w", err)
	}
	return buildIDs, nil
}

// ftsQuery converts free-form user input into a safe FTS5 query: each
// whitespace-separated term becomes a quoted prefix term. Embedded double
// quotes are doubled per FTS5 string syntax.
func ftsQuery(input string) string {
	var terms []string
	for t := range strings.FieldsSeq(input) {
		// Fields are non-empty; the fixed literal analyzer has no other
		// failure mode. Keep DocBank's prefix operator outside its quotes.
		prepared, _ := lexical.Literal().PrepareLiteral(t)
		terms = append(terms, prepared.Match+"*")
	}
	return strings.Join(terms, " ")
}

// SearchRequiredTerms returns the terms required by ordinary lexical search.
func SearchRequiredTerms(query string) []string {
	_, terms, _ := prepareSearch(query)
	return terms
}

func analyzeSearch(query string) (lexical.Natural, string, error) {
	quotes := strings.NewReplacer("“", `"`, "”", `"`, "„", `"`).Replace(query)
	if strings.Count(quotes, `"`)%2 != 0 {
		return lexical.Natural{}, quotes, errors.New("query requires literal analysis")
	}
	analyzer := lexical.Literal()
	natural, err := analyzer.PrepareNatural(query)
	if err != nil {
		return lexical.Natural{}, quotes, fmt.Errorf("analyze search query: %w", err)
	}
	wordless := func(r rune) bool { return unicode.IsPunct(r) || unicode.IsSymbol(r) || unicode.IsSpace(r) }
	// Keep question words when the phrases contain only common or question words.
	if len(natural.Phrases) > 0 && len(natural.Words) == 0 {
		phrases := strings.ToLower(strings.Join(natural.Phrases, " "))
		words := strings.FieldsFunc(phrases, func(r rune) bool {
			return r != '\'' && r != '’' && wordless(r)
		})
		// A quoted term keeps Kit from restoring words it would otherwise drop.
		probe, _ := analyzer.PrepareNatural(`"x" ` + strings.Join(words, " "))
		if len(probe.Words) == 0 {
			var unquoted []string
			for i, part := range strings.Split(quotes, `"`) {
				if i%2 == 0 {
					unquoted = append(unquoted, part)
				}
			}
			prepared, _ := analyzer.PrepareNatural(strings.Join(unquoted, " "))
			natural.Words = prepared.Words
			if slices.ContainsFunc(strings.FieldsFunc(phrases, wordless), func(word string) bool { return !lexical.IsStopWord(word) }) {
				natural.Words = slices.DeleteFunc(natural.Words, func(term lexical.Term) bool { return lexical.IsStopWord(term.Text) })
			}
		}
	}
	return natural, quotes, nil
}

func prepareSearch(query string) (string, []string, bool) {
	natural, quotes, err := analyzeSearch(query)
	if err != nil {
		return ftsQuery(query), strings.Fields(query), false
	}
	return sqliteNaturalExpression(natural, quotes)
}

func sqliteNaturalExpression(natural lexical.Natural, quotes string) (string, []string, bool) {
	analyzer := lexical.Literal()
	wordless := func(r rune) bool { return unicode.IsPunct(r) || unicode.IsSymbol(r) || unicode.IsSpace(r) }
	var groups, terms []string
	typed := strings.Fields(strings.ReplaceAll(strings.ToLower(quotes), `"`, " "))
	for _, word := range natural.Words {
		var forms []string
		for _, form := range word.Forms {
			literal, _ := analyzer.PreparePhrase(form)
			match := literal.Match
			if slices.ContainsFunc(typed, func(t string) bool { return strings.TrimFunc(t, wordless) == form }) {
				match += "*"
			}
			forms = append(forms, match)
		}
		groups = append(groups, "("+strings.Join(forms, " OR ")+")")
		terms = append(terms, word.Text)
	}
	for _, phrase := range natural.Phrases {
		literal, _ := analyzer.PreparePhrase(phrase)
		groups = append(groups, literal.Match)
		terms = append(terms, `"`+phrase+`"`)
	}
	return strings.Join(groups, " AND "), terms, len(natural.Phrases) > 0
}

// nameSearchCandidates leaves filtering and name-based ties to the outer
// query. A candidate cutoff here would discard eligible equal-score names.
func nameSearchCandidates(match string) (sqlquery.Query, error) {
	helper, err := sqlitefts.New(sqlitefts.WithIndexTable("nodes_fts"), sqlitefts.WithIndexKey("rowid"),
		sqlitefts.WithSourceTable("nodes"), sqlitefts.WithSourceKey("id"))
	if err != nil {
		return sqlquery.Query{}, fmt.Errorf("configure name search: %w", err)
	}
	query, err := helper.Build(sqlitefts.Request{Match: match, CandidateLimit: math.MaxInt})
	if err != nil {
		return sqlquery.Query{}, fmt.Errorf("build name search: %w", err)
	}
	return query, nil
}

func nameSearchPageSQL(names, filter string) string {
	// CROSS JOIN leads from name hits; paging first loads full metadata only for the selected hits.
	return `WITH name_matches AS (` + names + `), name_page AS (
		SELECT n.id,name_matches.score,n.name FROM name_matches CROSS JOIN ` + nodeFrom + `
		WHERE name_matches.doc_key=n.id AND n.trashed_at IS NULL ` + filter + `
		ORDER BY name_matches.score DESC,n.name,n.id LIMIT ?
	) SELECT ` + nodeCols + ` FROM name_page CROSS JOIN ` + nodeFrom + `
		WHERE n.id=name_page.id
		ORDER BY name_page.score DESC,name_page.name,name_page.id`
}

// SearchPage returns live name matches in their established order, followed
// by content-only matches. Keeping the two ranks separate preserves the
// deterministic name-search contract: enabling extraction never reorders or
// hides a filename match that the same limit returned before.
func (s *Store) SearchPage(ctx context.Context, query string, limit int) ([]SearchHit, bool, error) {
	return s.SearchPageWithOptions(ctx, query, limit, SearchOptions{})
}

// SearchPageWithOptions returns live matches that satisfy every requested
// filter. Blank queries select a filter-only page; other queries rank name
// matches before content matches.
func (s *Store) SearchPageWithOptions(
	ctx context.Context, query string, limit int, opts SearchOptions,
) ([]SearchHit, bool, error) {
	if limit <= 0 {
		limit = 50
	}
	var err error
	opts, err = s.NormalizeSearchOptions(ctx, opts)
	if err != nil {
		return nil, false, err
	}
	fq, _, _ := prepareSearch(query)
	textTerms := prepareContentTerms(query, fq)
	if SearchNeedsQuery(query, opts) {
		return nil, false, ErrSearchQueryRequired
	}
	if fq == "" {
		return s.searchFilterPage(ctx, limit, opts)
	}
	if s.postgresSchema != "" {
		candidates, truncated, err := s.searchExplainedLexicalCandidates(ctx, query, fq, textTerms, limit, opts, false, true)
		if err != nil {
			return nil, false, err
		}
		hits := make([]SearchHit, len(candidates))
		for i, candidate := range candidates {
			hits[i] = SearchHit{Node: candidate.Node, Path: candidate.Path, Match: candidate.Match}
		}
		return hits, truncated, nil
	}
	nameFilterSQL, filterSQL, _, filterArgs := searchCandidateFiltersSQL(opts)
	names, err := nameSearchCandidates(fq)
	if err != nil {
		return nil, false, err
	}
	nameArgs := names.Args
	nameArgs = append(nameArgs, filterArgs...)
	nameArgs = append(nameArgs, limit+1)
	rows, err := s.db.QueryContext(ctx, nameSearchPageSQL(names.SQL, nameFilterSQL), nameArgs...)
	if err != nil {
		return nil, false, fmt.Errorf("searching %q: %w", query, err)
	}
	nameHits, err := scanSearchRows(rows, SearchMatchName, query)
	if err != nil {
		return nil, false, err
	}
	if len(nameHits) > limit {
		nameHits = nameHits[:limit]
		if err := s.addSearchPaths(ctx, nameHits); err != nil {
			return nil, false, err
		}
		return nameHits, true, nil
	}

	seen := make(map[int64]struct{}, len(nameHits))
	for _, hit := range nameHits {
		seen[hit.Node.ID] = struct{}{}
	}
	remaining := limit - len(nameHits)
	var contentHits []SearchHit
	queryContent := func(queryer metadataQuerier, generationID string) error {
		if filterSQL == "" {
			contentHits, err = leadingContentHits(ctx, queryer, query, textTerms, generationID, seen, remaining+1)
			return err
		}
		// Over-fetch by the name set so overlap cannot conceal truncation.
		cte, from, rank, contentArgs := contentSearchMatches(textTerms, generationID, nil)
		contentQuery := `WITH ` + cte + ` SELECT ` + nodeCols + ` FROM ` + from + ` WHERE n.trashed_at IS NULL ` + filterSQL + ` ORDER BY ` + rank + `,n.name,n.id LIMIT ?`
		contentArgs = append(contentArgs, filterArgs...)
		contentArgs = append(contentArgs, remaining+len(nameHits)+1)
		rows, err := queryer.QueryContext(ctx, contentQuery, contentArgs...)
		if err != nil {
			return fmt.Errorf("searching extracted content for %q: %w", query, err)
		}
		contentHits, err = scanSearchRows(rows, SearchMatchContent, query)
		return err
	}
	err = s.withLexicalGenerationRead(ctx, func(
		queryer metadataQuerier, generation LexicalGeneration,
	) error {
		return queryContent(queryer, generation.ID)
	})
	if err != nil {
		return nil, false, err
	}
	filtered := contentHits
	if filterSQL != "" {
		filtered = contentHits[:0]
		for _, hit := range contentHits {
			if _, exists := seen[hit.Node.ID]; exists {
				continue
			}
			filtered = append(filtered, hit)
		}
	}
	truncated := len(filtered) > remaining
	if truncated {
		filtered = filtered[:remaining]
	}
	hits := make([]SearchHit, 0, len(nameHits)+len(filtered))
	hits = append(hits, nameHits...)
	hits = append(hits, filtered...)
	if err := s.addSearchPaths(ctx, hits); err != nil {
		return nil, false, err
	}
	return hits, truncated, nil
}

// withSearchOptionsTx binds photo predicates to the read snapshot consuming them.
// The generation lease also keeps publication from collecting their FTS rows.
func (s *Store) withSearchOptionsTx(ctx context.Context, opts SearchOptions, fn func(*sql.Tx, SearchOptions) error) error {
	return s.withReadTx(ctx, func(tx *sql.Tx) (retErr error) {
		if opts.PhotoScope != nil {
			lease, err := s.acquireLexicalGeneration(ctx, tx)
			if err != nil && !errors.Is(err, ErrNotFound) {
				return err
			}
			if lease != nil {
				defer func() { retErr = errors.Join(retErr, lease.Release()) }()
			}
		}
		if opts.PhotoScope != nil {
			request := *opts.PhotoScope
			request.Query.Syntax = "advanced"
			var err error
			if opts.photoFilter, err = s.photoSearchFragment(ctx, tx, request); err != nil {
				return err
			}
			if opts.PhotoLexicalQuery != nil {
				request.Query = *opts.PhotoLexicalQuery
				if opts.photoLexical, err = s.photoSearchFragment(ctx, tx, request); err != nil {
					return err
				}
			}
		}

		return fn(tx, opts)
	})
}

// photoSearchFragment compiles one photo query as lexical node membership.
func (s *Store) photoSearchFragment(ctx context.Context, queryer metadataQuerier, request PhotoBrowseRequest) (compiledQueryFragment, error) {
	request.Query.Mode = querypkg.ModeLexical
	compiled, err := (queryCompiler{photoDisplayMetadata: true, photoHidden: request.Hidden}).compile(ctx, request.Query, queryResolver{q: queryer, postgres: s.postgresSchema != ""})
	if err != nil {
		return compiledQueryFragment{}, err
	}
	generation, err := readActiveLexicalGeneration(ctx, queryer)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return compiledQueryFragment{}, err
	}
	scope, err := newPhotoBrowseScope(ctx, queryer, compiled, generation.ID, request.Coverage, request.Hidden)
	if err != nil {
		return compiledQueryFragment{}, err
	}
	statement, args, err := scope.bindFragment(`SELECT n.id FROM ` + photoJoins(photoBrowseDisplayFrom, compiled.postgres) + ` WHERE ` + scope.where())
	return compiledQueryFragment{sql: statement, args: args}, err
}

// MaxSearchUnderPathBytes bounds folder paths before lookup or allocation.
const MaxSearchUnderPathBytes = 16384

// ErrInvalidSearchScope reports conflicting or malformed directory selectors.
var ErrInvalidSearchScope = errors.New("invalid search directory scope")

// ValidateSearchDirectoryScope validates selectors without resolving a path.
// Clients use this same check while the daemon owns directory lookup.
func ValidateSearchDirectoryScope(nodeID int64, path string) error {
	if nodeID < 0 {
		return fmt.Errorf("%w: search directory node ID must be positive", ErrInvalidSearchScope)
	}
	if path == "" {
		return nil
	}
	if nodeID != 0 {
		return fmt.Errorf("%w: under_path and under_node_id are mutually exclusive", ErrInvalidSearchScope)
	}
	if len(path) > MaxSearchUnderPathBytes || !strings.HasPrefix(path, "/") {
		return fmt.Errorf("%w: under_path must start with / and be at most %d bytes", ErrInvalidSearchScope, MaxSearchUnderPathBytes)
	}
	return nil
}

// NormalizeSearchOptions validates scope identities and returns canonical filters.
func (s *Store) NormalizeSearchOptions(ctx context.Context, opts SearchOptions) (SearchOptions, error) {
	return s.normalizeSearchOptionsWithQuerier(ctx, s.db, opts)
}

func (s *Store) normalizeSearchOptionsWithQuerier(
	ctx context.Context, queryer rowQuerier, opts SearchOptions,
) (SearchOptions, error) {
	if err := ValidateSearchDirectoryScope(opts.UnderNodeID, opts.UnderPath); err != nil {
		return SearchOptions{}, err
	}
	if opts.PDFFilter != "" {
		predicate, err := compilePDFFilter(ctx, opts.PDFFilter, s.postgresSchema != "")
		if err != nil {
			return SearchOptions{}, err
		}
		opts.pdfPredicate = predicate
	}
	if fenceLimit := s.searchSourceFenceLimit(); len(opts.ContentVersionIDs) > fenceLimit {
		return SearchOptions{}, fmt.Errorf("search source fence exceeds %d content versions",
			fenceLimit)
	}
	if len(opts.ContentVersionIDs) != 0 {
		ids := slices.Clone(opts.ContentVersionIDs)
		sort.Strings(ids)
		for index, id := range ids {
			if err := validateUUIDv4(id); err != nil {
				return SearchOptions{}, errors.New("search source fence contains an invalid content version ID")
			}
			if index > 0 && ids[index-1] == id {
				return SearchOptions{}, errors.New("search source fence contains a duplicate content version ID")
			}
		}
		opts.ContentVersionIDs = ids
	}
	if opts.TagID != "" {
		if err := validateUUIDv4(opts.TagID); err != nil {
			return SearchOptions{}, fmt.Errorf("search tag %q: %w", opts.TagID, ErrNotFound)
		}
		// Scope validation needs the definition, not its assignment count.
		var exists bool
		if err := queryer.QueryRowContext(ctx,
			`SELECT EXISTS(SELECT 1 FROM tags WHERE id=$1)`, opts.TagID).Scan(&exists); err != nil {
			return SearchOptions{}, fmt.Errorf("search tag %q: %w", opts.TagID, err)
		}
		if !exists {
			return SearchOptions{}, fmt.Errorf("search tag %q: %w", opts.TagID, ErrNotFound)
		}
	}
	normalizedMIME, err := NormalizeSearchMIMEType(opts.MIMEType)
	if err != nil {
		return SearchOptions{}, err
	}
	opts.MIMEType = normalizedMIME
	var directory Node
	if opts.UnderPath != "" {
		directory, err = s.nodeByPath(ctx, queryer, opts.UnderPath)
		if err != nil {
			if errors.Is(err, ErrInvalidName) {
				return SearchOptions{}, fmt.Errorf("%w: %s", ErrInvalidSearchScope, err.Error())
			}
			return SearchOptions{}, err
		}
		opts.UnderNodeID = directory.ID
		// Canonical options retain only the resolved identity, so downstream
		// normalization can validate them again without conflicting selectors.
		opts.UnderPath = ""
	} else if opts.UnderNodeID != 0 {
		directory, err = nodeByIDQuery(ctx, queryer, opts.UnderNodeID)
		if err != nil {
			return SearchOptions{}, fmt.Errorf("search directory node %d: %w", opts.UnderNodeID, err)
		}
	}
	if opts.UnderNodeID != 0 {
		if directory.TrashedAt != nil {
			return SearchOptions{}, fmt.Errorf("search directory node %d is trashed: %w",
				opts.UnderNodeID, ErrNotFound)
		}
		if !directory.IsDir() {
			return SearchOptions{}, fmt.Errorf("search scope node %d: %w", opts.UnderNodeID, ErrNotDir)
		}
	}
	modifiedSince, modifiedBefore, err := NormalizeSearchTimeBounds(
		opts.ModifiedSince, opts.ModifiedBefore,
	)
	if err != nil {
		return SearchOptions{}, err
	}
	opts.ModifiedSince = modifiedSince
	opts.ModifiedBefore = modifiedBefore
	return opts, nil
}

// searchFilterPage selects the limited page before walking its ancestry, so
// result data and paths come from one read snapshot without per-hit queries.
func (s *Store) searchFilterPage(
	ctx context.Context, limit int, opts SearchOptions,
) ([]SearchHit, bool, error) {
	filterSQL, args := searchFilterSQL(opts, s.postgresSchema != "", 0)
	args = append(args, limit+1)
	limitParameter := "?"
	if s.postgresSchema != "" {
		limitParameter = "$" + strconv.Itoa(len(args))
	}
	rows, err := s.db.QueryContext(ctx, `
		WITH RECURSIVE page AS (
			SELECT n.id, n.parent_id, n.name, n.modified_at
			FROM `+nodeFrom+`
			WHERE n.trashed_at IS NULL AND n.parent_id IS NOT NULL
			  `+filterSQL+`
			ORDER BY n.modified_at DESC, n.name, n.id
			LIMIT `+limitParameter+`
		), ancestry(node_id, id, parent_id, path) AS (
			SELECT id, id, parent_id, name FROM page
			UNION ALL
			SELECT a.node_id, n.id, n.parent_id,
			       CASE WHEN n.name = '' THEN '/' || a.path ELSE n.name || '/' || a.path END
			FROM nodes n JOIN ancestry a ON n.id = a.parent_id
		)
		SELECT `+nodeCols+`, paths.path
		FROM `+nodeFrom+`
		JOIN page ON page.id = n.id
		JOIN ancestry paths ON paths.node_id = n.id AND paths.parent_id IS NULL
		ORDER BY page.modified_at DESC, page.name, page.id`, args...)
	if err != nil {
		return nil, false, fmt.Errorf("searching filters: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var hits []SearchHit
	for rows.Next() {
		hit := SearchHit{Match: SearchMatchFilter}
		n := &hit.Node
		if err := rows.Scan(&n.ID, &n.ParentID, &n.Name, &n.Kind,
			&n.CurrentVersionID, &n.BlobHash, &n.MD5, &n.Size, &n.MimeType,
			&n.Revision, &n.CreatedAt, &n.ModifiedAt, &n.TrashedAt, &hit.Path); err != nil {
			return nil, false, fmt.Errorf("scanning search filters: %w", err)
		}
		hits = append(hits, hit)
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("searching filters: %w", err)
	}
	truncated := len(hits) > limit
	if truncated {
		hits = hits[:limit]
	}
	return hits, truncated, nil
}

// Text search already selects candidates. Probe their memberships instead of
// collecting every node with the tag or turning a version fence into an index
// range loop over rendition_attachments_build for each FTS match.
func searchCandidateFiltersSQL(opts SearchOptions) (names, content, rendition string, args []any) {
	tagID := opts.TagID
	versionIDs := opts.ContentVersionIDs
	opts.TagID = ""
	opts.ContentVersionIDs = nil
	filter, args := searchFilterSQL(opts, false, 0)
	names, content, rendition = filter, filter, filter
	if len(versionIDs) != 0 {
		encoded, err := json.Marshal(versionIDs)
		if err != nil {
			panic(err)
		}
		// Unary + disables index-range transfer onto rendition_attachments_build
		// (build_id, content_version_id), leaving a Bloom-filtered per-row check.
		// Published rendition queries filter on a.content_version_id directly from
		// the index before touching rendition_heads, content_versions, or nodes.
		names += ` AND +cv.version_id IN (SELECT value FROM json_each(?))`
		content += ` AND +cv.version_id IN (SELECT value FROM json_each(?))`
		rendition += ` AND +a.content_version_id IN (SELECT value FROM json_each(?))`
		args = append(args, string(encoded))
	}
	if tagID == "" {
		return names, content, rendition, args
	}
	// Key the membership join by the name candidate so it can precede file metadata.
	names += ` AND EXISTS (
		SELECT 1 FROM node_tags WHERE node_id=name_matches.doc_key AND tag_id=?
	)`
	// LIMIT keeps the content probe from becoming a join after file metadata.
	tagClause := ` AND EXISTS (
		SELECT 1 FROM node_tags WHERE node_id=n.id AND tag_id=? LIMIT 1
	)`
	return names, content + tagClause, rendition + tagClause, append(args, tagID)
}

func searchFilterSQL(opts SearchOptions, postgres bool, offset int) (string, []any) {
	var (
		clauses []string
		args    []any
	)
	parameter := func() string {
		if !postgres {
			return "?"
		}
		return "$" + strconv.Itoa(offset+len(args)+1)
	}
	dialect := metadataJSONDialect{postgres}
	if opts.PDFFilter != "" {
		predicate := opts.pdfPredicate.sql
		if postgres {
			predicate = bindCompiledPostgresRead(predicate, offset)
		}
		clauses = append(clauses, "AND ("+predicate+")")
		args = append(args, opts.pdfPredicate.args...)
	}
	if opts.SourcePresent {
		clauses = append(clauses, "AND "+sourcePresentSQL)
	}
	if opts.photoFilter.sql != "" {
		filter := opts.photoFilter.sql
		if postgres {
			filter = bindCompiledPostgresRead(filter, offset+len(args))
		}
		clauses = append(clauses, `AND n.id IN (`+filter+`)`)
		args = append(args, opts.photoFilter.args...)
	}
	if len(opts.SelectedBuilds) != 0 {
		encoded, err := json.Marshal(opts.SelectedBuilds)
		if err != nil {
			panic(err)
		}
		if postgres {
			clauses = append(clauses, `AND cv.version_id IN (SELECT value->>'content_version_id' FROM json_array_elements(`+parameter()+`::json))`)
		} else {
			clauses = append(clauses, `AND cv.version_id IN (SELECT json_extract(value,'$.content_version_id') FROM json_each(`+parameter()+`))`)
		}
		args = append(args, string(encoded))
	}
	if len(opts.ContentVersionIDs) != 0 {
		encoded, err := json.Marshal(opts.ContentVersionIDs)
		if err != nil {
			panic(err)
		}
		clauses = append(clauses, `AND cv.version_id IN (
			SELECT value FROM `+dialect.arrayValues(parameter())+`
		)`)
		args = append(args, string(encoded))
	}
	if opts.TagID != "" {
		clauses = append(clauses, `AND n.id IN (
			SELECT node_id FROM node_tags WHERE tag_id=`+parameter()+`
		)`)
		args = append(args, opts.TagID)
	}
	if opts.MIMEType != "" {
		clauses = append(clauses, `AND `+mimeBaseSQL(postgres, "cv.mime_type")+`=`+parameter())
		args = append(args, opts.MIMEType)
	}
	if opts.UnderNodeID != 0 {
		// Only directories can parent a result. Keep files out of the recursive
		// scope and match the immediate parent, so the scope itself stays excluded.
		// Trash marks whole subtrees; restore reattaches them under a live parent.
		// Live directories therefore suffice and use nodes_live_children.
		clauses = append(clauses, `AND n.parent_id IN (
			WITH RECURSIVE directories(id) AS (
				SELECT CAST(`+parameter()+` AS BIGINT)
				UNION ALL
				SELECT child.id FROM nodes child
				JOIN directories parent ON child.parent_id=parent.id
				WHERE child.kind='dir' AND child.trashed_at IS NULL
			)
			SELECT id FROM directories
		)`)
		args = append(args, opts.UnderNodeID)
	}
	if opts.ModifiedSince != "" {
		clauses = append(clauses, `AND n.modified_at>=`+parameter()+``)
		args = append(args, opts.ModifiedSince)
	}
	if opts.ModifiedBefore != "" {
		clauses = append(clauses, `AND n.modified_at<`+parameter()+``)
		args = append(args, opts.ModifiedBefore)
	}
	return strings.Join(clauses, "\n"), args
}

// CollapsesPhotoDuplicates reports whether photo retrieval groups copies by content.
func (opts SearchOptions) CollapsesPhotoDuplicates() bool {
	return opts.PhotoScope != nil && opts.PhotoLexicalQuery != nil &&
		opts.PhotoLexicalQuery.Filters.CollapseDuplicates
}

// NormalizeSearchTimeBounds accepts optional absolute RFC3339 timestamps and
// returns canonical UTC bounds. The half-open interval makes adjacent searches
// compose without duplicate boundary results.
func NormalizeSearchTimeBounds(modifiedSince, modifiedBefore string) (string, string, error) {
	since, err := normalizeSearchTimestamp("modified_since", modifiedSince)
	if err != nil {
		return "", "", err
	}
	before, err := normalizeSearchTimestamp("modified_before", modifiedBefore)
	if err != nil {
		return "", "", err
	}
	if since != "" && before != "" && since >= before {
		return "", "", errors.New("modified_since must be earlier than modified_before")
	}
	return since, before, nil
}

func normalizeSearchTimestamp(field, value string) (string, error) {
	if value == "" {
		return "", nil
	}
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return "", fmt.Errorf("%s %q must be an absolute RFC3339 timestamp: %w", field, value, err)
	}
	return parsed.UTC().Format(timestampLayout), nil
}

// NormalizeSearchMIMEType accepts one parameter-free media type and returns
// its canonical base spelling. Stored parameters do not participate in search
// filtering because they describe representation details, not the format.
func NormalizeSearchMIMEType(value string) (string, error) {
	if value == "" {
		return "", nil
	}
	mediaType, params, err := mime.ParseMediaType(value)
	if err != nil {
		return "", fmt.Errorf("search MIME type %q is invalid: %w", value, err)
	}
	// ParseMediaType accepts a bare word such as "pdf", which matches nothing.
	if !strings.Contains(mediaType, "/") {
		return "", fmt.Errorf("search MIME type %q must be type/subtype, such as application/pdf", value)
	}
	if len(params) != 0 {
		return "", fmt.Errorf(
			"search MIME type %q must not include parameters; use %q", value, mediaType,
		)
	}
	if strings.Contains(mediaType, "*") {
		return "", fmt.Errorf("search MIME type %q must not contain wildcards", value)
	}
	return mediaType, nil
}

func scanSearchRows(rows *sql.Rows, match, query string) ([]SearchHit, error) {
	defer func() { _ = rows.Close() }()
	var hits []SearchHit
	for rows.Next() {
		n, err := scanNode(rows)
		if err != nil {
			return nil, err
		}
		hits = append(hits, SearchHit{Node: n, Match: match})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("searching %q: %w", query, err)
	}
	return hits, nil
}

func (s *Store) addSearchPaths(ctx context.Context, hits []SearchHit) error {
	if len(hits) == 0 {
		return nil
	}
	ids := make([]int64, len(hits))
	for i := range hits {
		ids[i] = hits[i].Node.ID
	}
	paths, err := s.pathsOf(ctx, s.db, ids)
	if err != nil {
		return err
	}
	for i := range hits {
		hits[i].Path = paths[i]
	}
	return nil
}

// contentSearchSource shares FTS eligibility between grouped and streaming reads.
func contentSearchSource(terms contentTerms, generation string, profile *string, join string) (from, where string, args []any) {
	if generation == "" {
		predicate := terms.sqliteCondition("content_fts")
		return `content_fts`, predicate.SQL, predicate.Args
	}
	from = `rendition_lexical_fts
  ` + join + ` rendition_attachments a ON a.build_id=rendition_lexical_fts.build_id
  ` + join + ` rendition_heads rh ON rh.content_version_id=a.content_version_id AND rh.profile_fingerprint=a.profile_fingerprint AND rh.attachment_id=a.attachment_id`
	predicate := terms.sqliteCondition("rendition_lexical_fts")
	where = predicate.SQL + ` AND EXISTS (SELECT 1 FROM rendition_lexical_generation_builds gb WHERE gb.generation_id=? AND gb.build_id=rendition_lexical_fts.build_id)`
	args = append(predicate.Args, generation)
	if profile != nil {
		where += ` AND a.profile_fingerprint=?`
		args = append(args, *profile)
	}
	return from, where, args
}

// contentSearchMatches shares retained-text ranking and publication bindings with Photos.
func contentSearchMatches(terms contentTerms, generation string, profile *string) (cte, from, rank string, args []any) {
	source, where, args := contentSearchSource(terms, generation, profile, "JOIN")
	if generation == "" {
		return `matched_blobs AS (SELECT blob_hash,MIN(` + terms.rank("content_fts") + `) best_rank FROM ` + source + ` WHERE ` + where + ` GROUP BY blob_hash)`,
			`matched_blobs mb CROSS JOIN content_versions cv ON cv.blob_hash=mb.blob_hash CROSS JOIN nodes n ON n.id=cv.node_id AND n.current_version_id=cv.version_id JOIN text_searchable_versions tsv ON tsv.version_id=cv.version_id`, `mb.best_rank`, args
	}
	return `matched_versions AS (SELECT a.content_version_id version_id,MIN(` + terms.rank("rendition_lexical_fts") + `) best_rank FROM ` + source + `
  WHERE ` + where + ` GROUP BY a.content_version_id)`,
		`matched_versions mv CROSS JOIN content_versions cv ON cv.version_id=mv.version_id CROSS JOIN nodes n ON n.id=cv.node_id AND n.current_version_id=cv.version_id`, `mv.best_rank`, args
}

type contentHitKey struct {
	id   int64
	name string
	rank float64
}

func compareContentHit(a, b contentHitKey) int {
	if order := cmp.Compare(a.rank, b.rank); order != 0 {
		return order
	}
	if order := cmp.Compare(a.name, b.name); order != 0 {
		return order
	}
	return cmp.Compare(a.id, b.id)
}

// The worst retained key stays at the root, including name and ID rank ties.
type contentHitHeap []contentHitKey

func (h *contentHitHeap) Len() int           { return len(*h) }
func (h *contentHitHeap) Less(i, j int) bool { return compareContentHit((*h)[i], (*h)[j]) > 0 }
func (h *contentHitHeap) Swap(i, j int)      { (*h)[i], (*h)[j] = (*h)[j], (*h)[i] }
func (h *contentHitHeap) Push(x any) {
	key, ok := x.(contentHitKey)
	if !ok {
		panic("store: invalid content hit heap key")
	}
	*h = append(*h, key)
}
func (h *contentHitHeap) Pop() any {
	old := *h
	x := old[len(old)-1]
	*h = old[:len(old)-1]
	return x
}

func leadingContentHits(ctx context.Context, queryer metadataQuerier, query string, terms contentTerms, generation string, seen map[int64]struct{}, n int) ([]SearchHit, error) {
	from, where, args := contentSearchSource(terms, generation, nil, "CROSS JOIN")
	rank, version := terms.rank("rendition_lexical_fts"), `a.content_version_id`
	if generation == "" {
		rank, version = terms.rank("content_fts"), `cv.version_id`
		from += ` CROSS JOIN content_versions cv ON cv.blob_hash=content_fts.blob_hash`
	} else {
		from += ` CROSS JOIN content_versions cv ON cv.version_id=a.content_version_id`
	}
	from += ` CROSS JOIN nodes n ON n.id=cv.node_id AND n.current_version_id=` + version
	if generation == "" {
		from += ` CROSS JOIN text_searchable_versions tsv ON tsv.version_id=cv.version_id`
	}
	streamRows, err := queryer.QueryContext(ctx, `SELECT n.id,n.name,`+rank+` FROM `+from+` WHERE `+where+` AND n.trashed_at IS NULL ORDER BY `+rank, args...)
	if err != nil {
		return nil, fmt.Errorf("streaming content hits: %w", err)
	}
	defer func() { _ = streamRows.Close() }()
	kept := make(contentHitHeap, 0, n)
	members := make(map[int64]struct{}, n)
	for streamRows.Next() {
		var key contentHitKey
		if err := streamRows.Scan(&key.id, &key.name, &key.rank); err != nil {
			return nil, fmt.Errorf("scanning content hit: %w", err)
		}
		if len(kept) == n && key.rank > kept[0].rank {
			break
		}
		if _, exists := seen[key.id]; exists {
			continue
		}
		if _, exists := members[key.id]; exists {
			continue
		}
		if len(kept) < n {
			heap.Push(&kept, key)
		} else if compareContentHit(key, kept[0]) < 0 {
			delete(members, kept[0].id)
			kept[0] = key
			heap.Fix(&kept, 0)
		} else {
			continue
		}
		members[key.id] = struct{}{}
	}
	if err := errors.Join(streamRows.Err(), streamRows.Close()); err != nil {
		return nil, fmt.Errorf("streaming content hits: %w", err)
	}
	slices.SortFunc(kept, compareContentHit)
	ids := make([]int64, len(kept))
	for i, key := range kept {
		ids[i] = key.id
	}
	encoded, err := json.Marshal(ids)
	if err != nil {
		return nil, fmt.Errorf("encoding content hit IDs: %w", err)
	}
	rows, err := queryer.QueryContext(ctx, `SELECT `+nodeCols+` FROM json_each(?) page CROSS JOIN `+nodeFrom+` WHERE n.id=page.value ORDER BY CAST(page.key AS INTEGER)`, string(encoded))
	if err != nil {
		return nil, fmt.Errorf("loading content hits: %w", err)
	}
	return scanSearchRows(rows, SearchMatchContent, query)
}

// photoAssetTextCandidates ranks every member of the asset that owns matching
// evidence. evidenceJoin joins the index to evidence, a photo_files row, and
// extra narrows the evidence further.
func photoAssetTextCandidates(tier int, index, evidenceJoin, extra string) string {
	return ` UNION ALL SELECT member.node_id,` + strconv.Itoa(tier) + ` tier,-bm25(` + index + `) score FROM ` + index + ` ` + evidenceJoin +
		` JOIN nodes sibling ON sibling.id=evidence.node_id JOIN content_versions sibling_version ON sibling_version.version_id=sibling.current_version_id AND sibling_version.node_id=sibling.id` +
		` JOIN photo_files member ON member.asset_id=evidence.asset_id WHERE evidence.role<>'sidecar' AND sibling.kind='file' AND sibling.trashed_at IS NULL` + extra +
		` AND ` + index + ` MATCH ?`
}

// photoEvidenceCandidates ranks filename, tag-name, authored-text, and suggestion
// matches, which precede technical metadata and retained content evidence.
// The ranking query orders the matches, so these index reads leave them unsorted.
func photoEvidenceCandidates(namesMatch, textMatch string) sqlquery.Query {
	result := sqlquery.Query{SQL: `SELECT rowid node_id,5 tier,-bm25(nodes_fts) score FROM nodes_fts WHERE nodes_fts MATCH ?`, Args: []any{namesMatch}}
	if textMatch == "" {
		return result
	}
	result.SQL += photoAssetTextCandidates(4, "photo_authored_fts", `JOIN photo_files evidence ON evidence.node_id=photo_authored_fts.rowid`, ``) +
		photoAssetTextCandidates(4, "tag_fts", `JOIN tags t ON t.id=tag_fts.tag_id JOIN node_tags nt ON nt.tag_id=t.id JOIN photo_files evidence ON evidence.node_id=nt.node_id`, ``) +
		photoAssetTextCandidates(3, "photo_suggestion_fts", `JOIN photo_suggestions s ON s.id=photo_suggestion_fts.rowid JOIN content_versions sv ON sv.version_id=s.content_version_id JOIN photo_files evidence ON evidence.node_id=sv.node_id`,
			` AND s.content_version_id=sibling.current_version_id AND evidence.file_id=(SELECT display_file_id FROM photo_assets WHERE asset_id=evidence.asset_id)`)
	result.Args = append(result.Args, textMatch, textMatch, textMatch)
	return result
}

// photoSearchCandidates adds technical metadata and retained content evidence.
func photoSearchCandidates(namesMatch, textMatch, generation string, profile *string) sqlquery.Query {
	result := photoEvidenceCandidates(namesMatch, textMatch)
	if textMatch == "" {
		return result
	}
	result.SQL += ` UNION ALL SELECT n.id node_id,2 tier,matched.score FROM (SELECT generation_id,-bm25(photo_metadata_fts) score FROM photo_metadata_fts WHERE photo_metadata_fts MATCH ?) matched
  JOIN source_metadata_heads h ON h.generation_id=matched.generation_id
  JOIN content_versions cv ON cv.blob_hash=h.source_sha256 JOIN nodes n ON n.id=cv.node_id AND n.current_version_id=cv.version_id`
	result.Args = append(result.Args, "text : ("+textMatch+")")
	cte, from, rank, args := contentSearchMatches(contentTerms{match: textMatch}, generation, profile)
	result.SQL += ` UNION ALL SELECT node_id,1 tier,score FROM (WITH ` + cte + ` SELECT n.id node_id,-` + rank + ` score FROM ` + from + `)`
	result.Args = append(result.Args, args...)
	return result
}
