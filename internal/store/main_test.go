package store_test

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"go.kenn.io/docbank/internal/storetest"
)

func TestMain(m *testing.M) {
	// go test names a subtest with its spaces replaced.
	var catalogs []string
	for _, name := range slices.Sorted(maps.Keys(metadataImportCatalogSeeds())) {
		catalogs = append(catalogs, strings.ReplaceAll(name, " ", "_"))
	}
	storetest.Main(m, backendSuites, map[string][]string{"metadata-import/MetadataImportCatalogs": catalogs}, printBackendMaintenance)
}
