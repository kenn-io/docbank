package vaultrecord

const ProvenanceVersionBindingBasis = "ingest:exact-version"

// ProvenanceVersionBinding pins an observed provenance fact to the exact
// immutable content version that was current when the observation occurred.
type ProvenanceVersionBinding struct {
	ProvenanceIdentity string
	ContentVersionID   string
	ObservedAt         string
	BasisRef           string
}
