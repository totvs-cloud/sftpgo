package common

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// The way used where the volume does not know RENAME_NOREPLACE, such as NFS.
func TestTrashLinkNoReplace(t *testing.T) {
	dir := t.TempDir()
	move := func(name, newName string) error {
		root, err := os.OpenRoot(dir)
		require.NoError(t, err)
		defer root.Close()
		return withDirs(root, root, func(s, d int) error { return linkNoReplace(s, name, d, newName) })
	}
	writeTestFile(t, filepath.Join(dir, "a"), "a")
	writeTestFile(t, filepath.Join(dir, "b"), "b")
	require.ErrorIs(t, move("a", "b"), os.ErrExist)
	assert.Equal(t, "b", readTestFile(t, filepath.Join(dir, "b")))
	require.NoError(t, move("a", "c"))
	assert.NoFileExists(t, filepath.Join(dir, "a"))
	assert.Equal(t, "a", readTestFile(t, filepath.Join(dir, "c")))

	writeTestFile(t, filepath.Join(dir, "p", "x"), "x")
	require.NoError(t, os.Mkdir(filepath.Join(dir, "vazia"), 0o755))
	require.ErrorIs(t, move("p", "vazia"), os.ErrExist)
	require.NoError(t, move("p", "q"))
	assert.Equal(t, "x", readTestFile(t, filepath.Join(dir, "q", "x")))
	require.ErrorIs(t, move("nada", "z"), os.ErrNotExist)
}

// While one connection deletes and restores, another one keeps replacing the
// folder by a link to the files of another user, which must stay where they are.
func TestConnectionTrashRaceWithLink(t *testing.T) {
	volume := enableTestTrash(t)
	home := filepath.Join(volume, "ana")
	other := filepath.Join(volume, "bia")
	writeTestFile(t, filepath.Join(other, "f"), "bia")
	writeTestFile(t, filepath.Join(home, "p", "f"), "ana")
	require.NoError(t, os.Symlink("../bia", filepath.Join(home, "atalho")))
	mine, err := os.OpenRoot(filepath.Join(home, "p"))
	require.NoError(t, err)
	defer mine.Close()
	conn := trashTestConnection(t, "ana", home)

	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
				_ = unix.Renameat2(unix.AT_FDCWD, filepath.Join(home, "p"),
					unix.AT_FDCWD, filepath.Join(home, "atalho"), unix.RENAME_EXCHANGE)
			}
		}
	}()
	deleted, restored := 0, 0
	for end := time.Now().Add(2 * time.Second); time.Now().Before(end); {
		item, err := conn.MoveToTrash("/p/f")
		if err != nil {
			continue
		}
		deleted++
		if !assert.Equal(t, int64(3), item.Size) || !assert.FileExists(t, filepath.Join(other, "f")) {
			break
		}
		// the name is free on both sides, so a restore may go to either
		require.NoError(t, os.Rename(filepath.Join(other, "f"), filepath.Join(other, "g")))
		for range 200 {
			if _, err = conn.RestoreFromTrash(item.ID, false); err == nil {
				restored++
				break
			}
		}
		leaked := !assert.NoFileExists(t, filepath.Join(other, "f"))
		require.NoError(t, os.Rename(filepath.Join(other, "g"), filepath.Join(other, "f")))
		if leaked {
			break
		}
		require.NoError(t, mine.WriteFile("f", []byte("ana"), 0o640))
	}
	close(stop)
	<-done
	assert.Positive(t, deleted)
	assert.Positive(t, restored)
	assert.Equal(t, "bia", readTestFile(t, filepath.Join(other, "f")))
}
