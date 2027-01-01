package storetest

import (
	"strings"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
)

func TestMediaOperation(verb, principal string) processingstore.MediaOperation {
	id, _ := corestore.NewUUIDv4()
	return processingstore.MediaOperation{ID: id, Principal: principal, Verb: verb, RequestSHA256: strings.Repeat("a", 64)}
}
