package corestore

import (
	"errors"
)

var ErrMailboxConflict = errors.New("mailbox source, settings or target conflicts")
