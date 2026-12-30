package photostore

import (
	"go.kenn.io/docbank/internal/processingstore"
)

// PhotoRanking pins ranked asset membership and retrieval mode for a snapshot.
type PhotoRanking struct {
	CoverageIncomplete bool             `json:"coverage_incomplete,omitempty"`
	Truncated          bool             `json:"truncated,omitempty"`
	RequestedMode      string           `json:"requested_mode"`
	ActualMode         string           `json:"actual_mode"`
	FallbackReason     string           `json:"fallback_reason,omitempty"`
	Members            []SnapshotMember `json:"-"`
}

// CurrentImageEmbeddingSQL accepts catalog-owned SQL expressions.
func CurrentImageEmbeddingSQL(version, evidence string) string {
	return processingstore.CurrentImageEmbeddingPreviewSQL(version, `image_preview.checksum=`+evidence)
}
