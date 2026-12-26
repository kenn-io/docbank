//go:build !windows

package home

import (
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"
)

func lockFile(file *os.File, exclusive bool) error {
	how := syscall.LOCK_SH | syscall.LOCK_NB
	if exclusive {
		how = syscall.LOCK_EX | syscall.LOCK_NB
	}
	for {
		err := syscall.Flock(int(file.Fd()), how)
		switch {
		case errors.Is(err, syscall.EINTR):
			continue
		case errors.Is(err, syscall.EWOULDBLOCK):
			return errLockWouldBlock
		default:
			if err != nil {
				return fmt.Errorf("locking file: %w", err)
			}
			return nil
		}
	}
}

func unlockFile(file *os.File) error {
	for {
		err := syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
		if !errors.Is(err, syscall.EINTR) {
			if err != nil {
				return fmt.Errorf("unlocking file: %w", err)
			}
			return nil
		}
	}
}

// FileIdentity returns the filesystem identity of an open file or directory.
func FileIdentity(file *os.File) (string, error) {
	info, err := file.Stat()
	if err != nil {
		return "", err
	}
	return directoryIdentity(info, file.Name())
}

func directoryIdentity(info os.FileInfo, path string) (string, error) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", fmt.Errorf("reading target-tree identity for %s", path)
	}
	return fmt.Sprintf("dev-%x-ino-%x", stat.Dev, stat.Ino), nil
}

func targetLockRegistryBase() (string, error) {
	base, err := userHome(strconv.Itoa(os.Geteuid()))
	if err != nil {
		return "", err
	}
	return filepath.Join(base, ".local", "state", "docbank", "target-locks"), nil
}

// userHome returns the home directory of the account with this user ID. $HOME
// does not override it, so every process of one user shares the same locks.
// Containers often run as a user ID that has no account. Only then does $HOME
// decide: after any other lookup error, two processes could use different locks.
func userHome(uid string) (string, error) {
	account, err := user.LookupId(uid)
	if _, unknown := errors.AsType[user.UnknownUserIdError](err); unknown {
		home := os.Getenv("HOME")
		if !filepath.IsAbs(home) {
			return "", fmt.Errorf("user ID %s has no account on this system; set HOME or DOCBANK_LOCK_DIR to an absolute path", uid)
		}
		return home, nil
	}
	if err != nil {
		return "", fmt.Errorf("resolving effective user: %w", err)
	}
	if !filepath.IsAbs(account.HomeDir) {
		return "", fmt.Errorf("effective user home is not absolute: %q", account.HomeDir)
	}
	return account.HomeDir, nil
}
