package storetest

import (
	"os"
)

// IngestBenchmarkSizes adds a 100k-file folder when DOCBANK_INGEST_SCALE=1.
func IngestBenchmarkSizes(sizes ...int) []int {
	if os.Getenv("DOCBANK_INGEST_SCALE") == "1" {
		sizes = append(sizes, 100000)
	}
	return sizes
}
