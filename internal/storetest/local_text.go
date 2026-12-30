package storetest

import (
	"go.kenn.io/docbank/internal/processingstore"
)

func VersionIDsForLocalText(items []processingstore.DocumentSummary) []string {
	ids := make([]string, len(items))
	for i, item := range items {
		ids[i] = item.ContentVersionID
	}
	return ids
}
