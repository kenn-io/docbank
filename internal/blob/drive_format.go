package blob

import (
	"errors"
	"fmt"
	"os"
)

// ErrDriveFormat marks a write that failed because the drive's format lacks
// hard links and exclusive renames, as exFAT does on macOS. Kit needs one of
// them to publish vault and backup files safely.
var ErrDriveFormat = errors.New("this drive's format cannot hold a vault or a backup repository; " +
	"use a drive formatted as APFS, HFS+, ext4, NTFS or similar")

// ExplainDriveFormat adds ErrDriveFormat to a link or rename failure that the
// filesystem reported as unsupported. It returns every other error unchanged.
func ExplainDriveFormat(err error) error {
	if errors.Is(err, ErrDriveFormat) {
		return err
	}
	linkErr, ok := errors.AsType[*os.LinkError](err)
	if !ok || !errors.Is(linkErr.Err, errors.ErrUnsupported) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrDriveFormat, err)
}
