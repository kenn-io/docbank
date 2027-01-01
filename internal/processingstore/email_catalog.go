package processingstore

import (
	"errors"
)

var ErrEmailCorrupt = errors.New("email metadata integrity check failed")
