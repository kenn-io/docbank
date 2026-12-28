package processingstore

import (
	"errors"
)

var ErrEmailDocumentConflict = errors.New("email attachment document authority is retained or conflicts")
