package peoplestore

// PurgeReport is the complete live-vault mutation receipt. Physical derivative
// blobs remain cataloged for the ordinary location-aware GC pass named by
// PhysicalDerivativeBlobsPendingGC. Immutable backup repositories are outside
// this mutation boundary and are never rewritten.
type PurgeReport struct {
	RemovedEmailHeads                int
	RemovedEmailAttachments          int
	RemovedEmailGenerations          int
	RemovedEmailPartArtifacts        int
	RemovedHeads                     int
	RemovedAttachments               int
	RemovedBuilds                    int
	RemovedArtifacts                 int
	RemovedUnits                     int
	RemovedLexicalSegments           int
	RemovedLexicalGenerations        int
	RemovedLexicalRows               int
	RemovedLegacyCacheRows           int
	RemovedEmbeddingHeads            int
	RemovedEmbeddingSets             int
	RemovedEmbeddingInputGenerations int
	RemovedEmbeddingVectorSets       int
	ExpiredRootsRemoved              int
	RetainedBuildIDs                 []string
	RetainedLexicalGenerations       []string
	PhysicalDerivativeBlobsPendingGC []string
	ImmutableBackupCopiesUntouched   bool
}
