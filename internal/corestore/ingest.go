package corestore

import (
	"go.kenn.io/docbank/internal/query"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func publicProvenanceSourceKind(kind string) string {
	if query.IsEmbeddedSourceKind(kind) {
		return kind[len(vaultrecord.CallerSuppliedSourceKindPrefix):]
	}
	return kind
}
