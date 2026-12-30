// Package auditstore records permanent audit history when the catalog changes.
package auditstore

import (
	"go.kenn.io/docbank/internal/corestore"
)

// Audit is the part of the store that this package owns, on top of the areas it uses.
type Audit struct {
	*corestore.Core
}
