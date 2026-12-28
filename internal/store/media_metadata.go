package store

import (
	"go.kenn.io/docbank/internal/processingstore"
	"maps"
)

func init() {
	maps.Copy(MetadataRequiredFields, processingstore.MediaMetadataRequiredFields)
	maps.Copy(MetadataNullableFields, processingstore.MediaMetadataNullableFields)
}
