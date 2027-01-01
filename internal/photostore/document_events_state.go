package photostore

// DocumentEventState is the durable recipe and publication fence for the
// rebuildable event projection.
type DocumentEventState struct {
	ContractVersion    string
	DeriverFingerprint string
	InputEpoch         int64
	PublicationEpoch   int64
	UpdatedAt          string
}
