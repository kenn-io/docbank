package loadfile

import (
	"slices"
	"strings"
)

// firstNumbers returns the first Bates numbers a record declares. Without a
// mapped one, an unmapped BEGBATES column counts.
func firstNumbers(record Record) []string {
	var mapped, unmapped []string
	for _, field := range record.Fields {
		switch {
		case field.Raw == "":
		case field.Canonical == "loadfile.label.begin" || field.Canonical == "loadfile.label.assigned.begin":
			mapped = append(mapped, field.Raw)
		case field.Canonical == "" && strings.EqualFold(field.Column, "BEGBATES"):
			unmapped = append(unmapped, field.Raw)
		}
	}
	if len(mapped) > 0 {
		return mapped
	}
	return unmapped
}

// PageMapDocuments returns, for each name that starts a document in the page
// map, the indexes of the records it can mean. Exactly one index resolves the
// name. A map that only document IDs, or only first Bates numbers, can explain
// is read that way. Otherwise a name can match either. Preflight and import
// both use this, so they agree on which record owns each page.
func PageMapDocuments(records []Record, images []ImageRef) map[string][]int {
	byID := make(map[string]int, len(records))
	byNumber := make(map[string][]int, len(records))
	for index, record := range records {
		if _, exists := byID[record.DocID]; !exists && record.DocID != "" {
			byID[record.DocID] = index
		}
		for _, number := range firstNumbers(record) {
			if found := byNumber[number]; len(found) == 0 || found[len(found)-1] != index {
				byNumber[number] = append(found, index)
			}
		}
	}
	allIDs, allNumbers := true, true
	for _, image := range images {
		if image.DocumentBreak {
			_, isID := byID[image.ImageKey]
			allIDs = allIDs && isID
			allNumbers = allNumbers && len(byNumber[image.ImageKey]) == 1
		}
	}
	result := make(map[string][]int)
	for _, image := range images {
		if _, done := result[image.ImageKey]; done || !image.DocumentBreak {
			continue
		}
		index, isID := byID[image.ImageKey]
		matches := byNumber[image.ImageKey]
		switch {
		case allIDs && !allNumbers:
			matches = []int{index}
		case allNumbers && !allIDs:
		case isID && !slices.Contains(matches, index):
			matches = append(slices.Clone(matches), index)
			slices.Sort(matches)
		}
		result[image.ImageKey] = matches
	}
	return result
}
