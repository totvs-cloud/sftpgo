package common

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// withDirs gives fn the descriptors of two folders that are already open.
func withDirs(source, target *os.Root, fn func(source, target int) error) error {
	s, err := source.Open(".")
	if err != nil {
		return err
	}
	defer s.Close()
	t, err := target.Open(".")
	if err != nil {
		return err
	}
	defer t.Close()
	return fn(int(s.Fd()), int(t.Fd()))
}

// renameBetween moves an entry from one open folder to another. No path is
// walked: both names are a single component, and renameat does not follow a
// link in it.
func renameBetween(source *os.Root, name string, target *os.Root, newName string) error {
	err := withDirs(source, target, func(s, t int) error { return unix.Renameat(s, name, t, newName) })
	return linkError("rename", name, newName, err)
}

// renameNoReplace is renameBetween that fails with os.ErrExist if newName is
// taken.
func renameNoReplace(source *os.Root, name string, target *os.Root, newName string) error {
	err := withDirs(source, target, func(s, t int) error {
		err := unix.Renameat2(s, name, t, newName, unix.RENAME_NOREPLACE)
		if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.ENOTSUP) {
			return linkNoReplace(s, name, t, newName) // NFS does not know the flag
		}
		return err
	})
	return linkError("rename", name, newName, err)
}

// linkNoReplace does it without the flag. For a file it is still atomic, because
// link refuses a taken name. A folder cannot be linked: there the rename could
// only replace an empty folder created at that very instant.
func linkNoReplace(source int, name string, target int, newName string) error {
	err := unix.Linkat(source, name, target, newName, 0)
	if err == nil {
		return unix.Unlinkat(source, name, 0)
	}
	if errors.Is(err, unix.EEXIST) {
		return err
	}
	var st unix.Stat_t
	if err := unix.Fstatat(target, newName, &st, unix.AT_SYMLINK_NOFOLLOW); err == nil {
		return unix.EEXIST
	} else if !errors.Is(err, unix.ENOENT) {
		return err
	}
	return unix.Renameat(source, name, target, newName)
}

func linkError(op, name, newName string, err error) error {
	if err == nil {
		return nil
	}
	return &os.LinkError{Op: op, Old: name, New: newName, Err: err}
}

// openDirAbove opens the folder that holds an open folder.
func openDirAbove(dir *os.File) (*os.File, error) {
	fd, err := unix.Openat(int(dir.Fd()), "..", unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: "..", Err: err}
	}
	return os.NewFile(uintptr(fd), ".."), nil
}
