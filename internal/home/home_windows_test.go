//go:build windows

package home

import (
	"os"
	"path/filepath"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/winsecurity"
	"go.kenn.io/kit/safefileio"
	"golang.org/x/sys/windows"
)

func TestEnsureCreatesPrivateWindowsLayout(t *testing.T) {
	layout := Layout{Root: t.TempDir()}
	configPath := filepath.Join(layout.Root, "config.toml")
	require.NoError(t, os.WriteFile(configPath, []byte("[server]\napi_key = \"private\"\n"), 0o600))
	require.NoError(t, layout.Ensure())
	for _, dir := range []string{
		layout.Root, layout.BlobsDir(), layout.BlobTmpDir(), layout.EmailPDFSpoolDir(), layout.LogsDir(),
	} {
		require.NoError(t, safefileio.ValidatePrivateDir(dir))
	}
	database, err := safefileio.OpenCurrentUserFile(layout.DBPath())
	require.NoError(t, err)
	require.NoError(t, database.Close())
	configFile, err := winsecurity.OpenRestrictedCurrentUserFile(configPath)
	require.NoError(t, err)
	require.NoError(t, configFile.Close())
}

func TestEnsureDirectoriesLeavesCorrectFoldersAlone(t *testing.T) {
	for _, name := range []string{"root", "blobs", "tmp", "spool", "logs"} {
		t.Run(name, func(t *testing.T) {
			layout := Layout{Root: t.TempDir()}
			require.NoError(t, layout.EnsureDirectories())
			dirs := map[string]string{"root": layout.Root, "blobs": layout.BlobsDir(), "tmp": layout.BlobTmpDir(), "spool": layout.EmailPDFSpoolDir(), "logs": layout.LogsDir()}
			setChangeTime(t, dirs[name])
			before := changeTime(t, dirs[name])
			require.NoError(t, layout.EnsureDirectories())
			require.Equal(t, before, changeTime(t, dirs[name]))
		})
	}
}

func setChangeTime(t *testing.T, path string) {
	t.Helper()
	name, err := windows.UTF16PtrFromString(path)
	require.NoError(t, err)
	handle, err := windows.CreateFile(name, windows.FILE_WRITE_ATTRIBUTES, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, windows.CloseHandle(handle)) })
	info := struct {
		creationTime, lastAccessTime, lastWriteTime, changeTime int64
		attributes, padding                                     uint32
	}{changeTime: 132223104000000000}
	// #nosec G103 -- info matches FILE_BASIC_INFO and remains live during the call.
	require.NoError(t, windows.SetFileInformationByHandle(handle, windows.FileBasicInfo, (*byte)(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))))
}

func TestEnsureDirectoriesRepairsWrongFolder(t *testing.T) {
	for _, name := range []string{"root", "blobs", "tmp", "spool", "logs"} {
		t.Run(name, func(t *testing.T) {
			layout := Layout{Root: t.TempDir()}
			require.NoError(t, layout.EnsureDirectories())
			dirs := map[string]string{"root": layout.Root, "blobs": layout.BlobsDir(), "tmp": layout.BlobTmpDir(), "spool": layout.EmailPDFSpoolDir(), "logs": layout.LogsDir()}
			everyone, err := windows.CreateWellKnownSid(windows.WinWorldSid)
			require.NoError(t, err)
			dacl, err := windows.ACLFromEntries([]windows.EXPLICIT_ACCESS{{
				AccessPermissions: windows.GENERIC_ALL,
				AccessMode:        windows.GRANT_ACCESS,
				Inheritance:       windows.SUB_CONTAINERS_AND_OBJECTS_INHERIT,
				Trustee:           windows.TRUSTEE{TrusteeForm: windows.TRUSTEE_IS_SID, TrusteeType: windows.TRUSTEE_IS_WELL_KNOWN_GROUP, TrusteeValue: windows.TrusteeValueFromSID(everyone)},
			}}, nil)
			require.NoError(t, err)
			require.NoError(t, windows.SetNamedSecurityInfo(dirs[name], windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil))
			require.NoError(t, layout.EnsureDirectories())
			require.NoError(t, safefileio.ValidatePrivateDir(dirs[name]))
		})
	}
}

func changeTime(t *testing.T, path string) int64 {
	t.Helper()
	name, err := windows.UTF16PtrFromString(path)
	require.NoError(t, err)
	handle, err := windows.CreateFile(name, windows.FILE_READ_ATTRIBUTES, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, windows.CloseHandle(handle)) })
	var info struct {
		creationTime, lastAccessTime, lastWriteTime, changeTime int64
		attributes, padding                                     uint32
	}
	// #nosec G103 -- info matches FILE_BASIC_INFO and remains live during the call.
	err = windows.GetFileInformationByHandleEx(handle, windows.FileBasicInfo, (*byte)(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)))
	require.NoError(t, err)
	return info.changeTime
}

func TestOpenAndLockExclusiveCreatesWindowsDirectoriesPrivateAtomically(t *testing.T) {
	target := filepath.Join(t.TempDir(), "first", "second", "vault")
	seen := 0
	root, lock, err := (Layout{Root: target}).createAndLockExclusiveWith(
		nil,
		func(_ int, created *os.Root) error {
			seen++
			return safefileio.ValidatePrivateDir(created.Name())
		},
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, root.Close()) })
	t.Cleanup(func() { require.NoError(t, lock.Release()) })
	require.Equal(t, 3, seen)
}
