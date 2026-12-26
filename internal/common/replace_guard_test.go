package common

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/drakkan/sftpgo/v2/internal/dataprovider"
	"github.com/drakkan/sftpgo/v2/internal/vfs"
)

func TestRefuseReplace(t *testing.T) {
	home := t.TempDir()
	at := func(name string) string { return filepath.Join(home, name) }
	for _, name := range []string{"a", "b", "d/x", "e/y", "t/a", "t/d/z"} {
		writeTestFile(t, at(name), name)
	}
	conn := trashTestConnection(t, "ana", home)
	conn.RefuseReplace()
	for _, c := range [][2]string{{"/a", "/b"}, {"/a", "/e"}, {"/d", "/e"}, {"/a", "/t/"}, {"/d", "/t/"}} {
		require.ErrorIs(t, conn.Copy(c[0], c[1]), os.ErrExist, c)
	}
	for _, c := range [][2]string{{"/a", "/b"}, {"/d", "/e"}} {
		require.ErrorIs(t, conn.Rename(c[0], c[1]), os.ErrExist, c)
	}
	assert.Equal(t, "b", readTestFile(t, at("b")))
	assert.Equal(t, "t/a", readTestFile(t, at("t/a")))
	assert.NoFileExists(t, at("e/a"))
	assert.NoDirExists(t, at("e/d"))

	require.NoError(t, conn.Copy("/a", "/novo"))
	require.NoError(t, conn.Copy("/b", "/t/"))
	require.NoError(t, conn.Copy("/d", "/f"))
	require.NoError(t, conn.Rename("/novo", "/novo2"))
	require.NoError(t, conn.Rename("/f", "/g"))
	assert.Equal(t, "b", readTestFile(t, at("t/b")))
	assert.Equal(t, "d/x", readTestFile(t, at("g/x")))

	// the other protocols replace, as always
	other := trashTestConnection(t, "ana", home)
	require.NoError(t, other.Copy("/a", "/b"))
	require.NoError(t, other.Rename("/b", "/novo2"))
	assert.Equal(t, "a", readTestFile(t, at("novo2")))
}

func TestKeepReplaced(t *testing.T) {
	volume := enableTestTrash(t)
	home := filepath.Join(volume, "data")
	file := filepath.Join(home, "a.ini")
	writeTestFile(t, file, "antigo")
	info, err := os.Lstat(file)
	require.NoError(t, err)
	dir, err := os.Lstat(home)
	require.NoError(t, err)

	conn := trashTestConnection(t, "ana", home)
	assert.False(t, conn.KeepsReplaced(info, "/a.ini"), "only who asks for it")
	conn.KeepReplaced()
	assert.True(t, conn.KeepsReplaced(info, "/a.ini"))
	assert.False(t, conn.KeepsReplaced(dir, "/"))
	assert.False(t, conn.KeepsReplaced(nil, "/a.ini"))
	noUpload := trashTestConnection(t, "ana", home, dataprovider.PermListItems, dataprovider.PermOverwrite, dataprovider.PermDelete)
	noUpload.KeepReplaced()
	assert.False(t, noUpload.KeepsReplaced(info, "/a.ini"))

	putBack, err := conn.MoveReplacedToTrash("/a.ini")
	require.NoError(t, err)
	assert.NoFileExists(t, file)
	putBack()
	assert.Equal(t, "antigo", readTestFile(t, file))

	putBack, err = conn.MoveReplacedToTrash("/a.ini")
	require.NoError(t, err)
	writeTestFile(t, file, "novo")
	putBack() // the name is taken: the old file stays in the trash
	assert.Equal(t, "novo", readTestFile(t, file))
	items, err := conn.ListTrash()
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.True(t, items[0].Replaced)
	restored, err := conn.RestoreFromTrash(items[0].ID, true)
	require.NoError(t, err)
	assert.Equal(t, "/a (1).ini", restored)
}

// Another session creates the target while the operation runs. Only one of the
// two can have it: checking before is not enough.
func TestRefuseReplaceRace(t *testing.T) {
	if runtime.GOMAXPROCS(0) < 2 {
		t.Skip("the two sides need to run at the same time")
	}
	home, mapped := t.TempDir(), t.TempDir()
	conn := trashTestConnection(t, "ana", home)
	conn.User.VirtualFolders = []vfs.VirtualFolder{{
		BaseVirtualFolder: vfs.BaseVirtualFolder{Name: "f", MappedPath: mapped},
		VirtualPath:       "/f",
	}}
	conn.RefuseReplace()
	for name, c := range map[string]struct {
		run    func(source, target string) error
		target string
		path   string
	}{
		"rename":              {conn.Rename, "/dst", filepath.Join(home, "dst")},
		"copy":                {conn.Copy, "/dst", filepath.Join(home, "dst")},
		"rename across roots": {conn.Rename, "/f/dst", filepath.Join(mapped, "dst")},
		"copy across roots":   {conn.Copy, "/f/dst", filepath.Join(mapped, "dst")},
	} {
		t.Run(name, func(t *testing.T) {
			won, refused := 0, 0
			// at least one second, and up to ten until both sides have won
			start := time.Now()
			for time.Since(start) < time.Second || ((won == 0 || refused == 0) && time.Since(start) < 10*time.Second) {
				writeTestFile(t, filepath.Join(home, "src"), "A")
				created := make(chan bool)
				wait := won + refused
				go func() {
					if wait%8 == 7 { // a network volume takes longer
						time.Sleep(time.Duration(wait%60) * 50 * time.Microsecond)
					} else {
						for range wait % 40 {
							runtime.Gosched()
						}
					}
					f, err := os.OpenFile(c.path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
					if err == nil {
						_, _ = f.WriteString("B")
						f.Close()
					}
					created <- err == nil
				}()
				err := c.run("/src", c.target)
				if <-created {
					refused++
					require.ErrorIs(t, err, os.ErrExist)
					require.Equal(t, "B", readTestFile(t, c.path))
					require.Equal(t, "A", readTestFile(t, filepath.Join(home, "src")))
				} else {
					won++
					require.NoError(t, err)
					require.Equal(t, "A", readTestFile(t, c.path))
				}
				require.NoError(t, os.Remove(c.path))
			}
			if won == 0 || refused == 0 {
				t.Skipf("no collision to check: %d won, %d refused", won, refused)
			}
		})
	}
}
