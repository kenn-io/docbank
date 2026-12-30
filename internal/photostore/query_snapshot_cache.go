package photostore

import (
	"errors"
)

var ErrPhotoSnapshotMemberNotInLibrary = errors.New("photo snapshot member is no longer in Library")
