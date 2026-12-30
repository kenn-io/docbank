package processingstore

// MaxSearchSourceFenceIDs is the shared hard bound for exact search authority.
const MaxSearchSourceFenceIDs = 4096

// LexicalGeneration identifies one complete, immutable FTS projection. Rows
// remain unreachable until rendition and lexical heads are flipped together.
type LexicalGeneration struct {
	ID             string
	SegmentCount   int
	ManifestDigest string
	BuildCount     int
}
