package peoplestore

import (
	"errors"
)

// ErrDocumentEventBuildConflict means an operation ID was replayed with a
// different request identity.
var ErrDocumentEventBuildConflict = errors.New("document event rebuild operation conflicts with its original request")

// DocumentEventRebuildRequestSHA256 identifies the empty semantic payload
// shared by daemon and embedded full-rebuild requests.
const DocumentEventRebuildRequestSHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

// DocumentEventBuild is one durable, idempotent full-rebuild receipt.
type DocumentEventBuild struct {
	OperationID        string
	RequestSHA256      string
	DeriverFingerprint string
	State              string
	TargetEpoch        int64
	Scanned            int64
	Published          int64
	Failed             int64
	Unavailable        int64
	StartedAt          string
	UpdatedAt          string
	FinishedAt         *string
}

var ErrDocumentEventBuildInvalid = errors.New("stored document event rebuild is invalid")
