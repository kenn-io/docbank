package querystore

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
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	querypkg "go.kenn.io/docbank/internal/query"
	"go.kenn.io/docbank/internal/vaultrecord"
	"go.kenn.io/docbank/internal/vectorindex"
	"go.kenn.io/kit/search/lexical"
	"go.kenn.io/kit/search/sqlitefts"
	"go.kenn.io/kit/search/sqlquery"
	"go.kenn.io/kit/search/textmatch"
)

// SearchHit is a search result with its display path.
type SearchHit struct {
	Node  corestore.Node
	Path  string
	Match string
}

// ExplainedLexicalCandidate adds stable evidence identity and a bounded
// display excerpt for files under the requested lexical ordering.
type ExplainedLexicalCandidate struct {
	Node         corestore.Node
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

const MaxExplainedSearchExcerptRunes = 512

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
func (s *Query) SearchExplainedLexicalCandidates(ctx context.Context, query string, limit int,
	opts SearchOptions, contentFirst bool,
) ([]ExplainedLexicalCandidate, bool, error) {
	return s.searchExplainedLexicalCandidates(ctx, query, limit, opts, contentFirst, false)
}

func (s *Query) searchExplainedLexicalCandidates(ctx context.Context, query string, limit int,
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
			return nil, false, corestore.ErrInvalidPhotoQuery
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
			hits = append(hits, ExplainedLexicalCandidate{Node: corestore.Node{ID: row.NodeID, CurrentVersionID: row.ContentVersionID, Name: row.Name, BlobHash: row.SourceHash}, EvidenceKind: "node_name"})
		}
		return hits, page.Total > int64(limit), nil
	}
	fq, _, _ := prepareSearch(query)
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
		names, err := NameSearchCandidates(fq)
		if s.PostgresSchema != "" {
			names, err = PostgresNameSearch(query, opts, limit, !includeDirectories)
		}
		if err != nil {
			return nil, false, err
		}
		nameQuery := sqlquery.Query{SQL: NameSearchPageSQL(names.SQL,
			"AND n.kind='file' AND cv.version_id IS NOT NULL "+nameFilterSQL),
			Args: append(append(names.Args, filterArgs...), limit+1)}
		if s.PostgresSchema != "" {
			nameQuery = names
		}
		rows, err := s.DB.QueryContext(ctx, nameQuery.SQL, nameQuery.Args...)
		if err != nil {
			return nil, false, err
		}
		nameHits, err = ScanSearchRows(rows, SearchMatchName, query)
		if err != nil {
			return nil, false, err
		}
		if !contentFirst && len(nameHits) > limit {
			nameHits = nameHits[:limit]
			if err := s.AddSearchPaths(ctx, nameHits); err != nil {
				return nil, false, err
			}
			return explainedNameCandidates(nameHits), true, nil
		}
		if err := s.AddSearchPaths(ctx, nameHits); err != nil {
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
	queryContent := func(queryer corestore.MetadataQuerier, generationID string) (retErr error) {
		var indexRowIDs []int64
		if len(opts.SelectedBuilds) != 0 && generationID == "" {
			return errors.New("selected media builds have no lexical generation")
		}
		streamed := false
		if s.PostgresSchema == "" {
			var err error
			streamed, err = streamContentRanks(ctx, queryer, fq, generationID, opts, filterSQL, filterArgs, remaining)
			if err != nil {
				return err
			}
		}
		args := []any{fq}
		var contentQuery string
		if generationID == "" {
			extraCols, orderBy := "", "ORDER BY content_fts.rank,n.name,n.id,content_fts.rowid"
			if streamed {
				extraCols, orderBy = ",content_fts.rank,content_fts.rowid", "ORDER BY content_fts.rank"
			}
			contentQuery = `SELECT ` + corestore.NodeCols + `,'' AS build_id,'' AS segment_id,
			 snippet(content_fts,2,char(1),char(2),' … ',24) AS excerpt,'' AS locator_json,'' AS headings_json,'' AS provider_id` + extraCols + `
			FROM content_fts CROSS JOIN content_versions matched_cv ON matched_cv.blob_hash=content_fts.blob_hash
			CROSS JOIN nodes n ON n.id=matched_cv.node_id AND n.current_version_id=matched_cv.version_id
			CROSS JOIN content_versions cv ON cv.version_id=matched_cv.version_id
			CROSS JOIN text_searchable_versions tsv ON tsv.version_id=matched_cv.version_id
			WHERE content_fts MATCH ? AND n.trashed_at IS NULL ` + filterSQL + `
			` + orderBy
		} else {
			extraCols, orderBy := "", "ORDER BY rendition_lexical_fts.rank,n.name,n.id,rendition_lexical_fts.build_id,rendition_lexical_fts.segment_id"
			if streamed {
				extraCols, orderBy = ",rendition_lexical_fts.rank", "ORDER BY rendition_lexical_fts.rank"
			}
			contentQuery = selectedCTE + `SELECT ` + corestore.NodeCols + `,rendition_lexical_fts.build_id,
				 rendition_lexical_fts.segment_id,snippet(rendition_lexical_fts,2,char(1),char(2),' … ',24),
				 ru.locator_json,ru.heading_path_json,coalesce(json_extract(rb.provider_receipt_json,'$.provider_id'),'')` + extraCols + `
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
				WHERE rendition_lexical_fts MATCH ? AND gb.generation_id=?
				 AND n.trashed_at IS NULL ` + renditionFilterSQL + `
				` + orderBy
			args = slices.Concat(selectedArgs, []any{fq, generationID})
		}
		args = append(args, filterArgs...)
		if s.PostgresSchema != "" {
			native, err := PostgresContentSearch(query, generationID, opts)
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
		accept := func(candidate *ExplainedLexicalCandidate) bool {
			if _, duplicate := nameSeen[candidate.Node.ID]; duplicate && !contentFirst {
				return false
			}
			key := candidateKey{nodeID: candidate.Node.ID}
			if len(opts.SelectedBuilds) != 0 {
				key.buildID = candidate.BuildID
			}
			if _, duplicate := seenContent[key]; duplicate {
				return false
			}
			seenContent[key] = struct{}{}
			candidate.Match = SearchMatchContent
			if generationID == "" {
				candidate.EvidenceKind = "content_blob"
				candidate.BlobHash = candidate.Node.BlobHash
			} else {
				candidate.EvidenceKind = "rendition_segment"
			}
			content = append(content, *candidate)
			return true
		}
		if streamed {
			if err := scanSQLiteLexicalRows(rows, generationID == "", limit, remaining, accept); err != nil {
				return err
			}
		} else {
			for rows.Next() {
				var candidate ExplainedLexicalCandidate
				var indexRowID int64
				var extra []any
				if s.PostgresSchema != "" {
					extra = []any{&indexRowID}
				}
				node, err := ScanExplainedLexicalRow(rows, &candidate, extra...)
				if err != nil {
					return err
				}
				candidate.Node = node
				if !accept(&candidate) {
					continue
				}
				if s.PostgresSchema != "" {
					indexRowIDs = append(indexRowIDs, indexRowID)
				}
				if len(content) == remaining+1 {
					break
				}
			}
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		if s.PostgresSchema != "" {
			// The extra candidate detects truncation; it is never returned.
			excerpts, err := PostgresContentExcerpts(ctx, queryer, query, generationID, indexRowIDs[:min(len(indexRowIDs), remaining)])
			if err != nil {
				return err
			}
			for i, excerpt := range excerpts {
				content[i].setExcerpt(excerpt)
			}
		}
		if len(content) == 1 {
			content[0].Path, err = corestore.PathOf(ctx, queryer, content[0].Node.ID)
			return err
		}
		ids := make([]int64, len(content))
		for i, candidate := range content {
			ids[i] = candidate.Node.ID
		}
		paths, err := s.PathsOf(ctx, queryer, ids)
		if err != nil {
			return err
		}
		for i, path := range paths {
			content[i].Path = path
		}
		return nil
	}
	err = s.WithLexicalGenerationRead(ctx, func(queryer corestore.MetadataQuerier, generation processingstore.LexicalGeneration) error {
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

// FTS5 supplies rank order only when rank is the sole ORDER BY term. Resolve
// each complete tie before deduplication, even when it straddles the page.
func scanSQLiteLexicalRows(rows *sql.Rows, legacy bool, limit, remaining int, accept func(*ExplainedLexicalCandidate) bool) error {
	type hit struct {
		ExplainedLexicalCandidate

		legacyRowID int64
	}
	var group []*hit
	var groupRank float64
	compare := func(a, b *hit) int {
		return cmp.Or(
			compareContentHit(contentHitKey{name: a.Node.Name, id: a.Node.ID}, contentHitKey{name: b.Node.Name, id: b.Node.ID}),
			cmp.Compare(a.BuildID, b.BuildID),
			cmp.Compare(a.SegmentID, b.SegmentID),
			cmp.Compare(a.legacyRowID, b.legacyRowID),
		)
	}
	flush := func() bool {
		slices.SortFunc(group, compare)
		for _, h := range group {
			if !accept(&h.ExplainedLexicalCandidate) {
				continue
			}
			remaining--
			if remaining < 0 {
				return true
			}
		}
		clear(group)
		group = group[:0]
		return false
	}
	for rows.Next() {
		var h hit
		var rank float64
		extra := []any{&rank}
		if legacy {
			extra = append(extra, &h.legacyRowID)
		}
		node, err := ScanExplainedLexicalRow(rows, &h.ExplainedLexicalCandidate, extra...)
		if err != nil {
			return err
		}
		h.Node = node
		if len(group) > 0 && rank != groupRank && flush() {
			return nil
		}
		// Once the page is full (possibly from filenames alone), any
		// distinct match proves truncation without sorting another tie.
		if remaining == 0 {
			if accept(&h.ExplainedLexicalCandidate) {
				return nil
			}
			continue
		}
		groupRank = rank
		group = append(group, &h)
		// A tie missed by the sample can span the whole index. Keep the
		// best evidence per node and enough distinct nodes for a full page
		// plus truncation, including any already seen at higher ranks or by name.
		if len(group) == 2*(limit+1) {
			slices.SortFunc(group, compare)
			group = slices.CompactFunc(group, func(a, b *hit) bool { return a.Node.ID == b.Node.ID })
			group = slices.Delete(group, min(len(group), limit+1), len(group))
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	flush()
	return nil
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
			Match: SearchMatchName, EvidenceKind: "node_name", Excerpt: boundedExplainedSearchExcerpt(hit.Node.Name, MaxExplainedSearchExcerptRunes)}
	}
	return result
}

func ScanExplainedLexicalRow(row interface{ Scan(dest ...any) error }, candidate *ExplainedLexicalCandidate, extra ...any) (corestore.Node, error) {
	var node corestore.Node
	var locatorJSON, headingsJSON, providerID string
	if err := row.Scan(append([]any{&node.ID, &node.ParentID, &node.Name, &node.Kind,
		&node.CurrentVersionID, &node.BlobHash, &node.MD5, &node.Size, &node.MimeType,
		&node.Revision, &node.CreatedAt, &node.ModifiedAt, &node.TrashedAt,
		&candidate.BuildID, &candidate.SegmentID, &candidate.Excerpt, &locatorJSON, &headingsJSON, &providerID}, extra...)...); err != nil {
		return corestore.Node{}, err
	}
	if locatorJSON != "" {
		if err := json.Unmarshal([]byte(locatorJSON), &candidate.Locator); err != nil {
			return corestore.Node{}, fmt.Errorf("decoding lexical evidence locator: %w", err)
		}
	}
	if providerID == document.ImageUnderstandingProviderID {
		var headings []string
		if err := json.Unmarshal([]byte(headingsJSON), &headings); err != nil {
			return corestore.Node{}, fmt.Errorf("decoding lexical evidence headings: %w", err)
		}
		candidate.excerptPrefix = document.FormatRenditionHeadingContext(headings, "")
	}
	candidate.setExcerpt(candidate.Excerpt)
	return node, nil
}

// setExcerpt bounds an excerpt, keeping room for the candidate's heading prefix.
func (c *ExplainedLexicalCandidate) setExcerpt(excerpt string) {
	limit := max(0, MaxExplainedSearchExcerptRunes-utf8.RuneCountInString(c.excerptPrefix))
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
	pdfPredicate        photostore.CompiledQueryFragment
	SourcePresent       bool
	VectorSpaceID       string
	EmbeddingDescriptor *document.EmbeddingDescriptor
	PhotoScope          *photostore.PhotoBrowseRequest
	// PhotoLexicalQuery retains the authored syntax independently of the vector filter scope.
	PhotoLexicalQuery *querypkg.Query
	photoFilter       photostore.CompiledQueryFragment
	photoLexical      photostore.CompiledQueryFragment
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
	return FTSQuery(query) == "" && opts.PDFFilter == "" && opts.TagID == "" &&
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
func (s *Query) RevalidateSearchCandidates(ctx context.Context, candidates []SearchCandidateIdentity,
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
		if s.PostgresSchema != "" {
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
	err = s.WithSearchOptionsTx(ctx, normalized, func(tx *sql.Tx, normalized SearchOptions) error {
		filterSQL, filterArgs := SearchFilterSQL(normalized, s.PostgresSchema != "", 1)
		if semanticProfileFingerprint != "" || semanticBindingID != "" {
			if semanticProfileFingerprint == "" || semanticBindingID == "" {
				return errors.New("semantic search coverage authority is incomplete")
			}
			binding, fingerprints, authorityErr := processingstore.EmbeddingProfileBindingAuthority(ctx, tx,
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
				scoped, complete, coverageErr := s.SemanticSearchCoverageTx(ctx, tx,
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
			lexicalProjection := s.PostgresSchema != ""
			if !lexicalProjection {
				if schemaErr := tx.QueryRowContext(ctx, `SELECT EXISTS(
				SELECT 1 FROM sqlite_schema WHERE type='table' AND name='rendition_lexical_heads'
			)`).Scan(&lexicalProjection); schemaErr != nil {
					return schemaErr
				}
			}
			if lexicalProjection {
				segment := searchEvidenceTextSQL(s.PostgresSchema != "", "segment_id")
				if s.PostgresSchema != "" {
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
					 AND ls.build_id=` + searchEvidenceTextSQL(s.PostgresSchema != "", "build_id") + `
                     AND ls.segment_id=` + segment + `)`
			}
		}
		if semanticSource != "" {
			current, captureErr := s.VectorIndexSourceChecksumTx(ctx, tx, semanticSpace)
			if captureErr != nil {
				if errors.Is(captureErr, corestore.ErrNotFound) {
					return processingstore.ErrVectorIndexSourceStale
				}
				return captureErr
			}
			if current != semanticSource {
				return processingstore.ErrVectorIndexSourceStale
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
		args := slices.Concat([]any{string(encoded)}, filterArgs, selectedArgs, normalized.photoLexical.Args, []any{semanticProfileFingerprint, semanticBindingID})
		rows, queryErr := tx.QueryContext(ctx, searchCandidateRevalidationSQL(filterSQL, renditionEvidenceSQL, normalized, s.PostgresSchema != "", 1+len(filterArgs), len(normalized.photoLexical.Args)), args...)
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
			result.Candidates[0].Path, err = corestore.PathOf(ctx, tx, ids[0])
			return err
		}
		paths, pathErr := s.PathsOf(ctx, tx, ids)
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
	if opts.photoLexical.SQL != "" {
		lexical := opts.photoLexical.SQL
		if postgres {
			lexical = photostore.BindCompiledPostgresRead(lexical, filterEnd+selectedArgCount)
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
				 AND (es.input_kind='original_file' OR (es.input_kind='image' AND ` + photostore.CurrentImageEmbeddingSQL("es.content_version_id", "eig.evidence_fingerprint") + `) OR (es.input_kind='rendition_chunk' AND ` + currentRenditionChunkAuthoritySQL + `)))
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
	VectorSpace     processingstore.EmbeddingVectorSpaceRecord
	Opened          *processingstore.VectorIndexView
	Lease           processingstore.VectorIndexReaderLease
	InputKind       document.EmbeddingInputKind
	BindingRequired bool
	ANNRows         []vectorindex.RowIdentity
	WholeSpace      bool
}

// AcquireSemanticSearchAuthority resolves the query contract from durable E1
// authority, never from a runtime default, and leases one exact active index.
func (s *Query) AcquireSemanticSearchAuthority(ctx context.Context, profileFingerprint,
	bindingID, owner string, at time.Time, duration time.Duration, opts SearchOptions,
) (SemanticSearchAuthority, error) {
	return s.acquireSemanticSearchAuthority(ctx, profileFingerprint, bindingID, owner, at, duration, opts, nil)
}

func (s *Query) acquireSemanticSearchAuthority(ctx context.Context, profileFingerprint,
	bindingID, owner string, at time.Time, duration time.Duration, opts SearchOptions, similar *similarSourceCapture,
) (SemanticSearchAuthority, error) {
	normalized, err := s.NormalizeSearchOptions(ctx, opts)
	if err != nil {
		return SemanticSearchAuthority{}, err
	}
	if available, err := s.VectorIndexAvailable(ctx); err != nil {
		return SemanticSearchAuthority{}, err
	} else if !available {
		return SemanticSearchAuthority{}, processingstore.ErrVectorIndexBackendUnavailable
	}
	binding, fingerprints, err := processingstore.EmbeddingProfileBindingAuthority(ctx, s.DB, profileFingerprint, bindingID)
	if errors.Is(err, corestore.ErrNotFound) && fingerprints.Profile == "" {
		// A configured profile can be searched before processing persists it.
		return SemanticSearchAuthority{}, processingstore.ErrVectorIndexUnavailable
	}
	if err != nil {
		return SemanticSearchAuthority{}, err
	}
	vectorSpaceID := fingerprints.VectorSpace[bindingID]
	if normalized.VectorSpaceID != "" {
		vectorSpaceID = normalized.VectorSpaceID
	}
	if similar != nil {
		err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
			return similar.load(ctx, s, tx, profileFingerprint, bindingID, binding.InputKind, vectorSpaceID, normalized)
		})
		if err != nil {
			return SemanticSearchAuthority{}, err
		}
	}
	space, err := processingstore.LoadVectorSpaceTx(ctx, s.DB, vectorSpaceID)
	if errors.Is(err, corestore.ErrNotFound) {
		return SemanticSearchAuthority{}, processingstore.ErrVectorIndexUnavailable
	}
	if err != nil {
		return SemanticSearchAuthority{}, err
	}
	if space.ID != vectorSpaceID || (space.ContractVersion == processingstore.EmbeddingVectorSpaceContractV1 && space.DescriptorFingerprint != binding.Descriptor.Fingerprint) ||
		space.CompatibilityID != binding.CompatibilityID || space.Dimensions != binding.Dimensions ||
		space.Metric != binding.Metric || space.Normalization != binding.Normalization ||
		space.ScalarEncoding != binding.ScalarEncoding || space.DocumentFormatter != binding.DocumentFormatter ||
		space.QueryFormatter != binding.QueryFormatter || space.ModelInputFingerprint != binding.ModelInput.Fingerprint {
		return SemanticSearchAuthority{}, errors.New("semantic search vector space does not match profile binding authority")
	}
	lease, err := s.AcquireVectorIndexGeneration(ctx, vectorSpaceID, owner, at, duration)
	if errors.Is(err, corestore.ErrNotFound) {
		return SemanticSearchAuthority{}, processingstore.ErrVectorIndexUnavailable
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
	current, annRows, wholeSpace, err := s.SemanticSearchAuthorityFence(ctx,
		profileFingerprint, bindingID, binding.InputKind, vectorSpaceID, normalized, similar)
	if err != nil || current != lease.Generation.SourceManifestChecksum {
		release()
		if err != nil {
			return SemanticSearchAuthority{}, err
		}
		return SemanticSearchAuthority{}, processingstore.ErrVectorIndexSourceStale
	}
	if normalized.EmbeddingDescriptor != nil {
		descriptor := *normalized.EmbeddingDescriptor
		if descriptor.Fingerprint != binding.Descriptor.Fingerprint || !processingstore.SameEmbeddingVectorSemantics(space.Descriptor, descriptor) {
			release()
			return SemanticSearchAuthority{}, errors.New("query runtime differs from profile")
		}
		space.Descriptor = descriptor
	}
	return SemanticSearchAuthority{VectorSpace: space, Opened: opened, Lease: lease, InputKind: binding.InputKind,
		BindingRequired: binding.Activation == document.EmbeddingRequired,
		ANNRows:         annRows, WholeSpace: wholeSpace}, nil
}

func (s *Query) SemanticSearchAuthorityFence(ctx context.Context, profileFingerprint, bindingID string,
	inputKind document.EmbeddingInputKind, vectorSpaceID string, opts SearchOptions, similar *similarSourceCapture,
) (source string, annRows []vectorindex.RowIdentity, wholeSpace bool, retErr error) {
	err := s.WithSearchOptionsTx(ctx, opts, func(tx *sql.Tx, opts SearchOptions) error {
		var err error
		if similar != nil {
			if err := similar.load(ctx, s, tx, profileFingerprint, bindingID, inputKind, vectorSpaceID, opts); err != nil {
				return err
			}
		}
		source, err = s.VectorIndexSourceChecksumTx(ctx, tx, vectorSpaceID)
		if err != nil {
			return err
		}
		annRows, wholeSpace, err = s.SemanticANNRowsForSourceTx(ctx, tx, profileFingerprint, bindingID, inputKind, vectorSpaceID, opts)
		return err
	})
	return source, annRows, wholeSpace, err
}

func (s *Query) SemanticANNRowsForSourceTx(ctx context.Context, tx corestore.MetadataQuerier, profile, binding string,
	kind document.EmbeddingInputKind, space string, opts SearchOptions,
) ([]vectorindex.RowIdentity, bool, error) {
	filterSQL, _ := semanticSearchFilterSQL(opts, s.PostgresSchema != "", 0)
	if filterSQL == "" && !opts.CollapsesPhotoDuplicates() {
		return nil, true, nil
	}
	rows, err := s.SemanticANNRowsTx(ctx, tx, profile, binding, kind, space, opts)
	return rows, false, err
}

// SelectedSemanticRowsAvailable checks the same exact profile/build row
// allowlist used for ANN scoring, before a selected-media query needs egress.
func (s *Query) SelectedSemanticRowsAvailable(ctx context.Context, profile, binding string, opts SearchOptions) (bool, error) {
	if len(opts.SelectedBuilds) == 0 {
		return false, processingstore.ErrInvalidProcessingSourceFence
	}
	if err := processingstore.ValidateCatalogSHA256(profile, "embedding processing profile fingerprint"); err != nil {
		return false, err
	}
	if err := processingstore.ValidateEmbeddingCatalogText(binding, "embedding binding ID"); err != nil {
		return false, err
	}
	normalized, err := s.NormalizeSearchOptions(ctx, opts)
	if err != nil {
		return false, err
	}
	available := false
	err = s.WithSearchOptionsTx(ctx, normalized, func(tx *sql.Tx, scope SearchOptions) error {
		selected, fingerprints, err := processingstore.EmbeddingProfileBindingAuthority(ctx, tx, profile, binding)
		if errors.Is(err, corestore.ErrNotFound) && fingerprints.Profile == "" {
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
			func(SemanticEligibilityKey, int64, string) { available = true })
	})
	return available, err
}

// SemanticANNRowsTx reads eligible rows in the requested scope for SearchRows.
// This allowlist excludes other bindings, trashed, non-current,
// out-of-scope, and non-representative rows before scoring.
func (s *Query) SemanticANNRowsTx(ctx context.Context, tx corestore.MetadataQuerier, profileFingerprint, bindingID string,
	inputKind document.EmbeddingInputKind, vectorSpaceID string, opts SearchOptions,
) ([]vectorindex.RowIdentity, error) {
	annRows := make([]vectorindex.RowIdentity, 0)
	var lastHash string
	var representative int64
	err := s.scanSemanticRows(ctx, tx, profileFingerprint, bindingID, inputKind, vectorSpaceID,
		opts, nil, len(opts.ContentVersionIDs) != 0, opts.CollapsesPhotoDuplicates(), func(key SemanticEligibilityKey, nodeID int64, hash string) {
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
func (s *Query) LiveSearchScopeExists(ctx context.Context, opts SearchOptions) (bool, error) {
	scopeSQL, args := liveSearchScopeSQL(SearchFilterSQL(opts, s.PostgresSchema != "", 0))
	var exists bool
	err := s.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 `+scopeSQL+` LIMIT 1)`, args...).Scan(&exists)
	return exists, err
}

func (s *Query) liveSearchScopeCount(ctx context.Context, q corestore.MetadataQuerier, opts SearchOptions) (int, error) {
	scopeSQL, args := liveSearchScopeSQL(SearchFilterSQL(opts, s.PostgresSchema != "", 0))
	var count int
	err := q.QueryRowContext(ctx, `SELECT COUNT(*) `+scopeSQL, args...).Scan(&count)
	return count, err
}

func liveSearchScopeSQL(filterSQL string, filterArgs []any) (string, []any) {
	return `FROM ` + corestore.NodeFrom + `
		WHERE n.kind='file' AND n.trashed_at IS NULL AND cv.version_id IS NOT NULL ` + filterSQL, filterArgs
}

// currentEmbeddingHeadsSQL keeps coverage and semantic retrieval on the same
// current-source, binding and rendition authority.
func currentEmbeddingHeadsSQL() string {
	return `FROM ` + corestore.NodeFrom + `
		JOIN embedding_heads eh ON eh.content_version_id=cv.version_id
		JOIN embedding_sets es ON es.embedding_set_id=eh.embedding_set_id
		 AND es.content_version_id=eh.content_version_id AND es.binding_id=eh.binding_id
		 AND es.input_kind=eh.input_kind AND es.vector_space_id=eh.vector_space_id
		 AND es.profile_fingerprint=eh.profile_fingerprint
		JOIN embedding_input_generations eig ON eig.generation_id=es.input_generation_id
		WHERE n.kind='file' AND n.trashed_at IS NULL
		  AND (es.input_kind='original_file' OR (es.input_kind='image' AND ` + photostore.CurrentImageEmbeddingSQL("es.content_version_id", "eig.evidence_fingerprint") + `) OR (es.input_kind='rendition_chunk' AND ` + currentRenditionChunkAuthoritySQL + `))`
}

// semanticSearchFilterSQL fences retained embedding inputs to exact selected
// builds before ANN scoring and candidate reduction. It deliberately retains
// the ordinary profile/binding/current-rendition predicates.
func semanticSearchFilterSQL(opts SearchOptions, postgres bool, offset int) (string, []any) {
	selected := opts.SelectedBuilds
	opts.SelectedBuilds = nil
	filter, args := SearchFilterSQL(opts, postgres, offset)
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

func (s *Query) selectedSemanticCompleteVersionsTx(ctx context.Context, tx corestore.MetadataQuerier, profileFingerprint, bindingID string,
	inputKind document.EmbeddingInputKind, vectorSpaceID string, opts SearchOptions,
) (_ []string, retErr error) {
	postgres := s.PostgresSchema != ""
	encoded, err := json.Marshal(opts.SelectedBuilds)
	if err != nil {
		return nil, err
	}
	scope := opts
	scope.SelectedBuilds = nil
	filterSQL, filterArgs := SearchFilterSQL(scope, postgres, 5)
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

func (s *Query) SemanticSearchCoverageTx(ctx context.Context, tx corestore.MetadataQuerier, profileFingerprint, bindingID string,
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
	filterSQL, filterArgs := SearchFilterSQL(opts, s.PostgresSchema != "", 4)
	args := []any{profileFingerprint, bindingID, inputKind, vectorSpaceID}
	args = append(args, filterArgs...)
	err = tx.QueryRowContext(ctx, `SELECT COUNT(DISTINCT n.id) `+currentEmbeddingHeadsSQL()+`
		AND eh.profile_fingerprint=$1 AND eh.binding_id=$2 AND eh.input_kind=$3 AND eh.vector_space_id=$4 `+filterSQL,
		args...).Scan(&complete)
	return required, complete, err
}

func (s *Query) photoSearchScopeCountTx(ctx context.Context, tx corestore.MetadataQuerier, opts SearchOptions) (int, error) {
	scopeSQL, args := liveSearchScopeSQL(SearchFilterSQL(opts, s.PostgresSchema != "", 0))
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
func (s *Query) PhotoSearchScopeCount(ctx context.Context, opts SearchOptions) (int, error) {
	normalized, err := s.NormalizeSearchOptions(ctx, opts)
	if err != nil {
		return 0, err
	}
	var count int
	err = s.WithSearchOptionsTx(ctx, normalized, func(tx *sql.Tx, normalized SearchOptions) error {
		var err error
		count, err = s.photoSearchScopeCountTx(ctx, tx, normalized)
		return err
	})
	return count, err
}

// ResolveSemanticCandidates applies current-version, live-head, and operator
// scope fencing before reducing ordered vector rows to bounded documents.
func (s *Query) ResolveSemanticCandidates(ctx context.Context, profileFingerprint, bindingID string,
	inputKind document.EmbeddingInputKind, vectorSpaceID, expectedSourceManifest string,
	neighbors []vectorindex.Neighbor, limit int, opts SearchOptions, excludedNodes map[int64]struct{},
) (_ SemanticSearchResolution, retErr error) {
	if err := processingstore.ValidateCatalogSHA256(vectorSpaceID, "semantic search vector-space ID"); err != nil {
		return SemanticSearchResolution{}, err
	}
	if err := processingstore.ValidateCatalogSHA256(expectedSourceManifest, "semantic search source manifest"); err != nil {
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
	err = s.WithSearchOptionsTx(ctx, normalized, func(tx *sql.Tx, normalized SearchOptions) error {
		current, captureErr := s.VectorIndexSourceChecksumTx(ctx, tx, vectorSpaceID)
		if captureErr != nil {
			if errors.Is(captureErr, corestore.ErrNotFound) {
				return processingstore.ErrVectorIndexSourceStale
			}
			return captureErr
		}
		if current != expectedSourceManifest {
			return processingstore.ErrVectorIndexSourceStale
		}
		result.SourceManifestChecksum = current
		return s.SemanticCandidatesTx(ctx, tx, profileFingerprint, bindingID, inputKind, vectorSpaceID, neighbors, limit, normalized, excludedNodes, &result)
	})
	if err != nil {
		return SemanticSearchResolution{}, err
	}
	return result, nil
}

func (s *Query) SemanticCandidatesTx(ctx context.Context, tx corestore.MetadataQuerier, profileFingerprint, bindingID string,
	inputKind document.EmbeddingInputKind, vectorSpaceID string, neighbors []vectorindex.Neighbor, limit int,
	normalized SearchOptions, excludedNodes map[int64]struct{}, result *SemanticSearchResolution,
) error {
	var err error
	eligible := make(map[SemanticEligibilityKey][]SemanticSearchCandidate)
	representatives := make(map[string]int64)
	prefix, walked := min(limit+1, len(neighbors)), 0
	for {
		members, err := s.LoadSemanticMemberships(ctx, tx, profileFingerprint, bindingID, inputKind, vectorSpaceID,
			normalized, SemanticNeighborKeys(neighbors[walked:prefix]))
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
				normalized, hashes, false, true, func(_ SemanticEligibilityKey, nodeID int64, hash string) {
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
		result.Candidates, result.Truncated, result.NextNeighbor = ReduceSemanticCandidates(s.Vault, vectorSpaceID,
			neighbors[:prefix], limit, eligible, excludedNodes)
		if result.Truncated || prefix == len(neighbors) {
			break
		}
		walked, prefix = prefix, min(prefix*2, len(neighbors))
	}
	for index := range result.Candidates {
		candidate := &result.Candidates[index]
		candidate.Path, err = corestore.PathOf(ctx, tx, candidate.NodeID)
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

func (s *Query) searchExcerptSQL() string {
	if s.PostgresSchema != "" {
		prefix := "substring(text,1,CAST($1 AS INTEGER)*4)"
		return "substring(" + prefix + ",1,CASE WHEN position('\\x00'::bytea in " + prefix + ")>0 THEN position('\\x00'::bytea in " + prefix + ")-1 ELSE length(" + prefix + ") END)"
	}
	return "substr(text,1,$1)"
}

func (s *Query) searchExcerptByVersionTx(ctx context.Context, queryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}, versionID string) (string, error) {
	var excerpt string
	err := queryer.QueryRowContext(ctx, `SELECT `+s.searchExcerptSQL()+` FROM extracted_text
		WHERE status='ok' AND blob_hash=(SELECT blob_hash FROM content_versions WHERE version_id=$2 LIMIT 1)
		ORDER BY extractor LIMIT 1`, MaxExplainedSearchExcerptRunes, versionID).Scan(&excerpt)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if s.PostgresSchema != "" {
		// SQLite's substr limits runes before match-marker handling.
		count := 0
		for offset := range excerpt {
			if count == MaxExplainedSearchExcerptRunes {
				excerpt = excerpt[:offset]
				break
			}
			count++
		}
	}
	return boundedExplainedSearchExcerpt(excerpt, MaxExplainedSearchExcerptRunes), nil
}

type SemanticEligibilityKey struct {
	VectorSetID   string `json:"VectorSetID"`
	InputID       string `json:"InputID"`
	InputChecksum string `json:"InputChecksum"`
}

// SemanticNeighborKeys preserves the unique row identities returned by vector search.
func SemanticNeighborKeys(neighbors []vectorindex.Neighbor) []SemanticEligibilityKey {
	keys := make([]SemanticEligibilityKey, len(neighbors))
	for i, neighbor := range neighbors {
		keys[i] = SemanticEligibilityKey{neighbor.SetID, neighbor.InputKey, neighbor.InputChecksum}
	}
	return keys
}

// SemanticMembershipSQL shares current-source and input authority across keyed
// candidate loads and streaming row scans. The caller chooses the driving index.
func SemanticMembershipSQL(driver string, offset int) string {
	parameters := strings.Split(corestore.NumberedPlaceholders(4, offset), ",")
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
  AND (es.input_kind='original_file' OR (es.input_kind='image' AND ` + photostore.CurrentImageEmbeddingSQL("es.content_version_id", "eig.evidence_fingerprint") + `) OR (es.input_kind='rendition_chunk' AND ` + currentRenditionChunkAuthoritySQL + `))
 `
}

// scanSemanticRows reads the whole space when blobHashes is nil, else only
// rows whose current content has one of those hashes.
func (s *Query) scanSemanticRows(ctx context.Context, tx corestore.MetadataQuerier, profile, binding string,
	kind document.EmbeddingInputKind, space string, opts SearchOptions,
	blobHashes []string, versionFence, representativeOrder bool, visit func(SemanticEligibilityKey, int64, string),
) error {
	return s.scanSemanticRowsLimit(ctx, tx, profile, binding, kind, space, opts, blobHashes, versionFence, representativeOrder, false, visit)
}

func (s *Query) scanSemanticRowsLimit(ctx context.Context, tx corestore.MetadataQuerier, profile, binding string,
	kind document.EmbeddingInputKind, space string, opts SearchOptions,
	blobHashes []string, versionFence, representativeOrder, firstOnly bool, visit func(SemanticEligibilityKey, int64, string),
) (retErr error) {
	postgres := s.PostgresSchema != ""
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
		order = " ORDER BY cv.blob_hash," + photostore.DuplicateRepresentativeOrder
	}
	if firstOnly {
		order += " LIMIT 1"
	}
	rows, err := tx.QueryContext(ctx, prefix+`SELECT evr.vector_set_id,evr.input_id,evr.checksum,n.id AS node_id,cv.blob_hash `+
		SemanticMembershipSQL(driver, offset)+filterSQL+order, args...)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, rows.Close()) }()
	for rows.Next() {
		var key SemanticEligibilityKey
		var nodeID int64
		var hash string
		if err := rows.Scan(&key.VectorSetID, &key.InputID, &key.InputChecksum, &nodeID, &hash); err != nil {
			return err
		}
		visit(key, nodeID, hash)
	}
	return rows.Err()
}

func (s *Query) LoadSemanticMemberships(ctx context.Context, tx corestore.MetadataQuerier, profileFingerprint, bindingID string,
	inputKind document.EmbeddingInputKind, vectorSpaceID string, opts SearchOptions, keys []SemanticEligibilityKey,
) (_ map[SemanticEligibilityKey][]SemanticSearchCandidate, retErr error) {
	postgres := s.PostgresSchema != ""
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
	dialect := corestore.MetadataJSONDialect{Postgres: postgres}
	driver := `FROM json_each($1) k CROSS JOIN embedding_sets es INDEXED BY embedding_sets_vector_set ON es.vector_set_id=json_extract(k.value,'$.VectorSetID')`
	inputSQL := dialect.Text("k.value", "InputID")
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
  `+SemanticMembershipSQL(driver, 1)+
		` AND evr.input_id=`+inputSQL+` AND evr.checksum=`+dialect.Text("k.value", "InputChecksum")+
		filterSQL+` ORDER BY es.vector_set_id,es.embedding_set_id`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { retErr = errors.Join(retErr, rows.Close()) }()
	eligible := make(map[SemanticEligibilityKey][]SemanticSearchCandidate)
	for rows.Next() {
		var (
			entry SemanticSearchCandidate
			key   SemanticEligibilityKey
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

func ReduceSemanticCandidates(vaultID, vectorSpaceID string, neighbors []vectorindex.Neighbor,
	limit int, eligible map[SemanticEligibilityKey][]SemanticSearchCandidate, excludedNodes map[int64]struct{},
) ([]SemanticSearchCandidate, bool, int) {
	seen := make(map[int64]struct{}, limit+1)
	candidates := make([]SemanticSearchCandidate, 0, min(limit+1, len(eligible)))
	for index, neighbor := range neighbors {
		entries := eligible[SemanticEligibilityKey{VectorSetID: neighbor.SetID,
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

const SearchMatchName = "name"

const SearchMatchContent = "content"

const SearchMatchFilter = "filter"

// ErrSearchQueryRequired reports an unanchored search without query text.
// Queryless search requires a tag or modification-time filter. The result
// limit bounds the response, not the database work.
var ErrSearchQueryRequired = errors.New(
	"search query is required unless a tag or modification-time bound is supplied",
)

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
	Generation processingstore.LexicalGeneration
	store      *Query
	snapshot   bool
	released   bool
}

func lexicalReaderStateLocked(s *Query) *corestore.LexicalReaderState {
	state := corestore.LexicalGenerationReaders.Stores[s.Core]
	if state == nil {
		state = &corestore.LexicalReaderState{
			Readers:    make(map[string]int),
			Snapshots:  make(map[string]int),
			Collectors: make(map[*sql.Tx]struct{}),
		}
		corestore.LexicalGenerationReaders.Stores[s.Core] = state
	}
	return state
}

// RecordRenditionBlob grants catalog authority to one verified Docbank blob
// receipt without creating a document version or conferring visibility.
func (s *Query) RecordRenditionBlob(
	ctx context.Context, hash string, size int64, physical corestore.BlobPhysical,
) error {
	return s.WithStorageTx(ctx, func(tx *sql.Tx) error {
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
func (s *Query) StageLexicalGeneration(
	ctx context.Context, generationID string,
) (processingstore.LexicalGeneration, error) {
	if err := processingstore.ValidateCatalogSHA256(generationID, "lexical generation ID"); err != nil {
		return processingstore.LexicalGeneration{}, err
	}
	var generation processingstore.LexicalGeneration
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		var err error
		generation, err = stageLexicalGenerationTx(ctx, tx, generationID, s.PostgresSchema != "")
		return err
	})
	if err != nil {
		return processingstore.LexicalGeneration{}, err
	}
	return generation, nil
}

// StageLexicalGenerationWithRoot atomically records a complete immutable
// projection and the exact fenced authority protecting it from maintenance.
func (s *Query) StageLexicalGenerationWithRoot(
	ctx context.Context, generationID string, root processingstore.CurrentRenditionRoot,
) (processingstore.LexicalGeneration, error) {
	if err := processingstore.ValidateCatalogSHA256(generationID, "lexical generation ID"); err != nil {
		return processingstore.LexicalGeneration{}, err
	}
	if err := processingstore.ValidateCurrentRenditionRoot(root); err != nil {
		return processingstore.LexicalGeneration{}, err
	}
	if root.TargetKind != processingstore.RenditionRootLexicalGeneration || root.TargetID != generationID {
		return processingstore.LexicalGeneration{}, errors.New(
			"rooted lexical generation requires a root for the staged generation")
	}
	var generation processingstore.LexicalGeneration
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		var err error
		generation, err = stageLexicalGenerationTx(ctx, tx, generationID, s.PostgresSchema != "")
		if err != nil {
			return err
		}
		return processingstore.PutCurrentRenditionRootTx(ctx, tx, root, s.PostgresSchema != "")
	})
	if err != nil {
		return processingstore.LexicalGeneration{}, err
	}
	return generation, nil
}

func stageLexicalGenerationTx(
	ctx context.Context, tx *sql.Tx, generationID string,
	postgres bool,
) (processingstore.LexicalGeneration, error) {
	segments, err := photostore.ReadCatalogLexicalManifestRowsTx(ctx, tx, "")
	if err != nil {
		return processingstore.LexicalGeneration{}, err
	}
	buildIDs, err := LexicalCatalogBuildIDsTx(ctx, tx)
	if err != nil {
		return processingstore.LexicalGeneration{}, err
	}
	return stageLexicalGenerationRowsTx(ctx, tx, generationID, buildIDs, segments, postgres)
}

func StageLexicalGenerationExcludingTx(
	ctx context.Context, tx *sql.Tx, excludedBuildIDs map[string]struct{},
	postgres bool,
) (processingstore.LexicalGeneration, error) {
	segments, err := photostore.ReadCatalogLexicalManifestRowsTx(ctx, tx, "")
	if err != nil {
		return processingstore.LexicalGeneration{}, err
	}
	segments = slices.DeleteFunc(segments, func(row photostore.LexicalManifestRow) bool {
		_, excluded := excludedBuildIDs[row.BuildID]
		return excluded
	})
	buildIDs, err := LexicalCatalogBuildIDsTx(ctx, tx)
	if err != nil {
		return processingstore.LexicalGeneration{}, err
	}
	buildIDs = slices.DeleteFunc(buildIDs, func(buildID string) bool {
		_, excluded := excludedBuildIDs[buildID]
		return excluded
	})
	if len(buildIDs) == 0 {
		return processingstore.LexicalGeneration{}, nil
	}
	generationID := LexicalReplacementGenerationID(segments, buildIDs)
	return stageLexicalGenerationRowsTx(ctx, tx, generationID, buildIDs, segments, postgres)
}

func stageLexicalGenerationRowsTx(
	ctx context.Context, tx *sql.Tx, generationID string,
	buildIDs []string,
	segments []photostore.LexicalManifestRow,
	postgres bool,
) (processingstore.LexicalGeneration, error) {
	stored, err := loadAndValidateLexicalGenerationTx(ctx, tx, generationID)
	if err == nil {
		return stored, nil
	}
	if !errors.Is(err, corestore.ErrNotFound) {
		return processingstore.LexicalGeneration{}, err
	}
	if _, err := extendLexicalStreamTx(ctx, tx, uuid.New().String(), processingstore.LexicalGeneration{}, buildIDs, segments, generationID, corestore.NowRFC3339(), postgres); err != nil {
		return processingstore.LexicalGeneration{}, err
	}
	return loadAndValidateLexicalGenerationTx(ctx, tx, generationID)
}

// lexicalChain extends an ordered digest with one build, including empty builds.
func lexicalChain(previous, buildID string, segments []photostore.LexicalManifestRow) string {
	hash := sha256.New()
	ordered := slices.Clone(segments)
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].SegmentID != ordered[j].SegmentID {
			return ordered[i].SegmentID < ordered[j].SegmentID
		}
		return ordered[i].Text < ordered[j].Text
	})
	for _, field := range []string{previous, buildID} {
		_, _ = io.WriteString(hash, strconv.Itoa(len(field))+":"+field)
	}
	for _, row := range ordered {
		for _, field := range []string{row.SegmentID, row.Text} {
			_, _ = io.WriteString(hash, strconv.Itoa(len(field))+":"+field)
		}
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func insertLexicalGenerationTx(ctx context.Context, tx *sql.Tx, generation processingstore.LexicalGeneration, streamID, builtAt string) error {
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
func extendLexicalStreamTx(ctx context.Context, tx *sql.Tx, streamID string, from processingstore.LexicalGeneration, buildIDs []string, rows []photostore.LexicalManifestRow, generationID, builtAt string, postgres bool) (processingstore.LexicalGeneration, error) {
	byBuild := make(map[string][]photostore.LexicalManifestRow)
	for _, row := range rows {
		byBuild[row.BuildID] = append(byBuild[row.BuildID], row)
	}
	generation := from
	for _, buildID := range buildIDs {
		segments := byBuild[buildID]
		if err := indexLexicalSegmentsTx(ctx, tx, segments, postgres); err != nil {
			return processingstore.LexicalGeneration{}, err
		}
		generation.BuildCount++
		generation.SegmentCount += len(segments)
		generation.ManifestDigest = lexicalChain(generation.ManifestDigest, buildID, segments)
		if _, err := tx.ExecContext(ctx, `INSERT INTO rendition_lexical_stream_builds
			(stream_id,ordinal,build_id) VALUES($1,$2,$3)`, streamID, generation.BuildCount, buildID); err != nil {
			return processingstore.LexicalGeneration{}, fmt.Errorf("recording lexical stream %s build %s: %w", streamID, buildID, err)
		}
	}
	if generationID == "" {
		digest := sha256.Sum256([]byte("docbank-lexical-append/v1\x00" + streamID + "\x00" +
			strconv.Itoa(generation.BuildCount) + "\x00" + generation.ManifestDigest))
		generationID = hex.EncodeToString(digest[:])
	}
	generation.ID = generationID
	if err := insertLexicalGenerationTx(ctx, tx, generation, streamID, builtAt); err != nil {
		return processingstore.LexicalGeneration{}, err
	}
	return generation, nil
}

func appendLexicalGenerationTx(ctx context.Context, tx *sql.Tx, buildIDs []string, postgres bool) (processingstore.LexicalGeneration, error) {
	head, err := readActiveLexicalGeneration(ctx, tx)
	if err != nil {
		return processingstore.LexicalGeneration{}, err
	}
	var streamID string
	if err := tx.QueryRowContext(ctx, `SELECT stream_id FROM rendition_lexical_generations
		WHERE generation_id=$1`, head.ID).Scan(&streamID); err != nil {
		return processingstore.LexicalGeneration{}, fmt.Errorf("reading lexical head stream: %w", err)
	}
	var added []string
	for _, buildID := range buildIDs {
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM rendition_lexical_stream_builds
			WHERE stream_id=$1 AND build_id=$2 AND ordinal<=$3)`, streamID, buildID, head.BuildCount).Scan(&exists); err != nil {
			return processingstore.LexicalGeneration{}, fmt.Errorf("checking lexical stream membership: %w", err)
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
		return processingstore.LexicalGeneration{}, fmt.Errorf("reading lexical stream tip: %w", err)
	}
	if tip > head.BuildCount {
		return processingstore.LexicalGeneration{}, corestore.ErrNotFound
	}
	var segments []photostore.LexicalManifestRow
	for _, buildID := range added {
		rows, err := photostore.ReadCatalogLexicalManifestRowsTx(ctx, tx, buildID)
		if err != nil {
			return processingstore.LexicalGeneration{}, err
		}
		segments = append(segments, rows...)
	}
	return extendLexicalStreamTx(ctx, tx, streamID, head, added, segments, "", corestore.NowRFC3339(), postgres)
}

// DropLexicalGenerationTx trims only the tail no retained generation can read.
// A completed job's record of the generation it published is history, not a
// reader, so it is cleared rather than left dangling.
func DropLexicalGenerationTx(ctx context.Context, tx *sql.Tx, generationID string) (int, error) {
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
	removed, err := processingstore.RowsAffectedInt(result)
	if err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM rendition_lexical_stream_builds
		WHERE stream_id=$1 AND ordinal>$2`, streamID, cutoff); err != nil {
		return 0, fmt.Errorf("trimming lexical stream membership: %w", err)
	}
	return removed, nil
}

func LexicalReplacementGenerationID(rows []photostore.LexicalManifestRow, buildIDs []string) string {
	digest := sha256.Sum256([]byte("docbank-lexical-gc-replacement/v1\x00" +
		photostore.LexicalManifestDigest(rows) + photostore.LexicalBuildDigest(buildIDs)))
	return hex.EncodeToString(digest[:])
}

// indexLexicalSegmentsTx adds segment text for builds that no generation has
// indexed yet. Builds are immutable, so rows already present are exact.
func indexLexicalSegmentsTx(
	ctx context.Context, tx *sql.Tx, segments []photostore.LexicalManifestRow,
	postgres bool,
) error {
	indexed := make(map[string]bool)
	for _, segment := range segments {
		done, known := indexed[segment.BuildID]
		if !known {
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
				SELECT 1 FROM rendition_lexical_index WHERE build_id=$1)`, segment.BuildID,
			).Scan(&done); err != nil {
				return fmt.Errorf("checking lexical index for build %s: %w", segment.BuildID, err)
			}
			indexed[segment.BuildID] = done
		}
		if done {
			continue
		}
		// The store writer lock serializes allocation. These rebuildable row IDs
		// follow SQLite's INTEGER PRIMARY KEY behavior on both backends.
		column, value := "", ""
		args := []any{segment.BuildID, corestore.StoredString(postgres, segment.SegmentID), corestore.StoredString(postgres, segment.Text)}
		if postgres {
			column, value = ",search_text", ",$4"
			args = append(args, LexicalSearchText(segment.Text))
		}
		if _, err := tx.ExecContext(ctx, `
            INSERT INTO rendition_lexical_index(row_id,build_id,segment_id,text`+column+`)
            SELECT COALESCE(MAX(row_id),0)+1,$1,$2,$3`+value+` FROM rendition_lexical_index`, args...); err != nil {
			return fmt.Errorf("indexing lexical segment %s of build %s: %w",
				segment.SegmentID, segment.BuildID, err)
		}
	}
	return nil
}

// PublishLexicalHeadTx moves the lexical head to generationID, records the
// generation it replaced as superseded, and collects every superseded
// generation nothing can read any more. Running collection inside the flip
// keeps the projection proportional to the catalog instead of to the number
// of publications.
func (s *Query) PublishLexicalHeadTx(ctx context.Context, tx *sql.Tx, generationID string) error {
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
	_, err = s.CollectSupersededLexicalGenerationsTx(ctx, tx)
	return err
}

// LexicalCollectionBatch bounds how many superseded generations one head flip
// collects. A large backlog then drains across later publications instead of
// holding the writer for one long transaction.
const LexicalCollectionBatch = 64

// CollectSupersededLexicalGenerationsTx removes up to lexicalCollectionBatch
// superseded generations nothing can read any more: not the head, not held by
// an active root, not pinned by a live reader lease, and not the staged
// generation of an unfinished rendition job. Index rows for builds that no
// remaining generation names go with them.
func (s *Query) CollectSupersededLexicalGenerationsTx(
	ctx context.Context, tx *sql.Tx,
) (int, error) {
	candidates, err := processingstore.StringColumnTx(ctx, tx, "superseded lexical generations", `
		SELECT g.generation_id FROM rendition_lexical_superseded g
		WHERE NOT EXISTS (SELECT 1 FROM rendition_lexical_heads h
		                  WHERE h.generation_id=g.generation_id)
		  AND NOT EXISTS (SELECT 1 FROM current_rendition_roots r
		                  WHERE r.target_kind='lexical_generation' AND r.target_id=g.generation_id
		                    AND r.active=1 AND (r.expires_at IS NULL OR r.expires_at>$1))
		  AND NOT EXISTS (SELECT 1 FROM rendition_jobs j
		                  WHERE j.lexical_generation_id=g.generation_id
		                    AND j.phase<>'published')
		ORDER BY g.generation_id`, corestore.NowRFC3339())
	if err != nil {
		return 0, err
	}
	pinned := s.BeginLexicalCollection(tx, true)
	removed := 0
	for _, generationID := range candidates {
		if removed == LexicalCollectionBatch {
			break
		}
		if _, live := pinned[generationID]; live {
			continue
		}
		if _, err := DropLexicalGenerationTx(ctx, tx, generationID); err != nil {
			return removed, err
		}
		removed++
	}
	return removed, nil
}

func (s *Query) BeginLexicalCollection(tx *sql.Tx, includeSnapshots bool) map[string]struct{} {
	corestore.LexicalGenerationReaders.Lock()
	defer corestore.LexicalGenerationReaders.Unlock()
	state := lexicalReaderStateLocked(s)
	if _, active := state.Collectors[tx]; !active {
		state.Collectors[tx] = struct{}{}
		s.ActiveLexicalCollectors.Add(1)
	}
	s.LexicalCollectSeq++
	return pinnedLexicalGenerationIDsLocked(state, includeSnapshots)
}

func pinnedLexicalGenerationIDsLocked(state *corestore.LexicalReaderState, includeSnapshots bool) map[string]struct{} {
	pinned := make(map[string]struct{}, len(state.Readers)+len(state.Snapshots))
	for generationID, readers := range state.Readers {
		if readers > 0 {
			pinned[generationID] = struct{}{}
		}
	}
	if includeSnapshots {
		for generationID, snapshots := range state.Snapshots {
			if snapshots > 0 {
				pinned[generationID] = struct{}{}
			}
		}
	}
	return pinned
}

func (s *Query) lexicalCollectionState() (bool, uint64) {
	corestore.LexicalGenerationReaders.Lock()
	defer corestore.LexicalGenerationReaders.Unlock()
	state := corestore.LexicalGenerationReaders.Stores[s.Core]
	return state != nil && len(state.Collectors) > 0, s.LexicalCollectSeq
}

func (s *Query) PinnedLexicalGenerationIDs() map[string]struct{} {
	corestore.LexicalGenerationReaders.Lock()
	defer corestore.LexicalGenerationReaders.Unlock()
	state := corestore.LexicalGenerationReaders.Stores[s.Core]
	if state == nil {
		return make(map[string]struct{})
	}
	return pinnedLexicalGenerationIDsLocked(state, true)
}

func LexicalCatalogBuildIDsTx(ctx context.Context, tx *sql.Tx) ([]string, error) {
	return photostore.LexicalBuildIDsTx(ctx, tx,
		`SELECT build_id FROM rendition_builds ORDER BY build_id`, nil)
}

func loadAndValidateLexicalGenerationTx(
	ctx context.Context, tx *sql.Tx, generationID string,
) (processingstore.LexicalGeneration, error) {
	generation, streamID, err := readLexicalGenerationTx(ctx, tx, generationID)
	if err != nil {
		return processingstore.LexicalGeneration{}, err
	}
	if err := validateLexicalStreamTx(ctx, tx, generation, streamID, processingstore.LexicalGeneration{}); err != nil {
		return processingstore.LexicalGeneration{}, err
	}
	return generation, nil
}

// readLexicalGenerationTx reads a generation's recorded counts and digest
// without checking them against its stream.
func readLexicalGenerationTx(
	ctx context.Context, tx *sql.Tx, generationID string,
) (processingstore.LexicalGeneration, string, error) {
	generation := processingstore.LexicalGeneration{ID: generationID}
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
		return processingstore.LexicalGeneration{}, "", corestore.ErrNotFound
	}
	if err != nil {
		return processingstore.LexicalGeneration{}, "", fmt.Errorf("reading lexical generation %s: %w", generationID, err)
	}
	if !manifestDigest.Valid {
		return processingstore.LexicalGeneration{}, "", fmt.Errorf(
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
	ctx context.Context, tx *sql.Tx, generation processingstore.LexicalGeneration, streamID string,
	base processingstore.LexicalGeneration,
) (retErr error) {
	//nolint:rowserrcheck // ScanLexicalManifestRows checks rows.Err and closes rows.
	segmentRows, err := tx.QueryContext(ctx, `
		SELECT i.build_id,i.segment_id,i.text
		FROM rendition_lexical_stream_builds b
		JOIN rendition_lexical_index i ON i.build_id=b.build_id
		WHERE b.stream_id=$1 AND b.ordinal>$2 AND b.ordinal<=$3`,
		streamID, base.BuildCount, generation.BuildCount)
	if err != nil {
		return fmt.Errorf("reading lexical generation %s manifest: %w", generation.ID, err)
	}
	segments, err := photostore.ScanLexicalManifestRows(segmentRows, "lexical generation "+generation.ID+" manifest")
	if err != nil {
		return err
	}
	byBuild := make(map[string][]photostore.LexicalManifestRow)
	for _, row := range segments {
		byBuild[row.BuildID] = append(byBuild[row.BuildID], row)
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
func (s *Query) ActiveLexicalGeneration(ctx context.Context) (processingstore.LexicalGeneration, error) {
	return readActiveLexicalGeneration(ctx, s.DB)
}

func readActiveLexicalGeneration(
	ctx context.Context, queryer corestore.RowQuerier,
) (processingstore.LexicalGeneration, error) {
	var generation processingstore.LexicalGeneration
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
		return processingstore.LexicalGeneration{}, corestore.ErrNotFound
	}
	if err != nil {
		return processingstore.LexicalGeneration{}, fmt.Errorf("reading active lexical generation: %w", err)
	}
	return generation, nil
}

// AcquireLexicalGeneration pins the exact generation selected by the current
// lexical head. The caller must release the returned lease. The pin is taken
// inside a write transaction so it cannot interleave with a publication or
// purge that is deciding which generations nothing reads any more.
func (s *Query) AcquireLexicalGeneration(ctx context.Context) (*LexicalGenerationLease, error) {
	var lease *LexicalGenerationLease
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		var err error
		lease, err = s.acquireLexicalGeneration(ctx, tx)
		return err
	})
	if err != nil {
		return nil, err
	}
	return lease, nil
}

func (s *Query) pinLexicalGeneration(generation processingstore.LexicalGeneration, snapshot bool) (*LexicalGenerationLease, bool, uint64) {
	corestore.LexicalGenerationReaders.Lock()
	defer corestore.LexicalGenerationReaders.Unlock()
	state := lexicalReaderStateLocked(s)
	if snapshot {
		state.Snapshots[generation.ID]++
	} else {
		state.Readers[generation.ID]++
	}
	return &LexicalGenerationLease{Generation: generation, store: s, snapshot: snapshot},
		len(state.Collectors) > 0, s.LexicalCollectSeq
}

func (s *Query) acquireLexicalGeneration(
	ctx context.Context, queryer corestore.RowQuerier,
) (*LexicalGenerationLease, error) {
	generation, err := readActiveLexicalGeneration(ctx, queryer)
	if err != nil {
		return nil, err
	}
	lease, _, _ := s.pinLexicalGeneration(generation, false)
	return lease, nil
}

func (s *Query) WithLexicalGenerationRead(
	ctx context.Context, fn func(queryer corestore.MetadataQuerier, generation processingstore.LexicalGeneration) error,
) error {
	_, _, err := s.WithLexicalGenerationReadLease(ctx, false, fn)
	return err
}

func (s *Query) WithLexicalGenerationReadLease(
	ctx context.Context, retainLease bool,
	fn func(queryer corestore.MetadataQuerier, generation processingstore.LexicalGeneration) error,
) (retLease *LexicalGenerationLease, needsConfirm bool, retErr error) {
	if s.PhotoSearchTest != nil && s.PhotoSearchTest.BeforeLexicalReadHook != nil {
		s.PhotoSearchTest.BeforeLexicalReadHook()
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
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		generation, err := readActiveLexicalGeneration(ctx, tx)
		if errors.Is(err, corestore.ErrNotFound) {
			generationID, generationErr := CollectionGenerationTx(ctx, tx)
			if generationErr != nil {
				return generationErr
			}
			if generationID != "" {
				return errors.New("lexical generation changed inside one read snapshot")
			}
		} else if err != nil {
			return err
		} else {
			if retainLease && s.BeforeLexicalPinHook != nil {
				s.BeforeLexicalPinHook()
			}
			var activeAfter bool
			var seqAfter uint64
			lease, activeAfter, seqAfter = s.pinLexicalGeneration(generation, retainLease)
			needsConfirm = retainLease && (activeBefore || activeAfter || seqBefore != seqAfter)
		}
		if s.PhotoSearchTest != nil && s.PhotoSearchTest.AfterLexicalPinHook != nil {
			s.PhotoSearchTest.AfterLexicalPinHook()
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

// ConfirmLexicalGenerationRetained serializes against storage writers after a
// read-bound lease is pinned in memory, proving the generation still exists and
// therefore cannot be collected until the caller releases its lease.
func (s *Query) ConfirmLexicalGenerationRetained(ctx context.Context, generationID string) (bool, error) {
	var exists bool
	err := s.WithSerializedReadTx(ctx, func(tx *sql.Tx) error {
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
	corestore.LexicalGenerationReaders.Lock()
	defer corestore.LexicalGenerationReaders.Unlock()
	if l.released {
		return nil
	}
	l.released = true
	state := corestore.LexicalGenerationReaders.Stores[l.store.Core]
	if state == nil {
		return nil
	}
	counts := state.Readers
	if l.snapshot {
		counts = state.Snapshots
	}
	counts[l.Generation.ID]--
	if counts[l.Generation.ID] == 0 {
		delete(counts, l.Generation.ID)
	}
	corestore.PruneLexicalReaderStateLocked(l.store.Core, state)
	return nil
}

// LeasedLexicalGenerationRoots returns a deterministic snapshot of exact
// generations pinned by this store's current readers and cached snapshots.
func (s *Query) LeasedLexicalGenerationRoots() []LexicalGenerationRoot {
	corestore.LexicalGenerationReaders.Lock()
	defer corestore.LexicalGenerationReaders.Unlock()

	state := corestore.LexicalGenerationReaders.Stores[s.Core]
	if state == nil {
		return nil
	}
	combined := make(map[string]int, len(state.Readers)+len(state.Snapshots))
	for generationID, readerCount := range state.Readers {
		combined[generationID] += readerCount
	}
	for generationID, snapshotCount := range state.Snapshots {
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
func (s *Query) PublishRenditionAndLexicalHeads(
	ctx context.Context, attachment processingstore.RenditionAttachmentRecord,
	head corestore.RenditionHeadRecord, generationID string,
) error {
	return s.publishRenditionAndLexicalHeads(ctx, attachment, head, generationID, nil)
}

// PublishAuthorizedRenditionAndLexicalHeads binds the verified provider
// operation and exact retained outputs to a grant in the transaction that
// makes its rendition and lexical heads visible.
func (s *Query) PublishAuthorizedRenditionAndLexicalHeads(
	ctx context.Context, attachment processingstore.RenditionAttachmentRecord,
	head corestore.RenditionHeadRecord, generationID string,
	authorization processingstore.ProviderOperationAuthorizationRequest,
	operation document.RenditionAuthorization,
) error {
	if authorization.PriorAuthorization == nil {
		return fmt.Errorf("publishing authorized rendition: %w", processingstore.ErrProcessingConsentRequired)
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
	consent                     processingstore.ProviderOperationAuthorizationRequest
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
func (s *Query) PublishRendition(
	ctx context.Context, attachment processingstore.RenditionAttachmentRecord, head corestore.RenditionHeadRecord,
) (processingstore.LexicalGeneration, error) {
	normalized, err := s.normalizeRenditionPublication(attachment, head, nil)
	if err != nil {
		return processingstore.LexicalGeneration{}, err
	}
	var generation processingstore.LexicalGeneration
	err = s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		var err error
		generation, err = ExtendLexicalHeadTx(ctx, tx, []string{normalized.BuildID}, s.PostgresSchema != "")
		if err != nil {
			return err
		}
		return s.PublishRenditionAttachmentsAndLexicalHeadsTx(ctx, tx,
			[]RenditionPublicationPair{{Attachment: normalized, Head: head}}, generation.ID, nil)
	})
	if err != nil {
		return processingstore.LexicalGeneration{}, err
	}
	return generation, nil
}

// ExtendLexicalHeadTx returns a generation that serves the current head plus
// buildIDs. It appends to the head's stream when it can. Without a head, or
// when another generation already extends the head's stream, it stages a
// complete generation instead.
func ExtendLexicalHeadTx(
	ctx context.Context, tx *sql.Tx, buildIDs []string, postgres bool,
) (processingstore.LexicalGeneration, error) {
	generation, err := appendLexicalGenerationTx(ctx, tx, buildIDs, postgres)
	if errors.Is(err, corestore.ErrNotFound) {
		return StageLexicalGenerationExcludingTx(ctx, tx, nil, postgres)
	}
	return generation, err
}

func (s *Query) publishRenditionAndLexicalHeads(
	ctx context.Context, attachment processingstore.RenditionAttachmentRecord,
	head corestore.RenditionHeadRecord, generationID string,
	authorization *providerPublicationAuthorization,
) error {
	if err := processingstore.ValidateCatalogSHA256(generationID, "lexical generation ID"); err != nil {
		return err
	}
	normalized, err := s.normalizeRenditionPublication(attachment, head, authorization)
	if err != nil {
		return err
	}
	return s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		return s.PublishRenditionAttachmentsAndLexicalHeadsTx(ctx, tx,
			[]RenditionPublicationPair{{Attachment: normalized, Head: head}}, generationID, authorization)
	})
}

func (s *Query) normalizeRenditionPublication(
	attachment processingstore.RenditionAttachmentRecord, head corestore.RenditionHeadRecord,
	authorization *providerPublicationAuthorization,
) (processingstore.RenditionAttachmentRecord, error) {
	normalized, err := processingstore.NormalizeRenditionAttachmentRecord(attachment)
	if err != nil {
		return processingstore.RenditionAttachmentRecord{}, fmt.Errorf("publishing rendition attachment: %w", err)
	}
	if err := processingstore.ValidateRenditionHeadRecord(head); err != nil {
		return processingstore.RenditionAttachmentRecord{}, fmt.Errorf("publishing rendition head: %w", err)
	}
	if head.ContentVersionID != normalized.ContentVersionID ||
		head.ProcessingProfileFingerprint != normalized.Profile.Fingerprint ||
		head.AttachmentID != normalized.ID {
		return processingstore.RenditionAttachmentRecord{}, errors.New("rendition head does not resolve through its exact attachment")
	}
	if normalized.VaultID != s.Vault {
		return processingstore.RenditionAttachmentRecord{}, fmt.Errorf(
			"publishing rendition attachment: vault %q does not match store vault %q",
			normalized.VaultID, s.Vault)
	}
	if authorization != nil &&
		(authorization.consent.ProfileFingerprint != normalized.Profile.Fingerprint ||
			authorization.consent.DisclosureFingerprint != normalized.Profile.RenditionDisclosureFingerprint) {
		return processingstore.RenditionAttachmentRecord{}, errors.New("provider authorization does not match rendition publication policy")
	}
	return normalized, nil
}

type RenditionPublicationPair struct {
	Attachment processingstore.RenditionAttachmentRecord
	Head       corestore.RenditionHeadRecord
}

// PublishRenditionAttachmentsAndLexicalHeadsTx is the multi-waiter form used
// by durable rendition jobs. Every attachment/head pair and the lexical head
// become visible in this caller-owned transaction or none of them do.
func (s *Query) PublishRenditionAttachmentsAndLexicalHeadsTx(
	ctx context.Context, tx *sql.Tx, pairs []RenditionPublicationPair, generationID string,
	authorization *providerPublicationAuthorization,
) error {
	allEmailPDF := true
	if len(pairs) == 0 {
		return errors.New("rendition publication requires at least one attachment")
	}
	if err := processingstore.ValidateCatalogSHA256(generationID, "lexical generation ID"); err != nil {
		return err
	}
	for _, pair := range pairs {
		normalized, err := processingstore.NormalizeRenditionAttachmentRecord(pair.Attachment)
		if err != nil {
			return fmt.Errorf("publishing rendition attachment: %w", err)
		}
		if err := processingstore.ValidateRenditionHeadRecord(pair.Head); err != nil {
			return fmt.Errorf("publishing rendition head: %w", err)
		}
		if pair.Head.ContentVersionID != normalized.ContentVersionID ||
			pair.Head.ProcessingProfileFingerprint != normalized.Profile.Fingerprint ||
			pair.Head.AttachmentID != normalized.ID {
			return errors.New("rendition head does not resolve through its exact attachment")
		}
		if err := processingstore.EnsureProcessingProfileTx(ctx, tx, normalized.Profile, s.PostgresSchema != ""); err != nil {
			return err
		}
		build, err := validateRenditionPublicationTx(ctx, tx, normalized, generationID, authorization)
		if err != nil {
			return err
		}
		pdf, err := photostore.ValidateEmailPDFPublication(ctx, tx, normalized, build)
		if err != nil {
			return err
		}
		allEmailPDF = allEmailPDF && pdf != nil
		if authorization != nil {
			if err := s.authorizeRenditionPublicationTx(ctx, tx, build, authorization); err != nil {
				return err
			}
		}
		if err := insertRenditionAttachmentAndHeadTx(ctx, tx, normalized, pair.Head, s.PostgresSchema != ""); err != nil {
			return err
		}
	}
	if allEmailPDF {
		return nil
	}
	if err := validateLexicalPublicationTx(ctx, tx, generationID); err != nil {
		return err
	}
	return s.PublishLexicalHeadTx(ctx, tx, generationID)
}

// validateLexicalPublicationTx proves that generationID may become the
// lexical head. Full validation reads every segment the generation serves,
// so doing it on every publication makes each one slower as the vault grows.
// A generation that extends the current head on the head's stream shares the
// builds the head was validated with. Only the builds after the head's cutoff
// need validation. Any other generation is validated in full.
func validateLexicalPublicationTx(ctx context.Context, tx *sql.Tx, generationID string) error {
	generation, streamID, err := readLexicalGenerationTx(ctx, tx, generationID)
	if errors.Is(err, corestore.ErrNotFound) {
		return fmt.Errorf("lexical generation %s: %w", generationID, corestore.ErrNotFound)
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
			return rejectRenditionHeadsPastCutoffTx(ctx, tx, generation, streamID)
		}
	}
	if err := validateLexicalStreamTx(ctx, tx, generation, streamID, processingstore.LexicalGeneration{}); err != nil {
		return err
	}
	return photostore.ValidateLexicalGenerationCoversCurrentHeadsTx(ctx, tx, generationID)
}

// The active generation covers existing heads, and validateRenditionPublicationTx
// checked every new head against generation. On the same append-only stream,
// keep a partial corruption check for any current head sitting past generation's
// cutoff in the remaining tail. A staged build or a superseded attachment alone
// does not make a head.
func rejectRenditionHeadsPastCutoffTx(
	ctx context.Context, tx *sql.Tx, generation processingstore.LexicalGeneration, streamID string,
) error {
	var missing string
	err := tx.QueryRowContext(ctx, `
		SELECT b.build_id FROM rendition_lexical_stream_builds b
		WHERE b.stream_id=$1 AND b.ordinal>$2 AND EXISTS (
			SELECT 1 FROM rendition_attachments a
			JOIN rendition_heads h ON h.content_version_id=a.content_version_id
			  AND h.profile_fingerprint=a.profile_fingerprint AND h.attachment_id=a.attachment_id
			WHERE a.build_id=b.build_id)
		ORDER BY b.ordinal LIMIT 1`, streamID, generation.BuildCount).Scan(&missing)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("checking lexical generation %s coverage: %w", generation.ID, err)
	}
	return fmt.Errorf("lexical generation %s does not cover published rendition build %s (current rendition head build): %w",
		generation.ID, missing, photostore.ErrLexicalGenerationStale)
}

// validateRenditionPublicationTx proves that one attachment names an exact
// build whose source, profile, artifacts, and lexical rows all agree with the
// catalog and the generation about to become the head.
func validateRenditionPublicationTx(
	ctx context.Context, tx *sql.Tx, normalized processingstore.RenditionAttachmentRecord, generationID string,
	authorization *providerPublicationAuthorization,
) (processingstore.RenditionBuildRecord, error) {
	build, err := processingstore.LoadRenditionBuild(ctx, tx, normalized.BuildID)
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
	if err := processingstore.ValidateRenditionArtifactRolesForProfile(normalized.Profile, build); err != nil {
		return build, err
	}
	var sourceSHA256 string
	if err := tx.QueryRowContext(ctx,
		`SELECT blob_hash FROM content_versions WHERE version_id=$1`, normalized.ContentVersionID,
	).Scan(&sourceSHA256); errors.Is(err, sql.ErrNoRows) {
		return build, fmt.Errorf("content version %s: %w", normalized.ContentVersionID, corestore.ErrNotFound)
	} else if err != nil {
		return build, fmt.Errorf("reading content version %s: %w", normalized.ContentVersionID, err)
	}
	if sourceSHA256 != build.SourceSHA256 {
		return build, errors.New("rendition attachment source does not match content version")
	}
	suppressed, err := processingstore.DerivativeAttachmentSuppressedTx(
		ctx, tx, build.SourceSHA256, normalized.ContentVersionID,
		normalized.Profile.Fingerprint, build.ID)
	if err != nil {
		return build, fmt.Errorf("checking rendition attachment purge suppression: %w", err)
	}
	if suppressed {
		return build, fmt.Errorf("rendition attachment for build %s has an active purge suppression", build.ID)
	}
	if err := processingstore.ValidateRenditionBuildStateTx(ctx, tx, build.ID); err != nil {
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
	expectedBuildRows, err := photostore.ReadCatalogLexicalManifestRowsTx(ctx, tx, build.ID)
	if err != nil {
		return build, err
	}
	indexedBuildRows, err := photostore.ReadLexicalManifestRowsTx(ctx, tx, generationID, build.ID)
	if err != nil {
		return build, err
	}
	if len(indexedBuildRows) != len(expectedBuildRows) ||
		photostore.LexicalManifestDigest(indexedBuildRows) != photostore.LexicalManifestDigest(expectedBuildRows) {
		return build, fmt.Errorf("lexical generation %s does not exactly contain build %s",
			generationID, build.ID)
	}
	return build, nil
}

// authorizeRenditionPublicationTx binds a provider-authorized publication to
// the consent that admitted the provider call and records the operation.
func (s *Query) authorizeRenditionPublicationTx(
	ctx context.Context, tx *sql.Tx, build processingstore.RenditionBuildRecord,
	authorization *providerPublicationAuthorization,
) error {
	authority, err := processingstore.NormalizeConsentAuthority(authorization.consent)
	if err != nil {
		return err
	}
	if !slices.Equal(authority.Inputs, []string{authorization.inputClass}) {
		return errors.New("processing consent input classes do not match rendition build input")
	}
	retained := make([]string, len(build.Artifacts))
	for index, artifact := range build.Artifacts {
		retained[index] = artifact.Role
	}
	slices.Sort(retained)
	retained = slices.Compact(retained)
	if !slices.Equal(authority.Retained, retained) {
		return errors.New("processing consent retained artifact classes do not match rendition build artifacts")
	}
	if _, err := s.AuthorizeProviderOperationTx(
		ctx, tx, authorization.consent, corestore.Now().UTC(),
	); err != nil {
		return fmt.Errorf("authorizing rendition publication: %w", err)
	}
	return nil
}

// insertRenditionAttachmentAndHeadTx records the immutable attachment, or
// proves an existing one names the same metadata, then moves the head.
func insertRenditionAttachmentAndHeadTx(
	ctx context.Context, tx *sql.Tx, normalized processingstore.RenditionAttachmentRecord, head corestore.RenditionHeadRecord, postgres bool,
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
		normalized.Profile.RenditionDisclosureFingerprint, corestore.StoredString(postgres, normalized.Profile.TrustBoundary),
		normalized.AttachedAt)
	if err != nil {
		return fmt.Errorf("inserting rendition attachment %s: %w", normalized.ID, err)
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("checking rendition attachment %s insertion: %w", normalized.ID, err)
	}
	if inserted == 0 {
		stored, err := processingstore.LoadRenditionAttachment(ctx, tx, normalized.ID)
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
	if binding, err := processingstore.EmailPDFBinding(normalized.Profile); err != nil {
		return err
	} else if binding != nil {
		if inserted != 0 {
			return corestore.RecordProcessedTx(ctx, tx, normalized.ContentVersionID, "")
		}
		return nil
	}
	if err := corestore.PublishRenditionHeadTx(ctx, tx, head, postgres); err != nil {
		return err
	}
	if _, err := processingstore.DeleteEmbeddingHeadsTx(ctx, tx, postgres, `content_version_id=$1 AND profile_fingerprint=$2 AND EXISTS (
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

// FTSQuery converts free-form user input into a safe FTS5 query: each
// whitespace-separated term becomes a quoted prefix term. Embedded double
// quotes are doubled per FTS5 string syntax.
func FTSQuery(input string) string {
	var terms []string
	for t := range strings.FieldsSeq(input) {
		// Fields are non-empty; the fixed literal analyzer has no other
		// failure mode. Keep DocBank's prefix operator outside its quotes.
		prepared, _ := lexical.Literal().PrepareLiteral(textmatch.Fold(t))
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
	quotes := lexical.StraightQuotes(query)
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
		return FTSQuery(query), strings.Fields(query), false
	}
	analyzer := lexical.Literal()
	wordless := func(r rune) bool { return unicode.IsPunct(r) || unicode.IsSymbol(r) || unicode.IsSpace(r) }
	var groups, terms []string
	typed := strings.Fields(strings.ReplaceAll(strings.ToLower(quotes), `"`, " "))
	for _, word := range natural.Words {
		var forms []string
		for _, form := range word.Forms {
			literal, _ := analyzer.PreparePhrase(textmatch.Fold(form))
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
		literal, _ := analyzer.PreparePhrase(textmatch.Fold(phrase))
		groups = append(groups, literal.Match)
		terms = append(terms, `"`+phrase+`"`)
	}
	return strings.Join(groups, " AND "), terms, len(natural.Phrases) > 0
}

// NameSearchCandidates leaves filtering and name-based ties to the outer
// query. A candidate cutoff here would discard eligible equal-score names.
func NameSearchCandidates(match string) (sqlquery.Query, error) {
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

func NameSearchPageSQL(names, filter string) string {
	// CROSS JOIN leads from name hits; paging first loads full metadata only for the selected hits.
	return `WITH name_matches AS (` + names + `), name_page AS (
		SELECT n.id,name_matches.score,n.name FROM name_matches CROSS JOIN ` + corestore.NodeFrom + `
		WHERE name_matches.doc_key=n.id AND n.trashed_at IS NULL ` + filter + `
		ORDER BY name_matches.score DESC,n.name,n.id LIMIT ?
	) SELECT ` + corestore.NodeCols + ` FROM name_page CROSS JOIN ` + corestore.NodeFrom + `
		WHERE n.id=name_page.id
		ORDER BY name_page.score DESC,name_page.name,name_page.id`
}

// SearchPage returns live name matches in their established order, followed
// by content-only matches. Keeping the two ranks separate preserves the
// deterministic name-search contract: enabling extraction never reorders or
// hides a filename match that the same limit returned before.
func (s *Query) SearchPage(ctx context.Context, query string, limit int) ([]SearchHit, bool, error) {
	return s.SearchPageWithOptions(ctx, query, limit, SearchOptions{})
}

// SearchPageWithOptions returns live matches that satisfy every requested
// filter. Blank queries select a filter-only page; other queries rank name
// matches before content matches.
func (s *Query) SearchPageWithOptions(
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
	if SearchNeedsQuery(query, opts) {
		return nil, false, ErrSearchQueryRequired
	}
	if fq == "" {
		return s.searchFilterPage(ctx, limit, opts)
	}
	if s.PostgresSchema != "" {
		candidates, truncated, err := s.searchExplainedLexicalCandidates(ctx, query, limit, opts, false, true)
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
	names, err := NameSearchCandidates(fq)
	if err != nil {
		return nil, false, err
	}
	nameArgs := names.Args
	nameArgs = append(nameArgs, filterArgs...)
	nameArgs = append(nameArgs, limit+1)
	rows, err := s.DB.QueryContext(ctx, NameSearchPageSQL(names.SQL, nameFilterSQL), nameArgs...)
	if err != nil {
		return nil, false, fmt.Errorf("searching %q: %w", query, err)
	}
	nameHits, err := ScanSearchRows(rows, SearchMatchName, query)
	if err != nil {
		return nil, false, err
	}
	if len(nameHits) > limit {
		nameHits = nameHits[:limit]
		if err := s.AddSearchPaths(ctx, nameHits); err != nil {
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
	queryContent := func(queryer corestore.MetadataQuerier, generationID string) error {
		streamed := filterSQL == ""
		if !streamed {
			var err error
			streamed, err = streamContentRanks(ctx, queryer, fq, generationID, opts, filterSQL, filterArgs, remaining)
			if err != nil {
				return err
			}
		}
		if streamed {
			contentHits, err = LeadingContentHits(ctx, queryer, query, fq, generationID, seen, remaining+1, filterSQL, filterArgs)
			return err
		}
		// Over-fetch by the name set so overlap cannot conceal truncation.
		cte, from, rank, contentArgs := photostore.ContentSearchMatches(fq, generationID, nil)
		contentQuery := `WITH ` + cte + ` SELECT ` + corestore.NodeCols + ` FROM ` + from + ` WHERE n.trashed_at IS NULL ` + filterSQL + ` ORDER BY ` + rank + `,n.name,n.id LIMIT ?`
		contentArgs = append(contentArgs, filterArgs...)
		contentArgs = append(contentArgs, remaining+len(nameHits)+1)
		rows, err := queryer.QueryContext(ctx, contentQuery, contentArgs...)
		if err != nil {
			return fmt.Errorf("searching extracted content for %q: %w", query, err)
		}
		contentHits, err = ScanSearchRows(rows, SearchMatchContent, query)
		contentHits = slices.DeleteFunc(contentHits, func(hit SearchHit) bool {
			_, duplicate := seen[hit.Node.ID]
			return duplicate
		})
		return err
	}
	err = s.WithLexicalGenerationRead(ctx, func(
		queryer corestore.MetadataQuerier, generation processingstore.LexicalGeneration,
	) error {
		return queryContent(queryer, generation.ID)
	})
	if err != nil {
		return nil, false, err
	}
	truncated := len(contentHits) > remaining
	if truncated {
		contentHits = contentHits[:remaining]
	}
	hits := make([]SearchHit, 0, len(nameHits)+len(contentHits))
	hits = append(hits, nameHits...)
	hits = append(hits, contentHits...)
	if err := s.AddSearchPaths(ctx, hits); err != nil {
		return nil, false, err
	}
	return hits, truncated, nil
}

// WithSearchOptionsTx binds photo predicates to the read snapshot consuming them.
// The generation lease also keeps publication from collecting their FTS rows.
func (s *Query) WithSearchOptionsTx(ctx context.Context, opts SearchOptions, fn func(*sql.Tx, SearchOptions) error) error {
	return s.WithReadTx(ctx, func(tx *sql.Tx) (retErr error) {
		if opts.PhotoScope != nil {
			lease, err := s.acquireLexicalGeneration(ctx, tx)
			if err != nil && !errors.Is(err, corestore.ErrNotFound) {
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
func (s *Query) photoSearchFragment(ctx context.Context, queryer corestore.MetadataQuerier, request photostore.PhotoBrowseRequest) (photostore.CompiledQueryFragment, error) {
	request.Query.Mode = querypkg.ModeLexical
	compiled, err := (QueryCompiler{PhotoDisplayMetadata: true, photoHidden: request.Hidden}).Compile(ctx, request.Query, QueryResolver{Q: queryer, Postgres: s.PostgresSchema != ""})
	if err != nil {
		return photostore.CompiledQueryFragment{}, err
	}
	generation, err := readActiveLexicalGeneration(ctx, queryer)
	if err != nil && !errors.Is(err, corestore.ErrNotFound) {
		return photostore.CompiledQueryFragment{}, err
	}
	scope, err := photostore.NewPhotoBrowseScope(ctx, queryer, compiled, generation.ID, request.Coverage, request.Hidden)
	if err != nil {
		return photostore.CompiledQueryFragment{}, err
	}
	statement, args, err := scope.BindFragment(`SELECT n.id FROM ` + photostore.PhotoJoins(photostore.PhotoBrowseDisplayFrom, compiled.Postgres) + ` WHERE ` + scope.Where())
	return photostore.CompiledQueryFragment{SQL: statement, Args: args}, err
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
func (s *Query) NormalizeSearchOptions(ctx context.Context, opts SearchOptions) (SearchOptions, error) {
	return s.NormalizeSearchOptionsWithQuerier(ctx, s.DB, opts)
}

func (s *Query) NormalizeSearchOptionsWithQuerier(
	ctx context.Context, queryer corestore.RowQuerier, opts SearchOptions,
) (SearchOptions, error) {
	if err := ValidateSearchDirectoryScope(opts.UnderNodeID, opts.UnderPath); err != nil {
		return SearchOptions{}, err
	}
	if opts.PDFFilter != "" {
		predicate, err := CompilePDFFilter(ctx, opts.PDFFilter, s.PostgresSchema != "")
		if err != nil {
			return SearchOptions{}, err
		}
		opts.pdfPredicate = predicate
	}
	if fenceLimit := s.SearchSourceFenceLimit(); len(opts.ContentVersionIDs) > fenceLimit {
		return SearchOptions{}, fmt.Errorf("search source fence exceeds %d content versions",
			fenceLimit)
	}
	if len(opts.ContentVersionIDs) != 0 {
		ids := slices.Clone(opts.ContentVersionIDs)
		sort.Strings(ids)
		for index, id := range ids {
			if err := corestore.ValidateUUIDv4(id); err != nil {
				return SearchOptions{}, errors.New("search source fence contains an invalid content version ID")
			}
			if index > 0 && ids[index-1] == id {
				return SearchOptions{}, errors.New("search source fence contains a duplicate content version ID")
			}
		}
		opts.ContentVersionIDs = ids
	}
	if opts.TagID != "" {
		if err := corestore.ValidateUUIDv4(opts.TagID); err != nil {
			return SearchOptions{}, fmt.Errorf("search tag %q: %w", opts.TagID, corestore.ErrNotFound)
		}
		// Scope validation needs the definition, not its assignment count.
		var exists bool
		if err := queryer.QueryRowContext(ctx,
			`SELECT EXISTS(SELECT 1 FROM tags WHERE id=$1)`, opts.TagID).Scan(&exists); err != nil {
			return SearchOptions{}, fmt.Errorf("search tag %q: %w", opts.TagID, err)
		}
		if !exists {
			return SearchOptions{}, fmt.Errorf("search tag %q: %w", opts.TagID, corestore.ErrNotFound)
		}
	}
	normalizedMIME, err := NormalizeSearchMIMEType(opts.MIMEType)
	if err != nil {
		return SearchOptions{}, err
	}
	opts.MIMEType = normalizedMIME
	var directory corestore.Node
	if opts.UnderPath != "" {
		directory, err = s.NodeByPathIn(ctx, queryer, opts.UnderPath)
		if err != nil {
			if errors.Is(err, vaultrecord.ErrInvalidName) {
				return SearchOptions{}, fmt.Errorf("%w: %s", ErrInvalidSearchScope, err.Error())
			}
			return SearchOptions{}, err
		}
		opts.UnderNodeID = directory.ID
		// Canonical options retain only the resolved identity, so downstream
		// normalization can validate them again without conflicting selectors.
		opts.UnderPath = ""
	} else if opts.UnderNodeID != 0 {
		directory, err = corestore.NodeByIDQuery(ctx, queryer, opts.UnderNodeID)
		if err != nil {
			return SearchOptions{}, fmt.Errorf("search directory node %d: %w", opts.UnderNodeID, err)
		}
	}
	if opts.UnderNodeID != 0 {
		if directory.TrashedAt != nil {
			return SearchOptions{}, fmt.Errorf("search directory node %d is trashed: %w",
				opts.UnderNodeID, corestore.ErrNotFound)
		}
		if !directory.IsDir() {
			return SearchOptions{}, fmt.Errorf("search scope node %d: %w", opts.UnderNodeID, corestore.ErrNotDir)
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
func (s *Query) searchFilterPage(
	ctx context.Context, limit int, opts SearchOptions,
) ([]SearchHit, bool, error) {
	filterSQL, args := SearchFilterSQL(opts, s.PostgresSchema != "", 0)
	args = append(args, limit+1)
	limitParameter := "?"
	if s.PostgresSchema != "" {
		limitParameter = "$" + strconv.Itoa(len(args))
	}
	rows, err := s.DB.QueryContext(ctx, `
		WITH RECURSIVE page AS (
			SELECT n.id, n.parent_id, n.name, n.modified_at
			FROM `+corestore.NodeFrom+`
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
		SELECT `+corestore.NodeCols+`, paths.path
		FROM `+corestore.NodeFrom+`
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
	filter, args := SearchFilterSQL(opts, false, 0)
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

func SearchFilterSQL(opts SearchOptions, postgres bool, offset int) (string, []any) {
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
	dialect := corestore.MetadataJSONDialect{Postgres: postgres}
	if opts.PDFFilter != "" {
		predicate := opts.pdfPredicate.SQL
		if postgres {
			predicate = photostore.BindCompiledPostgresRead(predicate, offset)
		}
		clauses = append(clauses, "AND ("+predicate+")")
		args = append(args, opts.pdfPredicate.Args...)
	}
	if opts.SourcePresent {
		clauses = append(clauses, "AND "+sourcePresentSQL)
	}
	if opts.photoFilter.SQL != "" {
		filter := opts.photoFilter.SQL
		if postgres {
			filter = photostore.BindCompiledPostgresRead(filter, offset+len(args))
		}
		clauses = append(clauses, `AND n.id IN (`+filter+`)`)
		args = append(args, opts.photoFilter.Args...)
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
			SELECT value FROM `+dialect.ArrayValues(parameter())+`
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
		clauses = append(clauses, `AND `+processingstore.MimeBaseSQL(postgres, "cv.mime_type")+`=`+parameter())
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
	return parsed.UTC().Format(corestore.TimestampLayout), nil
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

func ScanSearchRows(rows *sql.Rows, match, query string) ([]SearchHit, error) {
	defer func() { _ = rows.Close() }()
	var hits []SearchHit
	for rows.Next() {
		n, err := corestore.ScanNode(rows)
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

func (s *Query) AddSearchPaths(ctx context.Context, hits []SearchHit) error {
	if len(hits) == 0 {
		return nil
	}
	ids := make([]int64, len(hits))
	for i := range hits {
		ids[i] = hits[i].Node.ID
	}
	paths, err := s.PathsOf(ctx, s.DB, ids)
	if err != nil {
		return err
	}
	for i := range hits {
		hits[i].Path = paths[i]
	}
	return nil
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

func (h *contentHitHeap) Len() int { return len(*h) }

func (h *contentHitHeap) Less(i, j int) bool { return compareContentHit((*h)[i], (*h)[j]) > 0 }

func (h *contentHitHeap) Swap(i, j int) { (*h)[i], (*h)[j] = (*h)[j], (*h)[i] }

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

// A single import can fill the start of the index but rank behind later
// files. Compare both ends in score order without ranking the entire index.
// Project eligibility so LIMIT bounds the sample, not the qualifying rows.
func streamContentRanks(ctx context.Context, q corestore.MetadataQuerier, match, generation string, opts SearchOptions, filter string, filterArgs []any, remaining int) (bool, error) {
	if (filter != "" && opts.TagID == "" && opts.MIMEType == "") || len(opts.SelectedBuilds) != 0 || len(opts.ContentVersionIDs) != 0 {
		return false, nil
	}
	from, where, index, args := contentRankSource(match, generation)
	const sampleSize = 128
	probe := `SELECT n.id, (1 ` + filter + `) AS eligible, ` + index + `.rank AS score FROM ` + from + ` WHERE ` + where + ` AND n.trashed_at IS NULL ORDER BY ` + index + `.rowid`
	args = slices.Concat(filterArgs, args, []any{sampleSize / 2})
	var eligible, files, largestTie, leading int
	err := q.QueryRowContext(ctx, `WITH sample AS (
		SELECT * FROM (`+probe+` LIMIT ?)
		UNION ALL SELECT * FROM (`+probe+` DESC LIMIT ?)
	), ranked AS (SELECT *,ntile(2) OVER (ORDER BY score) AS half,
		count(*) FILTER (WHERE eligible) OVER (PARTITION BY score) AS tied FROM sample)
	SELECT count(*),count(DISTINCT id),coalesce(max(tied),0),count(*) FILTER (WHERE half=1) FROM ranked WHERE eligible`, slices.Concat(args, args)...).Scan(&eligible, &files, &largestTie, &leading)
	if err != nil {
		return false, fmt.Errorf("sampling content matches: %w", err)
	}
	if filter == "" {
		return eligible < sampleSize || largestTie*2 < eligible, nil
	}
	if eligible < 8 || largestTie*2 >= eligible || leading*4 < eligible {
		return false, nil
	}
	var enough bool
	err = q.QueryRowContext(ctx, `SELECT
		(?='' OR EXISTS(SELECT 1 FROM node_tags WHERE tag_id=? LIMIT 1 OFFSET ?))
		AND EXISTS(SELECT 1 FROM `+index+` WHERE `+index+` MATCH ? LIMIT 1 OFFSET ?)`,
		opts.TagID, opts.TagID, 2*remaining, match, 2*remaining*sampleSize/files).Scan(&enough)
	if err != nil {
		return false, fmt.Errorf("checking content match count: %w", err)
	}
	return enough, nil
}

func contentRankSource(match, generation string) (from, where, index string, args []any) {
	from, where, args = photostore.ContentSearchSource(match, generation, nil, "CROSS JOIN")
	var version string
	index, version = `rendition_lexical_fts`, `a.content_version_id`
	if generation == "" {
		index, version = `content_fts`, `cv.version_id`
		from += ` CROSS JOIN content_versions cv ON cv.blob_hash=content_fts.blob_hash`
	} else {
		from += ` CROSS JOIN content_versions cv ON cv.version_id=a.content_version_id`
	}
	from += ` CROSS JOIN nodes n ON n.id=cv.node_id AND n.current_version_id=` + version
	if generation == "" {
		from += ` CROSS JOIN text_searchable_versions tsv ON tsv.version_id=cv.version_id`
	}
	return from, where, index, args
}

func LeadingContentHits(ctx context.Context, queryer corestore.MetadataQuerier, query, match, generation string, seen map[int64]struct{}, n int, filter string, filterArgs []any) ([]SearchHit, error) {
	from, where, index, args := contentRankSource(match, generation)
	args = append(args, filterArgs...)
	streamRows, err := queryer.QueryContext(ctx, `SELECT n.id,n.name,`+index+`.rank FROM `+from+` WHERE `+where+` AND n.trashed_at IS NULL `+filter+` ORDER BY `+index+`.rank`, args...)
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
	rows, err := queryer.QueryContext(ctx, `SELECT `+corestore.NodeCols+` FROM json_each(?) page CROSS JOIN `+corestore.NodeFrom+` WHERE n.id=page.value ORDER BY CAST(page.key AS INTEGER)`, string(encoded))
	if err != nil {
		return nil, fmt.Errorf("loading content hits: %w", err)
	}
	return ScanSearchRows(rows, SearchMatchContent, query)
}
