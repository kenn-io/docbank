//go:build windows

package api

import "io/fs"

func hostedStagingOwnedByCurrentUser(_ fs.FileInfo) bool {
	return true
}
