package common

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestTrash(t *testing.T) (*Trash, string) {
	t.Helper()
	root := t.TempDir()
	trash, err := OpenTrash(root)
	require.NoError(t, err)
	t.Cleanup(func() { _ = trash.Close() })
	return trash, root
}

func writeTestFile(t *testing.T, name, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(name), 0o755))
	require.NoError(t, os.WriteFile(name, []byte(content), 0o640))
}

func readTestFile(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(name)
	require.NoError(t, err)
	return string(data)
}

// putPath and restorePath take a path, as the tests are easier to read that way.
func putPath(trash *Trash, username, fsPath, virtualPath string, now time.Time) (TrashItem, error) {
	parent, err := os.OpenRoot(filepath.Dir(fsPath))
	if err != nil {
		return TrashItem{}, err
	}
	defer parent.Close()
	return trash.Put(username, parent, filepath.Base(fsPath), virtualPath, now)
}

func restorePath(trash *Trash, username, id, fsPath string) error {
	parent, err := os.OpenRoot(filepath.Dir(fsPath))
	if err != nil {
		return err
	}
	defer parent.Close()
	return trash.Restore(username, id, parent, filepath.Base(fsPath))
}

func TestTrashFileRoundTrip(t *testing.T) {
	trash, root := newTestTrash(t)
	src := filepath.Join(root, "data", "a.ini")
	writeTestFile(t, src, "conteudo")
	before, err := os.Stat(src)
	require.NoError(t, err)

	item, err := putPath(trash, "ana", src, "/a.ini", time.Now())
	require.NoError(t, err)
	assert.NoFileExists(t, src)
	assert.Equal(t, "a.ini", item.Name)
	assert.Equal(t, "/a.ini", item.VirtualPath)
	assert.Equal(t, int64(8), item.Size)
	assert.False(t, item.IsDir)

	items, err := trash.List("ana")
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, item.ID, items[0].ID)

	require.NoError(t, restorePath(trash, "ana", item.ID, src))
	assert.Equal(t, "conteudo", readTestFile(t, src))
	after, err := os.Stat(src)
	require.NoError(t, err)
	assert.Equal(t, before.Mode(), after.Mode())
	assert.Equal(t, before.ModTime(), after.ModTime())
	items, err = trash.List("ana")
	require.NoError(t, err)
	assert.Empty(t, items)
}

func TestTrashDirKeepsTree(t *testing.T) {
	trash, root := newTestTrash(t)
	src := filepath.Join(root, "data", "pasta")
	writeTestFile(t, filepath.Join(src, "sub", "x.txt"), "12345")
	require.NoError(t, os.MkdirAll(filepath.Join(src, "vazia"), 0o755))

	item, err := putPath(trash, "ana", src, "/pasta", time.Now())
	require.NoError(t, err)
	assert.True(t, item.IsDir)
	assert.Equal(t, int64(5), item.Size)
	assert.NoDirExists(t, src)

	require.NoError(t, restorePath(trash, "ana", item.ID, src))
	assert.Equal(t, "12345", readTestFile(t, filepath.Join(src, "sub", "x.txt")))
	assert.DirExists(t, filepath.Join(src, "vazia"))
}

func TestTrashRestoreNeverOverwrites(t *testing.T) {
	trash, root := newTestTrash(t)
	src := filepath.Join(root, "data", "a.ini")
	writeTestFile(t, src, "antigo")
	file, err := putPath(trash, "ana", src, "/a.ini", time.Now())
	require.NoError(t, err)
	writeTestFile(t, src, "novo")
	require.ErrorIs(t, restorePath(trash, "ana", file.ID, src), os.ErrExist)
	assert.Equal(t, "novo", readTestFile(t, src))

	dir := filepath.Join(root, "data", "pasta")
	writeTestFile(t, filepath.Join(dir, "x"), "antigo")
	folder, err := putPath(trash, "ana", dir, "/pasta", time.Now())
	require.NoError(t, err)
	// an empty folder would be silently replaced by a plain rename
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.ErrorIs(t, restorePath(trash, "ana", folder.ID, dir), os.ErrExist)

	items, err := trash.List("ana")
	require.NoError(t, err)
	assert.Len(t, items, 2)
}

func TestTrashSameNameTwice(t *testing.T) {
	trash, root := newTestTrash(t)
	src := filepath.Join(root, "data", "a.ini")
	now := time.Now()
	for _, content := range []string{"1", "2"} {
		writeTestFile(t, src, content)
		_, err := putPath(trash, "ana", src, "/a.ini", now)
		require.NoError(t, err)
	}
	items, err := trash.List("ana")
	require.NoError(t, err)
	assert.Len(t, items, 2)
}

