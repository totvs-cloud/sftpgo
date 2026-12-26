package common

import (
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/rs/xid"
	"github.com/sftpgo/sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/drakkan/sftpgo/v2/internal/dataprovider"
	"github.com/drakkan/sftpgo/v2/internal/vfs"
)

// enableTestTrash turns the trash on for a temporary volume.
func enableTestTrash(t *testing.T) string {
	t.Helper()
	volume := t.TempDir()
	t.Setenv(envTrashVolume, volume)
	require.NoError(t, initTrash())
	t.Cleanup(func() { closeTrash() })
	return volume
}

func trashTestConnection(t *testing.T, username, home string, perms ...string) *BaseConnection {
	t.Helper()
	require.NoError(t, os.MkdirAll(home, 0o755))
	if len(perms) == 0 {
		perms = []string{dataprovider.PermAny}
	}
	return NewBaseConnection(xid.New().String(), ProtocolHTTP, "", "", dataprovider.User{
		BaseUser: sdk.BaseUser{
			Username:    username,
			HomeDir:     home,
			Permissions: map[string][]string{"/": perms},
		},
	})
}

func TestTrashDisabledByDefault(t *testing.T) {
	t.Setenv(envTrashVolume, "")
	require.NoError(t, initTrash())
	conn := trashTestConnection(t, "ana", t.TempDir())
	assert.False(t, conn.TrashEnabled())
	_, err := conn.MoveToTrash("/x")
	require.Error(t, err)
}

func TestInitTrashValidatesSettings(t *testing.T) {
	t.Cleanup(func() { closeTrash() })
	t.Setenv(envTrashVolume, filepath.Join(t.TempDir(), "missing"))
	require.Error(t, initTrash())
	t.Setenv(envTrashVolume, t.TempDir())
	for _, days := range []string{"0", "-1", "x", "366"} {
		t.Setenv(envTrashDays, days)
		require.Error(t, initTrash(), days)
	}
	t.Setenv(envTrashDays, "30")
	require.NoError(t, initTrash())
	assert.Equal(t, 30, TrashDays())
}

func TestConnectionTrashRoundTrip(t *testing.T) {
	volume := enableTestTrash(t)
	home := filepath.Join(volume, "protheus_data")
	conn := trashTestConnection(t, "ana", home)
	require.True(t, conn.TrashEnabled())
	writeTestFile(t, filepath.Join(home, "p", "a.ini"), "x")

	item, err := conn.MoveToTrash("/p")
	require.NoError(t, err)
	assert.True(t, item.IsDir)
	assert.NoDirExists(t, filepath.Join(home, "p"))

	restored, err := conn.RestoreFromTrash(item.ID, false)
	require.NoError(t, err)
	assert.Equal(t, "/p", restored)
	assert.Equal(t, "x", readTestFile(t, filepath.Join(home, "p", "a.ini")))

	// the folder it was in is gone: it comes back as well
	item, err = conn.MoveToTrash("/p/a.ini")
	require.NoError(t, err)
	require.NoError(t, os.RemoveAll(filepath.Join(home, "p")))
	_, err = conn.RestoreFromTrash(item.ID, false)
	require.NoError(t, err)
	assert.Equal(t, "x", readTestFile(t, filepath.Join(home, "p", "a.ini")))
}

func TestConnectionTrashRestoreConflict(t *testing.T) {
	volume := enableTestTrash(t)
	home := filepath.Join(volume, "data")
	conn := trashTestConnection(t, "ana", home)
	writeTestFile(t, filepath.Join(home, "x.tar.gz"), "antigo")
	item, err := conn.MoveToTrash("/x.tar.gz")
	require.NoError(t, err)
	writeTestFile(t, filepath.Join(home, "x.tar.gz"), "novo")
	writeTestFile(t, filepath.Join(home, "x (1).tar.gz"), "outro")

	_, err = conn.RestoreFromTrash(item.ID, false)
	require.ErrorIs(t, err, fs.ErrExist)
	restored, err := conn.RestoreFromTrash(item.ID, true)
	require.NoError(t, err)
	assert.Equal(t, "/x (2).tar.gz", restored)
	assert.Equal(t, "novo", readTestFile(t, filepath.Join(home, "x.tar.gz")))
	assert.Equal(t, "outro", readTestFile(t, filepath.Join(home, "x (1).tar.gz")))
	assert.Equal(t, "antigo", readTestFile(t, filepath.Join(home, "x (2).tar.gz")))
}

func TestConnectionTrashPermissions(t *testing.T) {
	volume := enableTestTrash(t)
	home := filepath.Join(volume, "data")
	writeTestFile(t, filepath.Join(home, "a"), "x")
	readOnly := trashTestConnection(t, "ana", home, dataprovider.PermListItems, dataprovider.PermDownload)
	_, err := readOnly.MoveToTrash("/a")
	require.ErrorIs(t, err, fs.ErrPermission)
	assert.FileExists(t, filepath.Join(home, "a"))

	assert.False(t, canDeleteSomewhere(&readOnly.User))

	full := trashTestConnection(t, "ana", home)
	assert.True(t, canDeleteSomewhere(&full.User))
	_, err = full.MoveToTrash("/")
	require.ErrorIs(t, err, fs.ErrPermission)
	item, err := full.MoveToTrash("/a")
	require.NoError(t, err)
	// the permission may have been taken away after the deletion
	_, err = readOnly.RestoreFromTrash(item.ID, false)
	require.ErrorIs(t, err, fs.ErrPermission)
	require.ErrorIs(t, readOnly.DeleteFromTrash(item.ID), fs.ErrPermission)
	require.ErrorIs(t, readOnly.EmptyTrash(), fs.ErrPermission)
	// who can delete but not upload can undo their own deletion
	deleteOnly := trashTestConnection(t, "ana", home, dataprovider.PermListItems, dataprovider.PermDelete)
	_, err = deleteOnly.RestoreFromTrash(item.ID, false)
	require.NoError(t, err)
	item, err = deleteOnly.MoveToTrash("/a")
	require.NoError(t, err)
	// another user does not see it
	other := trashTestConnection(t, "bia", home)
	items, err := other.ListTrash()
	require.NoError(t, err)
	assert.Empty(t, items)
	_, err = other.RestoreFromTrash(item.ID, false)
	require.ErrorIs(t, err, fs.ErrNotExist)
}

