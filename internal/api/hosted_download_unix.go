//go:build !windows

package api

import (
	"io/fs"
	"os"
	"syscall"
)

func hostedStagingOwnedByCurrentUser(info fs.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	uid := os.Getuid()
	return ok && uid >= 0 && int64(stat.Uid) == int64(uid)
}
