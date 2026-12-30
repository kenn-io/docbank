package querystore

type MetadataExtractedText struct {
	Type             string  `json:"type"`
	BlobHash         string  `json:"blob_hash" db:"blob_hash"`
	Extractor        string  `json:"extractor" db:"extractor,bytes"`
	ExtractorVersion int64   `json:"extractor_version" db:"extractor_version"`
	Status           string  `json:"status" db:"status"`
	Error            *string `json:"error" db:"error,bytes"`
	Attempts         int64   `json:"attempts" db:"attempts"`
	Text             *string `json:"text" db:"text,bytes"`
	ExtractedAt      string  `json:"extracted_at" db:"extracted_at"`
}

const MetadataSavedQueryType = "saved_query"

const MetadataSavedQueryRunType = "saved_query_run"