func TestTrashIsolatesUsersAndPaths(t *testing.T) {
	trash, root := newTestTrash(t)
	src := filepath.Join(root, "data", "a.ini")
	writeTestFile(t, src, "x")
	item, err := putPath(trash, "ana", src, "/a.ini", time.Now())
	require.NoError(t, err)

	require.ErrorIs(t, restorePath(trash, "bia", item.ID, src), os.ErrNotExist)
	require.ErrorIs(t, trash.Delete("bia", item.ID), os.ErrNotExist)
	items, err := trash.List("bia")
	require.NoError(t, err)
	assert.Empty(t, items)

	for _, id := range []string{"", ".", "..", "../ana/" + item.ID, "a/b", `a\b`} {
		require.ErrorIs(t, trash.Delete("ana", id), os.ErrNotExist, id)
		require.ErrorIs(t, restorePath(trash, "ana", id, src), os.ErrNotExist, id)
	}
	for _, user := range []string{"", ".", "..", "../x", "a/b"} {
		_, err := trash.List(user)
		require.Error(t, err, user)
	}
	// outside the volume, the volume itself, and the trash itself
	outside := filepath.Join(t.TempDir(), "f")
	writeTestFile(t, outside, "x")
	for _, p := range []string{outside, root, filepath.Join(root, TrashDirName), filepath.Join(root, TrashDirName, "ana")} {
		_, err := putPath(trash, "ana", p, "/x", time.Now())
		require.Error(t, err, p)
	}
	require.Error(t, restorePath(trash, "ana", item.ID, outside+"2"))
	require.Error(t, restorePath(trash, "ana", item.ID, filepath.Join(root, TrashDirName, "x")))
	assert.FileExists(t, outside)
}

func TestTrashSymlinkMovesOnlyTheLink(t *testing.T) {
	trash, root := newTestTrash(t)
	target := filepath.Join(root, "data", "real.txt")
	writeTestFile(t, target, "x")
	link := filepath.Join(root, "data", "link")
	require.NoError(t, os.Symlink("real.txt", link))
	item, err := putPath(trash, "ana", link, "/link", time.Now())
	require.NoError(t, err)
	assert.FileExists(t, target)
	require.NoError(t, restorePath(trash, "ana", item.ID, link))
	dest, err := os.Readlink(link)
	require.NoError(t, err)
	assert.Equal(t, "real.txt", dest)
}

func TestTrashFailedPutKeepsSource(t *testing.T) {
	trash, root := newTestTrash(t)
	missing := filepath.Join(root, "data", "nada")
	require.NoError(t, os.MkdirAll(filepath.Dir(missing), 0o755))
	_, err := putPath(trash, "ana", missing, "/nada", time.Now())
	require.ErrorIs(t, err, os.ErrNotExist)
	items, err := trash.List("ana")
	require.NoError(t, err)
	assert.Empty(t, items)
	entries, err := os.ReadDir(filepath.Join(root, TrashDirName))
	if err == nil {
		for _, e := range entries {
			left, err := os.ReadDir(filepath.Join(root, TrashDirName, e.Name()))
			require.NoError(t, err)
			assert.Empty(t, left)
		}
	}
}

func TestTrashDeleteAndEmpty(t *testing.T) {
	trash, root := newTestTrash(t)
	var ids []string
	for _, name := range []string{"a", "b", "c"} {
		src := filepath.Join(root, "data", name)
		writeTestFile(t, src, name)
		item, err := putPath(trash, "ana", src, "/"+name, time.Now())
		require.NoError(t, err)
		ids = append(ids, item.ID)
	}
	other := filepath.Join(root, "data", "d")
	writeTestFile(t, other, "d")
	_, err := putPath(trash, "bia", other, "/d", time.Now())
	require.NoError(t, err)

	require.NoError(t, trash.Delete("ana", ids[0]))
	items, err := trash.List("ana")
	require.NoError(t, err)
	assert.Len(t, items, 2)
	require.NoError(t, trash.Empty("ana"))
	items, err = trash.List("ana")
	require.NoError(t, err)
	assert.Empty(t, items)
	items, err = trash.List("bia")
	require.NoError(t, err)
	assert.Len(t, items, 1)
}

