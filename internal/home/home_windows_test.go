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
			dirs := layoutDirs(layout)
			setChangeTime(t, dirs[name])
			before := changeTime(t, dirs[name])
			require.NoError(t, safefileio.EnsurePrivateDir(dirs[name]))
			if changeTime(t, dirs[name]) == before {
				t.Skip("filesystem does not update directory change time on DACL writes")
			}
			setChangeTime(t, dirs[name])
			before = changeTime(t, dirs[name])
			require.NoError(t, layout.EnsureDirectories())
			require.Equal(t, before, changeTime(t, dirs[name]))
		})
	}
}

type fileBasicInfo struct {
	creationTime, lastAccessTime, lastWriteTime, changeTime int64
	attributes, padding                                     uint32
}

func layoutDirs(layout Layout) map[string]string {
	return map[string]string{"root": layout.Root, "blobs": layout.BlobsDir(), "tmp": layout.BlobTmpDir(), "spool": layout.EmailPDFSpoolDir(), "logs": layout.LogsDir()}
}

func setChangeTime(t *testing.T, path string) {
	t.Helper()
	name, err := windows.UTF16PtrFromString(path)
	require.NoError(t, err)
	handle, err := windows.CreateFile(name, windows.FILE_WRITE_ATTRIBUTES, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, windows.CloseHandle(handle)) })
	info := fileBasicInfo{changeTime: 132223104000000000}
	// #nosec G103 -- info matches FILE_BASIC_INFO and remains live during the call.
	require.NoError(t, windows.SetFileInformationByHandle(handle, windows.FileBasicInfo, (*byte)(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))))
}

func TestEnsureDirectoriesRepairsWrongFolder(t *testing.T) {
	for _, name := range []string{"root", "blobs", "tmp", "spool", "logs"} {
		t.Run(name, func(t *testing.T) {
			layout := Layout{Root: t.TempDir()}
			require.NoError(t, layout.EnsureDirectories())
			dirs := layoutDirs(layout)
			setEveryoneDACL(t, dirs[name])
			require.NoError(t, layout.EnsureDirectories())
			require.NoError(t, safefileio.ValidatePrivateDir(dirs[name]))
		})
	}
}

func TestEnsureDirectoriesLeavesMovedChildDACL(t *testing.T) {
	layout := Layout{Root: t.TempDir()}
	require.NoError(t, layout.EnsureDirectories())
	source := t.TempDir()
	setEveryoneDACL(t, source)
	file := filepath.Join(source, "child")
	require.NoError(t, os.WriteFile(file, []byte("data"), 0o600))
	moved := filepath.Join(layout.BlobsDir(), "child")
	require.NoError(t, os.Rename(file, moved))
	before, err := windows.GetNamedSecurityInfo(moved, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	require.NoError(t, err)
	require.Contains(t, before.String(), "WD")
	require.NoError(t, layout.EnsureDirectories())
	after, err := windows.GetNamedSecurityInfo(moved, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	require.NoError(t, err)
	require.Equal(t, before.String(), after.String())
}

func setEveryoneDACL(t *testing.T, path string) {
	t.Helper()
	everyone, err := windows.CreateWellKnownSid(windows.WinWorldSid)
	require.NoError(t, err)
	dacl, err := windows.ACLFromEntries([]windows.EXPLICIT_ACCESS{{
		AccessPermissions: windows.GENERIC_ALL,
		AccessMode:        windows.GRANT_ACCESS,
		Inheritance:       windows.SUB_CONTAINERS_AND_OBJECTS_INHERIT,
		Trustee:           windows.TRUSTEE{TrusteeForm: windows.TRUSTEE_IS_SID, TrusteeType: windows.TRUSTEE_IS_WELL_KNOWN_GROUP, TrusteeValue: windows.TrusteeValueFromSID(everyone)},
	}}, nil)
	require.NoError(t, err)
	require.NoError(t, windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil))
}

func changeTime(t *testing.T, path string) int64 {
	t.Helper()
	name, err := windows.UTF16PtrFromString(path)
	require.NoError(t, err)
	handle, err := windows.CreateFile(name, windows.FILE_READ_ATTRIBUTES, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, windows.CloseHandle(handle)) })
	var info fileBasicInfo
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
