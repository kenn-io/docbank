package mcp

import (
	"reflect"
	"slices"

	"go.kenn.io/docbank/internal/api"
)

func answerContentEvidence(result api.DocumentSearchResult) []api.DocumentEvidenceReference {
	evidence := make([]api.DocumentEvidenceReference, 0, len(result.Evidence))
	for _, item := range result.Evidence {
		if answerContentKind(item.Kind) {
			evidence = append(evidence, item)
		}
	}
	return evidence
}

func sameAnswerLead(a, b api.DocumentSearchResult) bool {
	return a.NodeID == b.NodeID && a.ContentVersionID == b.ContentVersionID && a.Path == b.Path
}

func sameAnswerSearchResult(a, b api.DocumentSearchResult) bool {
	aHasContent := answerContentExcerpt(a)
	bHasContent := answerContentExcerpt(b)
	if aHasContent != bHasContent {
		return false
	}
	if !aHasContent {
		return sameAnswerLead(a, b)
	}
	if a.ContentVersionID != b.ContentVersionID || a.Excerpt != b.Excerpt {
		return false
	}
	return reflect.DeepEqual(answerContentEvidence(a), answerContentEvidence(b))
}

// mergeAnswerLeadEvidence adds a term search's evidence to a lead the question
// already found. Term searches never rerank, so relevance stays the question's.
func mergeAnswerLeadEvidence(existing *api.DocumentSearchResult, candidate api.DocumentSearchResult) {
	evidence := slices.Clone(existing.Evidence)
	for _, item := range candidate.Evidence {
		if !slices.ContainsFunc(evidence, func(existing api.DocumentEvidenceReference) bool {
			return reflect.DeepEqual(existing, item)
		}) {
			evidence = append(evidence, item)
		}
	}
	existing.Evidence = evidence
}

func mergeAnswerSearchResults(questionHits []api.DocumentSearchResult, terms []api.DocumentSearchReport, limit int) ([]api.DocumentSearchResult, bool) {
	questionHits = slices.Clone(questionHits)
	maxResults := 0
	for _, report := range terms {
		maxResults = max(maxResults, len(report.Results))
	}
	var merged []*api.DocumentSearchResult
	seen := make([]*api.DocumentSearchResult, 0, len(questionHits))
	questionHitIndexes := make(map[*api.DocumentSearchResult]int, len(questionHits))
	questionEmitted := make([]bool, len(questionHits))
	for index := range questionHits {
		hit := &questionHits[index]
		seen = append(seen, hit)
		questionHitIndexes[hit] = index
	}
	questionIndex := 0
	emitNextQuestion := func() {
		for questionIndex < len(questionHits) {
			index := questionIndex
			questionIndex++
			if questionEmitted[index] {
				continue
			}
			merged = append(merged, seen[index])
			questionEmitted[index] = true
			return
		}
	}
	for index := range maxResults {
		for _, report := range terms {
			if index >= len(report.Results) {
				continue
			}
			emitNextQuestion()
			candidate := &report.Results[index]
			var duplicate *api.DocumentSearchResult
			for _, existing := range seen {
				if sameAnswerSearchResult(*existing, *candidate) {
					duplicate = existing
					break
				}
			}
			if duplicate != nil {
				if !answerContentExcerpt(*candidate) {
					mergeAnswerLeadEvidence(duplicate, *candidate)
				}
				if index, isQuestionHit := questionHitIndexes[duplicate]; isQuestionHit && !questionEmitted[index] {
					merged = append(merged, duplicate)
					questionEmitted[index] = true
				}
				continue
			}
			seen = append(seen, candidate)
			merged = append(merged, candidate)
		}
	}
	for ; questionIndex < len(questionHits); questionIndex++ {
		if questionEmitted[questionIndex] {
			continue
		}
		merged = append(merged, seen[questionIndex])
		questionEmitted[questionIndex] = true
	}

	truncated := len(merged) > limit
	if truncated {
		merged = merged[:limit]
	}
	hits := make([]api.DocumentSearchResult, len(merged))
	for index, hit := range merged {
		hits[index] = *hit
		hits[index].Rank = index + 1
	}
	return hits, truncated
}
