package storetest

import (
	"go.kenn.io/docbank/internal/auditstore"
)

func BlobHashes(blobs []auditstore.BlobInfo) []string {
	hashes := make([]string, 0, len(blobs))
	for _, blob := range blobs {
		hashes = append(hashes, blob.Hash)
	}
	return hashes
}
