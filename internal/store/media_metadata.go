package store

import (
	"go.kenn.io/docbank/internal/processingstore"
	"maps"
)

func init() {
	maps.Copy(metadataRequiredFields, processingstore.MediaMetadataRequiredFields)
	maps.Copy(metadataNullableFields, processingstore.MediaMetadataNullableFields)
}
