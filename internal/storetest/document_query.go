package storetest

import (
	"go.kenn.io/docbank/internal/processingstore"
)

func DocumentCatalogPaths(items []processingstore.DocumentSummary) []string {
	paths := make([]string, len(items))
	for index, item := range items {
		paths[index] = item.Path
	}
	return paths
}
