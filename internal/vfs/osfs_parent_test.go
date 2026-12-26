package vfs

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOsFsOpenParent(t *testing.T) {
	volume := t.TempDir()
	home := filepath.Join(volume, "ana")
	require.NoError(t, os.MkdirAll(filepath.Join(home, "p"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(volume, "bia"), 0o755))
	require.NoError(t, os.Symlink("../bia", filepath.Join(home, "fora")))
	fs := NewOsFs("", home, "", nil).(*OsFs)
	defer fs.Close()

	_, _, err := fs.OpenParent(home, false)
	require.ErrorIs(t, err, os.ErrPermission)
	for _, name := range []string{filepath.Join(volume, "bia", "x"), filepath.Join(home, "fora", "x")} {
		_, _, err = fs.OpenParent(name, true)
		require.Error(t, err, name)
	}
	_, _, err = fs.OpenParent(filepath.Join(home, "a", "b", "x"), false)
	require.ErrorIs(t, err, os.ErrNotExist)

	for name, create := range map[string]bool{"x": false, "p/x": false, "a/b/x": true} {
		parent, base, err := fs.OpenParent(filepath.Join(home, name), create)
		require.NoError(t, err, name)
		assert.Equal(t, "x", base)
		require.NoError(t, parent.WriteFile(base, nil, 0o600))
		require.NoError(t, parent.Close())
		assert.FileExists(t, filepath.Join(home, name))
	}

	// the folder is replaced by a link after being opened
	parent, base, err := fs.OpenParent(filepath.Join(home, "p", "novo"), false)
	require.NoError(t, err)
	defer parent.Close()
	require.NoError(t, os.Rename(filepath.Join(home, "p"), filepath.Join(home, "q")))
	require.NoError(t, os.Symlink("../bia", filepath.Join(home, "p")))
	require.NoError(t, parent.WriteFile(base, nil, 0o600))
	assert.FileExists(t, filepath.Join(home, "q", "novo"))
	assert.NoFileExists(t, filepath.Join(volume, "bia", "novo"))
}