func TestTrashPurge(t *testing.T) {
	trash, root := newTestTrash(t)
	now := time.Now()
	for name, age := range map[string]time.Duration{"velho": 8 * 24 * time.Hour, "medio": 3 * 24 * time.Hour, "novo": time.Hour} {
		src := filepath.Join(root, "data", name)
		writeTestFile(t, src, name)
		_, err := putPath(trash, "ana", src, "/"+name, now.Add(-age))
		require.NoError(t, err)
	}
	removed, err := trash.PurgeOlderThan(now.Add(-7 * 24 * time.Hour))
	require.NoError(t, err)
	assert.Equal(t, 1, removed)

	// low on space: the oldest go first, and it stops as soon as there is room
	calls := 0
	removed, err = trash.PurgeWhile(func() bool { calls++; return calls == 1 })
	require.NoError(t, err)
	assert.Equal(t, 1, removed)
	items, err := trash.List("ana")
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, "novo", items[0].Name)
}

// An entry without a readable record cannot be listed or restored. The purge
// goes by the folder date, otherwise it would hold disk space forever.
func TestTrashPurgeRemovesBrokenEntries(t *testing.T) {
	trash, root := newTestTrash(t)
	broken := filepath.Join(root, TrashDirName, "ana", "quebrado")
	writeTestFile(t, filepath.Join(broken, "item"), "x")
	items, err := trash.List("ana")
	require.NoError(t, err)
	assert.Empty(t, items)
	removed, err := trash.PurgeOlderThan(time.Now().Add(-time.Hour))
	require.NoError(t, err)
	assert.Zero(t, removed)
	old := time.Now().Add(-48 * time.Hour)
	require.NoError(t, os.Chtimes(broken, old, old))
	removed, err = trash.PurgeOlderThan(time.Now().Add(-time.Hour))
	require.NoError(t, err)
	assert.Equal(t, 1, removed)
	assert.NoDirExists(t, broken)
}

// The folder was opened and then its path became a link to the files of another
// user. What counts is the open folder.
func TestTrashUsesTheOpenFolder(t *testing.T) {
	trash, root := newTestTrash(t)
	mine, theirs := filepath.Join(root, "ana", "p"), filepath.Join(root, "bia")
	writeTestFile(t, filepath.Join(mine, "f"), "ana")
	writeTestFile(t, filepath.Join(theirs, "f"), "bia")
	parent, err := os.OpenRoot(mine)
	require.NoError(t, err)
	defer parent.Close()
	moved := filepath.Join(root, "ana", "q")
	require.NoError(t, os.Rename(mine, moved))
	require.NoError(t, os.Symlink(theirs, mine))

	item, err := trash.Put("ana", parent, "f", "/p/f", time.Now())
	require.NoError(t, err)
	assert.Equal(t, "bia", readTestFile(t, filepath.Join(theirs, "f")))
	assert.NoFileExists(t, filepath.Join(moved, "f"))

	require.NoError(t, os.Remove(filepath.Join(theirs, "f")))
	require.NoError(t, trash.Restore("ana", item.ID, parent, "f"))
	assert.NoFileExists(t, filepath.Join(theirs, "f"))
	assert.Equal(t, "ana", readTestFile(t, filepath.Join(moved, "f")))
}

// A link may point to the trash of another user: the name does not tell it.
func TestTrashRefusesFoldersInsideTheTrash(t *testing.T) {
	trash, root := newTestTrash(t)
	writeTestFile(t, filepath.Join(root, "bia", "f"), "x")
	item, err := putPath(trash, "bia", filepath.Join(root, "bia", "f"), "/f", time.Now())
	require.NoError(t, err)
	link := filepath.Join(root, "atalho")
	require.NoError(t, os.Symlink(filepath.Join(TrashDirName, "bia", item.ID), link))
	_, err = putPath(trash, "ana", filepath.Join(link, trashItemName), "/atalho/item", time.Now())
	require.ErrorIs(t, err, os.ErrInvalid)
	items, err := trash.List("bia")
	require.NoError(t, err)
	assert.Len(t, items, 1)
}

func TestTrashAcceptsAnyFileName(t *testing.T) {
	trash, root := newTestTrash(t)
	for _, name := range []string{`a\b`, "x\" y", "acentua\u00e7\u00e3o", "latin1-\xe7"} {
		file := filepath.Join(root, "data", name)
		writeTestFile(t, file, name)
		item, err := putPath(trash, "ana", file, "/"+name, time.Now())
		require.NoError(t, err, name)
		require.NoError(t, restorePath(trash, "ana", item.ID, file), name)
		assert.Equal(t, name, readTestFile(t, file))
	}
}
