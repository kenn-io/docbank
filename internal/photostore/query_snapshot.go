package photostore

import (
	"context"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
)

// SnapshotMember is the exact node/content authority frozen by a snapshot.
type SnapshotMember struct {
	AssetID          string `json:"asset_id,omitempty"`
	NodeID           int64  `json:"node_id"`
	ContentVersionID string `json:"content_version_id"`
	BlobHash         string `json:"blob_hash"`
	Size             int64  `json:"size"`
	Revision         int64  `json:"revision"`
}

// SnapshotFacetValue is one counted and optionally selected facet value.
type SnapshotFacetValue struct {
	SelectedPersonIDs []string `json:"selected_person_ids,omitzero"`
	Key               string   `json:"key"`
	Label             string   `json:"label"`
	Count             int64    `json:"count"`
	Selected          bool     `json:"selected"`
	Roles             []string `json:"roles,omitzero"`
}

// SnapshotFacet is either a complete count projection or an explicit unavailable result.
type SnapshotFacet struct {
	Dimension string               `json:"dimension"`
	Available bool                 `json:"available"`
	Reason    string               `json:"reason"`
	Total     *int64               `json:"total"`
	Values    []SnapshotFacetValue `json:"values"`
	Missing   *int64               `json:"missing"`
	Other     *int64               `json:"other"`
}

func ValidateSnapshotCoverageProfile(ctx context.Context, q corestore.MetadataQuerier, selection CoverageSelection) error {
	var exists bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM processing_profiles WHERE profile_fingerprint=$1)`, selection.ProfileFingerprint).Scan(&exists); err != nil {
		return err
	}
	if exists {
		_, err := processingstore.LoadProcessingProfile(ctx, q, selection.ProfileFingerprint)
		return err
	}
	return nil
}
