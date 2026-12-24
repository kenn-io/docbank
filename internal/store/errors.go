package store

import "errors"

var (
	// ErrUnsupportedDevelopmentSchema identifies a schema no release can upgrade.
	ErrUnsupportedDevelopmentSchema = errors.New("was never released")
	// ErrNeedsOwner means the vault needs initialization or recovery by an owner.
	ErrNeedsOwner = errors.New("vault needs an owner")
	// ErrInvalidDocumentQuery marks unsupported catalog filters or bounds.
	ErrInvalidDocumentQuery = errors.New("invalid document query")
	// ErrInvalidDocumentCursor marks malformed, unauthenticated, wrong-version,
	// or query-mismatched document catalog continuation state.
	ErrInvalidDocumentCursor = errors.New("invalid document cursor")
	// ErrDocumentCursorExpired marks an otherwise valid cursor outside its
	// short daemon-lifetime continuation window.
	ErrDocumentCursorExpired = errors.New("document cursor expired")
	// ErrNotFound is returned when a node, path, or blob does not exist.
	ErrNotFound = errors.New("not found")
	// ErrWatchSourceTrashed is returned when a watched source maps to a trashed node.
	ErrWatchSourceTrashed = errors.New("watched document is in trash")
	// ErrPushSourceTrashed is returned when a push source maps to a trashed node.
	ErrPushSourceTrashed = errors.New("push source document is in trash")
	// ErrExists is returned when a live sibling with the same name exists.
	ErrExists = errors.New("name already exists")
	// ErrNotDir is returned when a directory operation targets a file.
	ErrNotDir = errors.New("not a directory")
	// ErrNotFile is returned when a file operation targets a directory.
	ErrNotFile = errors.New("not a file")
	// ErrCycle is returned when a move would place a node under its own descendant.
	ErrCycle = errors.New("move would create a cycle")
	// ErrInvalidName is returned for empty, ".", "..", or names containing '/' or NUL.
	ErrInvalidName = errors.New("invalid name")
	// ErrInvalidTag is returned for an empty, non-UTF-8, or control-containing tag name.
	ErrInvalidTag = errors.New("invalid tag name")
	// ErrNotTrashed is returned when restoring a node that is not a trash root.
	ErrNotTrashed = errors.New("node is not trashed")
	// ErrIsRoot is returned when an operation targets the root node.
	ErrIsRoot = errors.New("operation not allowed on root")
	// ErrStaleRevision means a mutation's expected revision no longer
	// matches the node (lost-update guard for If-Match).
	ErrStaleRevision = errors.New("revision mismatch")
	// ErrVersionNodeMismatch means a requested source version belongs to a
	// different stable file node.
	ErrVersionNodeMismatch = errors.New("content version belongs to another node")
	// ErrVersionAlreadyCurrent means a revert selected the node's current head,
	// which is not a historical transition.
	ErrVersionAlreadyCurrent = errors.New("content version is already current")
	// ErrProvenanceMismatch means an immutable retry named source evidence
	// that is not an active fact on the existing document.
	ErrProvenanceMismatch = errors.New("provenance does not match existing content")
	// ErrInvalidProvenanceTime means an optional original modification time is
	// missing, malformed, or not canonical UTC RFC3339Nano.
	ErrInvalidProvenanceTime = errors.New("invalid provenance original_mtime")
	// ErrInvalidVersionPrune means a history-pruning selector is absent,
	// contradictory, or otherwise unsafe to execute.
	ErrInvalidVersionPrune = errors.New("invalid version-prune selector")
	// ErrInvalidBatchMove means a batch is empty, oversized, repeats a source,
	// or does not identify each source in exactly one supported way.
	ErrInvalidBatchMove = errors.New("invalid batch move")
	// ErrAuditMutationUnsupported means an audited vault cannot perform a
	// logical mutation until that mutation records its audit transition.
	ErrAuditMutationUnsupported = errors.New("mutation is not supported for an audited vault")
	// ErrAuditAlreadyEnabled means a plan reviewed against dormant authority
	// cannot run because another operation enabled audit first.
	ErrAuditAlreadyEnabled = errors.New("audit is already enabled for this vault")
	// ErrAuditScopeOverlap means an additional scope would share at least one
	// sticky member with an existing scope. Disjoint scopes are supported first;
	// overlapping and nested scopes remain fail-closed.
	ErrAuditScopeOverlap = errors.New("audit scope overlaps existing permanent protection")
	// ErrAuditScopeLimit means permanent enrollment has reached the maximum
	// number of scope terminals one evidence bundle can represent.
	ErrAuditScopeLimit = errors.New("audit scope limit reached")
	// ErrAuditPreviewStale means enrollment no longer matches the exact
	// metadata state reviewed by the caller.
	ErrAuditPreviewStale = errors.New("audit enrollment preview is stale")
	// ErrAuditNotEnrolled means a node exists but has no sticky audit membership.
	ErrAuditNotEnrolled = errors.New("node is not enrolled in an audit scope")
	// ErrInvalidAuditCursor means an audit-history cursor is malformed or belongs
	// to a different stable node or scope.
	ErrInvalidAuditCursor = errors.New("invalid audit history cursor")
	// ErrBlobStorePrimary means an operation would detach, drain, or remove the
	// fixed built-in primary.
	ErrBlobStorePrimary = errors.New("operation not allowed on primary blob store")
	// ErrBlobStoreNotEmpty means a store still carries physical authority.
	ErrBlobStoreNotEmpty = errors.New("blob store still contains authoritative locations")
	// ErrBlobStoreState means the requested lifecycle transition is invalid.
	ErrBlobStoreState = errors.New("invalid blob-store lifecycle transition")
	// ErrStorageOperationTerminal means a completed, failed, or cancelled
	// operation can no longer accept cancellation or progress.
	ErrStorageOperationTerminal = errors.New("storage operation is already terminal")
	// ErrInvalidPhotoAsset marks an invalid photo role, kind, pointer, or
	// bounded graph.
	ErrInvalidPhotoAsset = errors.New("invalid photo asset")
	// ErrPhotoNodeNotEligible means automatic enrollment cannot classify a node
	// as an image or concrete video.
	ErrPhotoNodeNotEligible = errors.New("photo node is not eligible")
	// ErrPhotoNodeOwned means a node already belongs to another photo asset.
	ErrPhotoNodeOwned = errors.New("node already belongs to a photo asset")
)

// UnconditionalRev is the only ifRev value that skips the revision
// precondition on Move, Trash, and Restore. Every other value — including
// other negatives, which can never match a real revision — must satisfy
// the check, so an accidentally propagated bad revision fails stale
// instead of silently mutating.
const UnconditionalRev int64 = -1

// ErrInvalidPhotoQuery identifies invalid browse requests.
var ErrInvalidPhotoQuery = errors.New("invalid photo query")

// ErrInvalidPhotoCursor identifies invalid authenticated positions.
var ErrInvalidPhotoCursor = errors.New("invalid photo cursor")
