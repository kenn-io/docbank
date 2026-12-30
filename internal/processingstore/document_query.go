package processingstore

type DocumentRenditionIdentity struct {
	ProfileFingerprint string
	AttachmentID       string
	BuildID            string
}

type DocumentSummary struct {
	NodeID                int64
	ContentVersionID      string
	Path                  string
	Name                  string
	MediaType             string
	Size                  int64
	ModifiedAt            string
	LatestProcessingState string
	ActiveRenditions      []DocumentRenditionIdentity
}
