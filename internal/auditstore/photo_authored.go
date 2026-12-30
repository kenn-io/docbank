package auditstore

// PhotoRepresentativeChange records one asset's burst representative rank.
// The asset revision guards undo; a nil rank is no explicit choice.
type PhotoRepresentativeChange struct {
	AssetID        string `json:"asset_id" format:"uuid"`
	BeforeRevision int64  `json:"before_revision" minimum:"1"`
	AfterRevision  int64  `json:"after_revision" minimum:"2"`
	Before         *int64 `json:"before,omitzero" minimum:"1"`
	After          *int64 `json:"after,omitzero" minimum:"1"`
}
