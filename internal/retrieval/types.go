package retrieval

import (
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/embedding"
	"go.kenn.io/docbank/internal/querystore"
)

const (
	DefaultCandidateLimit = embedding.DefaultCandidateLimit
	MaxCandidateLimit     = embedding.MaxCandidateLimit
	ReciprocalRankK       = embedding.DefaultReciprocalRankConstant
)

type Mode string

const (
	ModeAuto     Mode = "auto"
	ModeLexical  Mode = "lexical"
	ModeSemantic Mode = "semantic"
	ModeHybrid   Mode = "hybrid"
)

type Lane string

const (
	LaneLexical  Lane = "lexical"
	LaneSemantic Lane = "semantic"
)

type DocumentIdentity struct {
	BuildID          string
	VaultID          string
	NodeID           int64
	ContentVersionID string
}

// MediaTimeSpan is one exact half-open interval in retained media.
type MediaTimeSpan struct {
	StartMS int64 `json:"start_ms"`
	EndMS   int64 `json:"end_ms"`
}

// EvidenceReference cites the authority behind one result. NodeName is set
// only on node_name evidence: the name read with that match, which
// revalidation requires to be unchanged.
type EvidenceReference struct {
	MediaSources           []MediaSource
	Kind                   string
	NodeName               string
	VaultID                string
	NodeID                 int64
	NodeRevision           int64
	ContentVersionID       string
	VectorSpaceID          string
	EmbeddingSetID         string
	InputGenerationID      string
	InputID                string
	InputKind              document.EmbeddingInputKind
	BuildID                string
	SegmentID              string
	BlobHash               string
	SourceManifestChecksum string
	TimeSpan               *MediaTimeSpan
}

type MediaSource struct {
	SourceID         string
	SourceVersionID  string
	ContentVersionID string
}

type MediaSourceSelector struct {
	SourceID, SourceVersionID, ContentVersionID string
	SuppliedInputIDs                            []string
}

func (source MediaSourceSelector) Identity() MediaSource {
	return MediaSource{SourceID: source.SourceID, SourceVersionID: source.SourceVersionID,
		ContentVersionID: source.ContentVersionID}
}

type Candidate struct {
	// photoBlobHash groups copies before the shared fusion limit.
	photoBlobHash string
	Document      DocumentIdentity
	Lane          Lane
	Rank          int
	Score         float64
	VectorSpaceID string
	Path          string
	Excerpt       string
	Evidence      []EvidenceReference
}

type Contribution struct {
	Lane         Lane
	Rank         int
	Contribution float64
}

type ResultValidity struct {
	State                      document.ValidityState
	SupersededBy               []ValiditySuccessor
	EffectiveFrom, EffectiveTo string
}

type ValiditySuccessor struct {
	NodeID              int64
	Path, EffectiveFrom string
}

type Result struct {
	Validity        *ResultValidity
	Document        DocumentIdentity
	Rank            int
	Score           float64
	RerankRelevance *float64
	Path            string
	Excerpt         string
	LexicalRank     int
	SemanticRank    int
	Evidence        []EvidenceReference
	Explanation     []Contribution
	rerankExcerpt   string
}

type CoverageState string

const (
	CoverageUnknown    CoverageState = "unknown"
	CoverageComplete   CoverageState = "complete"
	CoverageIncomplete CoverageState = "incomplete"
)

type Coverage struct {
	CompleteContentVersionIDs []string
	BindingRequired           bool
	ScopedDocuments           int
	CompleteDocuments         int
	State                     CoverageState
}

type Degradation string

const (
	DegradationNone                Degradation = ""
	DegradationSemanticUnavailable Degradation = "semantic_unavailable"
	DegradationExpansionDegraded   Degradation = "query_expansion_degraded"
	DegradationRerankingDegraded   Degradation = "reranking_degraded"
)

type TraceCode string

const (
	TraceLexicalCandidates  TraceCode = "lexical_candidates"
	TraceSemanticCandidates TraceCode = "semantic_candidates"
	TraceFusedCandidates    TraceCode = "fused_candidates"
	TraceRerankedCandidates TraceCode = "reranked_candidates"
)

type TraceEvent struct {
	Code  TraceCode
	Count int
}

type MediaSelection struct {
	SourceID, SourceVersionID, ContentVersionID string
	Origin, SuppliedInputID, Completeness       string
}

type Report struct {
	AsOf                 string
	MediaSelections      []MediaSelection
	MediaSourceSelection bool
	RequestedMode        Mode
	ActualMode           Mode
	Coverage             Coverage
	Results              []Result
	Truncated            bool
	Trace                []TraceEvent
	Degradations         []Degradation
	Receipts             []ProviderReceipt
}

type Query struct {
	Text  string
	Mode  Mode
	Limit int
	// Lane limits bound candidates before fusion. Zero uses Limit.
	LexicalLimit                 int
	VectorLimit                  int
	MinVectorScore               *float64
	ContentFirst                 bool
	Scope                        querystore.SearchOptions
	ProcessingProfileFingerprint string
	BindingID                    string
	Authorization                document.EmbeddingAuthorization
}