// A link inside the home may point to somewhere else in the same volume. The
// user cannot reach it through the server, so the trash must not either.
func TestConnectionTrashDoesNotFollowLinksOutOfHome(t *testing.T) {
	volume := enableTestTrash(t)
	home := filepath.Join(volume, "ana")
	secret := filepath.Join(volume, "bia", "segredo")
	writeTestFile(t, secret, "x")
	conn := trashTestConnection(t, "ana", home)
	require.NoError(t, os.Symlink("../bia", filepath.Join(home, "atalho")))
	_, err := conn.MoveToTrash("/atalho/segredo")
	require.Error(t, err)
	assert.FileExists(t, secret)

	// the parent becomes a link after the deletion
	writeTestFile(t, filepath.Join(home, "p", "novo"), "x")
	item, err := conn.MoveToTrash("/p/novo")
	require.NoError(t, err)
	require.NoError(t, os.Remove(filepath.Join(home, "p")))
	require.NoError(t, os.Symlink("../bia", filepath.Join(home, "p")))
	_, err = conn.RestoreFromTrash(item.ID, false)
	require.Error(t, err)
	assert.NoFileExists(t, filepath.Join(volume, "bia", "novo"))
}

func TestTrashEnabledOnlyWhenAllRootsAreInTheVolume(t *testing.T) {
	volume := enableTestTrash(t)
	outside := trashTestConnection(t, "ana", t.TempDir())
	assert.False(t, outside.TrashEnabled())

	conn := trashTestConnection(t, "ana", filepath.Join(volume, "a"))
	conn.User.VirtualFolders = []vfs.VirtualFolder{{
		BaseVirtualFolder: vfs.BaseVirtualFolder{Name: "f", MappedPath: filepath.Join(volume, "b")},
		VirtualPath:       "/f",
	}}
	assert.True(t, conn.TrashEnabled())
	conn.User.VirtualFolders[0].MappedPath = t.TempDir()
	assert.False(t, conn.TrashEnabled())
}

func TestPurgeTrash(t *testing.T) {
	volume := enableTestTrash(t)
	conn := trashTestConnection(t, "ana", filepath.Join(volume, "data"))
	for i, age := range []time.Duration{10 * 24 * time.Hour, 2 * time.Hour, time.Hour} {
		name := strconv.Itoa(i)
		writeTestFile(t, filepath.Join(volume, "data", name), name)
		_, err := putPath(currentTrash().store, "ana", filepath.Join(volume, "data", name), "/"+name, time.Now().Add(-age))
		require.NoError(t, err)
	}
	purgeTrash(func() bool { return false })
	items, err := conn.ListTrash()
	require.NoError(t, err)
	assert.Len(t, items, 2)
	purgeTrash(func() bool { return true })
	items, err = conn.ListTrash()
	require.NoError(t, err)
	assert.Empty(t, items)
}

func TestTrashLowSpace(t *testing.T) {
	assert.True(t, isLowSpace(statVFS10GiB(1<<30-4096), 10))
	assert.False(t, isLowSpace(statVFS10GiB(1<<30), 10))
	assert.False(t, isLowSpace(statVFS10GiB(0), 0))
}

func TestTrashUnwritableVolume(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root ignores the mode")
	}
	t.Cleanup(closeTrash)
	volume := t.TempDir()
	require.NoError(t, os.Chmod(volume, 0o555))
	t.Setenv(envTrashVolume, volume)
	require.Error(t, initTrash())
	assert.Nil(t, currentTrash())
	assert.False(t, trashTestConnection(t, "ana", volume).TrashEnabled())
}

// Turned off, nothing new goes to the trash and what is there still expires.
func TestTrashTurnedOff(t *testing.T) {
	volume := enableTestTrash(t)
	file := filepath.Join(volume, "data", "a")
	writeTestFile(t, file, "x")
	_, err := putPath(currentTrash().store, "ana", file, "/a", time.Now().AddDate(0, 0, -10))
	require.NoError(t, err)

	t.Setenv(envTrashMode, "off")
	require.NoError(t, initTrash())
	conn := trashTestConnection(t, "ana", filepath.Join(volume, "data"))
	assert.False(t, conn.TrashEnabled())
	purgeTrash(func() bool { return false })
	entries, err := os.ReadDir(filepath.Join(volume, TrashDirName, "ana"))
	if err == nil {
		assert.Empty(t, entries)
	}

	// never turned on: nothing is created
	clean := t.TempDir()
	t.Setenv(envTrashVolume, clean)
	require.NoError(t, initTrash())
	assert.Nil(t, currentTrash())
	assert.NoDirExists(t, filepath.Join(clean, TrashDirName))
}
