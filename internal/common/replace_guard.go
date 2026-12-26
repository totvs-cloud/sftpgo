package common

import (
	"errors"
	"fmt"
	"os"
	"path"
	"time"

	"github.com/drakkan/sftpgo/v2/internal/dataprovider"
	"github.com/drakkan/sftpgo/v2/internal/logger"
	"github.com/drakkan/sftpgo/v2/internal/vfs"
)

// replacePolicy says what happens to a file that is in the way. The zero value
// is what the server always did: it is overwritten. Only the WebClient changes
// it, for one connection.
type replacePolicy struct {
	refuse bool // Copy and Rename fail with os.ErrExist
	keep   bool // an upload sends the old file to the trash
}

// RefuseReplace makes Copy and Rename fail if the target exists. The page checks
// the names before asking, and another session may create one in the meantime.
// checkReplace answers early, and what settles it is the operation itself, which
// cannot take the place of another entry: renameEntry, createFlags and mkdir.
func (c *BaseConnection) RefuseReplace() { c.replace.refuse = true }

// KeepReplaced makes the uploads send the file they replace to the trash, if the
// user has it.
func (c *BaseConnection) KeepReplaced() { c.replace.keep = TrashAvailable(&c.User) }

// createFlags are the flags to create the target of a copy. Zero is the default
// of the filesystem, which truncates what is there.
func (c *BaseConnection) createFlags() int {
	if c.replace.refuse {
		return os.O_WRONLY | os.O_CREATE | os.O_EXCL
	}
	return 0
}

// UploadFlags are the flags to create the file of an upload. Who keeps the
// replaced files never truncates one that appeared after the check. An upload to
// a link writes to its target, as always: the link itself is not replaced.
func (c *BaseConnection) UploadFlags(fs vfs.Fs, fsPath string, isNewFile bool) int {
	if c.replace.keep && isNewFile {
		if info, err := fs.Lstat(fsPath); err != nil || info.Mode()&os.ModeSymlink == 0 {
			return os.O_WRONLY | os.O_CREATE | os.O_EXCL
		}
	}
	return os.O_WRONLY | os.O_CREATE | os.O_TRUNC
}

// moveChecks adds to the checks of a move that it cannot replace the target.
func (c *BaseConnection) moveChecks(checks int) int {
	if c.replace.refuse {
		return checks | vfs.CheckNoReplace
	}
	return checks
}

// renameEntry is fs.Rename that does not replace the target if the connection
// refuses it.
func (c *BaseConnection) renameEntry(fs vfs.Fs, source, target string, checks int) (int, int64, error) {
	local, ok := fs.(interface {
		RenameWith(source, target string, rename vfs.RenameFn) error
	})
	if !ok || !c.replace.refuse {
		return fs.Rename(source, target, checks)
	}
	return -1, -1, local.RenameWith(source, target, renameNoReplace)
}

// isTaken reports whether err is the refusal of the operation itself.
func (c *BaseConnection) isTaken(err error) bool {
	return (c.replace.refuse || c.replace.keep) && errors.Is(err, os.ErrExist)
}

func (c *BaseConnection) checkReplace(target os.FileInfo, virtualPath string) error {
	if target == nil || !c.replace.refuse {
		return nil
	}
	return fmt.Errorf("the target %q already exists: %w", virtualPath, os.ErrExist)
}

// KeepsReplaced reports whether the existing file goes to the trash instead of
// being overwritten in place. After that the upload creates a new file, so who
// can only overwrite keeps overwriting.
func (c *BaseConnection) KeepsReplaced(info os.FileInfo, virtualPath string) bool {
	return c.replace.keep && info != nil && info.Mode().IsRegular() &&
		c.User.HasPerms([]string{dataprovider.PermUpload, dataprovider.PermOverwrite}, path.Dir(virtualPath))
}

// MoveReplacedToTrash takes the existing file out of the way of an upload. The
// returned function puts it back, for when the upload cannot even start.
func (c *BaseConnection) MoveReplacedToTrash(virtualPath string) (func(), error) {
	trash, err := c.trash()
	if err != nil {
		return nil, err
	}
	fs, fsPath, err := c.GetFsAndResolvedPath(virtualPath)
	if err != nil {
		return nil, err
	}
	parent, name, err := openTrashParent(fs, fsPath, false)
	if err != nil {
		return nil, c.GetFsError(fs, err)
	}
	defer parent.Close()
	item, err := trash.PutReplaced(c.User.Username, parent, name, virtualPath, time.Now())
	if err != nil {
		c.Log(logger.LevelError, "failed to move the replaced file %q to the trash: %+v", fsPath, err)
		return nil, c.trashError(err)
	}
	c.Log(logger.LevelInfo, "%q is being replaced, the old file is in the trash, item %s", virtualPath, item.ID)
	return func() {
		parent, name, err := openTrashParent(fs, fsPath, false)
		if err == nil {
			err = errors.Join(trash.Restore(c.User.Username, item.ID, parent, name), parent.Close())
		}
		if err != nil {
			c.Log(logger.LevelWarn, "unable to put the replaced file %q back, it is still in the trash: %v", fsPath, err)
		}
	}, nil
}
