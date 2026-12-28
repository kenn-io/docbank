//go:build !windows

package corestore

func IsTemporaryWriteSharingError(string, error) bool {
	return false
}
