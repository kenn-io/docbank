package store

import (
	"go.kenn.io/docbank/internal/auditstore"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/productionstore"
	"go.kenn.io/docbank/internal/querystore"
)

var metadataCodecs = corestore.IndexMetadataCodecs(
	coreMetadataTables, peoplestore.EmailMetadataTables, productionstore.MailboxMetadataTables, processingstore.PageMetadataTables,
	productionstore.PackageMetadataTables, productionstore.PackageImportMetadataTables, productionstore.BatesMetadataTables, photostore.PhotoMetadataTables, photostore.PhotoHiddenMetadataTables, photostore.PhotoCheckoutMetadataTables,
	peoplestore.PersonMetadataTables, querystore.ProcessingMetadataTables, processingstore.EmbeddingMetadataTables, auditstore.AuditMetadataTables,
	[]corestore.MetadataRecordCodec{
		peoplestore.EmailDocumentPublicationMetadata, productionstore.ExportAuthorityMetadata,
		processingstore.CurrentRenditionRootMetadata, processingstore.DerivativePurgeSuppressionMetadata, photostore.PhotoFaceMetadata, photostore.PhotoSuggestionMetadata, photostore.PhotoSidecarDateMetadata,
	},
)

// MetadataRequiredFields: Media's five kinds merge in from media_metadata.go's init until #733 converts them.
var MetadataRequiredFields, MetadataNullableFields = corestore.MetadataFieldMaps(metadataCodecs)
