package vfs

import (
	"os"
	"path/filepath"
)

// OpenParent opens the folder that holds name, through the root that confines
// the user, and returns it with the last component of name. With create, the
// missing folders are created. The root itself is refused: what holds it is out
// of reach.
//
// The returned root is a file descriptor: it keeps pointing to the same folder
// even if the path changes, so what is checked is what is used. The caller must
// close it.
func (fs *OsFs) OpenParent(name string, create bool) (*os.Root, string, error) {
	root, rel, err := fs.toRootRelative(name)
	if err != nil {
		return nil, "", err
	}
	if rel == "." {
		return nil, "", &os.PathError{Op: "open parent", Path: name, Err: os.ErrPermission}
	}
	dir := filepath.Dir(rel)
	if create && dir != "." {
		if err := root.MkdirAll(dir, 0o755); err != nil {
			return nil, "", err
		}
	}
	parent, err := root.OpenRoot(dir)
	if err != nil {
		return nil, "", err
	}
	return parent, filepath.Base(rel), nil
}

// CheckNoReplace makes RenameAcrossRoots fail if the target exists.
const CheckNoReplace = 1 << 8

// RenameFn moves an entry from one open folder to another.
type RenameFn func(source *os.Root, name string, target *os.Root, newName string) error

// RenameWith is Rename that leaves the last step to rename. As Rename, it
// returns ErrCrossRename if the move crosses roots or devices.
func (fs *OsFs) RenameWith(source, target string, rename RenameFn) error {
	err := fs.renameWith(source, target, rename)
	if isPathResolutionError(err) || isCrossDeviceError(err) {
		return ErrCrossRename
	}
	return err
}

func (fs *OsFs) renameWith(source, target string, rename RenameFn) error {
	from, name, err := fs.OpenParent(source, false)
	if err != nil {
		return err
	}
	defer from.Close()
	to, newName, err := fs.OpenParent(target, false)
	if err != nil {
		return err
	}
	defer to.Close()
	return rename(from, name, to, newName)
}
