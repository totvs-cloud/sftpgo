package common

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/pkg/sftp"

	"github.com/drakkan/sftpgo/v2/internal/dataprovider"
	"github.com/drakkan/sftpgo/v2/internal/logger"
	"github.com/drakkan/sftpgo/v2/internal/util"
	"github.com/drakkan/sftpgo/v2/internal/vfs"
)

// The trash is off unless the tool sets the volume. With envTrashMode "off"
// nothing new goes to it, but what is already there still expires: otherwise
// turning it off would leave the files in the volume forever.
const (
	envTrashMode           = "TCLOUD_TRASH"
	envTrashVolume         = "TCLOUD_TRASH_VOLUME"
	envTrashDays           = "TCLOUD_TRASH_DAYS"
	envTrashMinFreePercent = "TCLOUD_TRASH_MIN_FREE_PERCENT"

	defaultTrashDays           = 7
	defaultTrashMinFreePercent = 10
	trashPurgeInterval         = 5 * time.Minute
	trashLogSender             = "Trash"
)

type trashState struct {
	store          *Trash
	volume         string
	days           int
	minFreePercent int
	// purgeOnly: turned off with items still to expire
	purgeOnly bool
}

var activeTrash atomic.Pointer[trashState]

func currentTrash() *trashState { return activeTrash.Load() }

func closeTrash() {
	if old := activeTrash.Swap(nil); old != nil {
		_ = old.store.Close()
	}
}

func trashSetting(key string, def, lo, hi int) (int, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return def, nil
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v < lo || v > hi {
		return 0, fmt.Errorf("%s must be between %d and %d, got %q", key, lo, hi, raw)
	}
	return v, nil
}

func initTrash() error {
	closeTrash()
	volume := strings.TrimSpace(os.Getenv(envTrashVolume))
	if volume == "" {
		return nil
	}
	days, err := trashSetting(envTrashDays, defaultTrashDays, 1, 365)
	if err != nil {
		return err
	}
	minFree, err := trashSetting(envTrashMinFreePercent, defaultTrashMinFreePercent, 0, 90)
	if err != nil {
		return err
	}
	purgeOnly := strings.TrimSpace(os.Getenv(envTrashMode)) == "off"
	if purgeOnly {
		if _, err := os.Lstat(filepath.Join(volume, TrashDirName)); err != nil {
			return nil
		}
	}
	store, err := OpenTrash(volume)
	if err != nil {
		return err
	}
	if !purgeOnly {
		if err := store.prepare(); err != nil {
			_ = store.Close()
			return err
		}
	}
	activeTrash.Store(&trashState{
		store: store, volume: filepath.Clean(volume), days: days, minFreePercent: minFree, purgeOnly: purgeOnly,
	})
	return nil
}

// startTrash turns the trash on and schedules its cleanup. A volume that does
// not accept the trash must not take the access to the files away: the trash
// stays off and the page tells that deleting is permanent.
func startTrash() {
	if err := initTrash(); err != nil {
		logger.Error(trashLogSender, "", "trash disabled, deletions are permanent: %v", err)
	}
	if currentTrash() == nil {
		return
	}
	_, err := eventScheduler.AddFunc(fmt.Sprintf("@every %s", trashPurgeInterval), func() { purgeTrash(TrashLowSpace) })
	util.PanicOnError(err)
	t := currentTrash()
	logger.Info(trashLogSender, "", "trash started, volume %q, days %d, min free space %d%%, purge only: %t",
		t.volume, t.days, t.minFreePercent, t.purgeOnly)
}

// purgeTrash removes the expired items and then, while lowSpace says so, the
// oldest of the remaining ones: the trash must never fill the volume.
func purgeTrash(lowSpace func() bool) {
	t := currentTrash()
	if t == nil {
		return
	}
	expired, err := t.store.PurgeOlderThan(time.Now().AddDate(0, 0, -t.days))
	forSpace, errSpace := t.store.PurgeWhile(lowSpace)
	if err = errors.Join(err, errSpace); err != nil {
		logger.Warn(trashLogSender, "", "unable to purge some items: %v", err)
	}
	if expired+forSpace > 0 {
		logger.Info(trashLogSender, "", "purged items, expired: %d, for disk space: %d", expired, forSpace)
	}
}

func isLowSpace(st *sftp.StatVFS, minFreePercent int) bool {
	// multiplying first keeps the integer division from rounding the limit
	return AvailableSpace(st)*100 < st.TotalSpace()*uint64(minFreePercent)
}

// TrashLowSpace reports whether the volume is below the minimum free space. In
// that case a deleted item may not stay for the configured number of days.
func TrashLowSpace() bool {
	t := currentTrash()
	if t == nil {
		return false
	}
	st, err := vfs.NewOsFs("", t.volume, "", nil).GetAvailableDiskSize(t.volume)
	if err != nil {
		logger.Warn(trashLogSender, "", "unable to get the free space: %v", err)
		return false
	}
	return isLowSpace(st, t.minFreePercent)
}

// TrashDays returns for how many days a deleted item is kept.
func TrashDays() int {
	if t := currentTrash(); t != nil {
		return t.days
	}
	return 0
}

// TrashAvailable reports whether the trash is on for this user. Who cannot
// delete in any folder does not see it.
func TrashAvailable(user *dataprovider.User) bool {
	return trashEnabledFor(user) && canDeleteSomewhere(user)
}

// TrashEnabled reports whether what the user deletes goes to the trash.
func (c *BaseConnection) TrashEnabled() bool {
	return trashEnabledFor(&c.User)
}

// trashEnabledFor requires all the folders in the volume: what the page tells
// must be true for all of them.
func trashEnabledFor(user *dataprovider.User) bool {
	t := currentTrash()
	if t == nil || t.purgeOnly || user.FsConfig.Provider != 0 {
		return false
	}
	if !t.contains(user.GetHomeDir()) {
		return false
	}
	for idx := range user.VirtualFolders {
		f := &user.VirtualFolders[idx]
		if f.FsConfig.Provider != 0 || !t.contains(f.MappedPath) {
			return false
		}
	}
	return true
}

func canDeleteSomewhere(user *dataprovider.User) bool {
	for dir := range user.Permissions {
		if user.HasAnyPerm([]string{
			dataprovider.PermDelete, dataprovider.PermDeleteFiles, dataprovider.PermDeleteDirs,
		}, dir) {
			return true
		}
	}
	return false
}

func (t *trashState) contains(dir string) bool {
	rel, err := filepath.Rel(t.volume, dir)
	return err == nil && filepath.IsLocal(rel)
}

func (c *BaseConnection) trash() (*Trash, error) {
	if !c.TrashEnabled() {
		return nil, c.GetOpUnsupportedError()
	}
	return currentTrash().store, nil
}

func (c *BaseConnection) trashError(err error) error {
	switch {
	case errors.Is(err, os.ErrNotExist):
		return c.GetNotExistError()
	case errors.Is(err, os.ErrPermission):
		return c.GetPermissionDeniedError()
	case errors.Is(err, os.ErrExist):
		return err
	default:
		return c.GetGenericError(err)
	}
}

// openTrashParent opens the folder of an item through the filesystem of the user,
// which refuses a path that leaves the home by a link. From there on only the
// open folder is used, never the path.
func openTrashParent(fs vfs.Fs, fsPath string, create bool) (*os.Root, string, error) {
	local, ok := fs.(interface {
		OpenParent(name string, create bool) (*os.Root, string, error)
	})
	if !ok {
		return nil, "", errors.ErrUnsupported
	}
	return local.OpenParent(fsPath, create)
}

// MoveToTrash is what a deletion in the WebClient does. It asks for the same
// permissions as RemoveAll, which stays as it is because moving between virtual
// folders uses it to remove the source.
func (c *BaseConnection) MoveToTrash(virtualPath string) (TrashItem, error) {
	trash, err := c.trash()
	if err != nil {
		return TrashItem{}, err
	}
	fs, fsPath, err := c.GetFsAndResolvedPath(virtualPath)
	if err != nil {
		return TrashItem{}, err
	}
	parent, name, err := openTrashParent(fs, fsPath, false)
	if err != nil {
		return TrashItem{}, c.GetFsError(fs, err)
	}
	defer parent.Close()
	info, err := parent.Lstat(name)
	if err != nil {
		return TrashItem{}, c.GetFsError(fs, err)
	}
	if info.IsDir() {
		err = c.IsRemoveDirAllowed(fs, fsPath, virtualPath)
		if err == nil && c.hasPermissionsInside(virtualPath) {
			err = c.GetOpUnsupportedError()
		}
	} else {
		err = c.IsRemoveFileAllowed(virtualPath)
	}
	if err != nil {
		return TrashItem{}, err
	}

	startTime := time.Now()
	item, err := trash.Put(c.User.Username, parent, name, virtualPath, startTime)
	if err != nil {
		c.Log(logger.LevelError, "failed to move %q to the trash: %+v", fsPath, err)
		return TrashItem{}, c.trashError(err)
	}
	elapsed := time.Since(startTime).Nanoseconds() / 1000000
	sender, operation := removeLogSender, operationDelete
	if item.IsDir {
		sender, operation = rmdirLogSender, operationRmdir
	}
	logger.CommandLog(sender, fsPath, "", virtualPath, "", c.User.Username, "", c.ID, c.protocol, -1, -1, "", "", "", -1,
		c.localAddr, c.remoteAddr, elapsed)
	c.Log(logger.LevelInfo, "%q moved to the trash, item %s", virtualPath, item.ID)
	_ = ExecuteActionNotification(c, operation, fsPath, virtualPath, "", "", "", item.Size, nil, elapsed, nil)
	return item, nil
}

// hasPermissionsInside reports whether some subfolder has rules of its own. The
// folder goes to the trash as a whole, so they would not be applied.
func (c *BaseConnection) hasPermissionsInside(virtualPath string) bool {
	for p := range c.User.Permissions {
		if strings.HasPrefix(p, strings.TrimSuffix(virtualPath, "/")+"/") {
			return true
		}
	}
	return false
}

// ListTrash returns what the user deleted, most recent first.
func (c *BaseConnection) ListTrash() ([]TrashItem, error) {
	trash, err := c.trash()
	if err != nil {
		return nil, err
	}
	items, err := trash.List(c.User.Username)
	if err != nil {
		return nil, c.trashError(err)
	}
	return items, nil
}

// RestoreFromTrash puts an item back where it was and returns its path. If the
// name is taken it returns os.ErrExist or, with keepBoth, uses "name (1)".
func (c *BaseConnection) RestoreFromTrash(id string, keepBoth bool) (string, error) {
	trash, err := c.trash()
	if err != nil {
		return "", err
	}
	item, err := trash.Get(c.User.Username, id)
	if err != nil {
		return "", c.trashError(err)
	}
	target := util.CleanPath(item.VirtualPath)
	if err := c.checkRestore(target, item); err != nil {
		return "", err
	}
	for n := 0; ; n++ {
		candidate := target
		if n > 0 {
			candidate = path.Join(path.Dir(target), numberedName(path.Base(target), item.IsDir, n))
		}
		fs, fsPath, err := c.GetFsAndResolvedPath(candidate)
		if err != nil {
			return "", err
		}
		parent, name, err := openTrashParent(fs, fsPath, true)
		if err != nil {
			return "", c.GetFsError(fs, err)
		}
		err = trash.Restore(c.User.Username, id, parent, name)
		_ = parent.Close()
		if err == nil {
			c.Log(logger.LevelInfo, "item %s restored from the trash to %q", id, candidate)
			return candidate, nil
		}
		if !keepBoth || !errors.Is(err, os.ErrExist) || n >= 1000 {
			return "", c.trashError(err)
		}
	}
}

// checkRestore applies the rules of today, not the ones of when the item was
// deleted. Who can delete can restore, even without the upload permission: the
// trash of a user has only what that user deleted, so it is an undo.
func (c *BaseConnection) checkRestore(target string, item TrashItem) error {
	parent := path.Dir(target)
	if !c.canDeleteTrashItem(item) && (!c.User.HasPerm(dataprovider.PermUpload, parent) ||
		(item.IsDir && !c.User.HasPerm(dataprovider.PermCreateDirs, parent))) {
		return c.GetPermissionDeniedError()
	}
	if ok, policy := c.User.IsFileAllowed(target); !ok {
		return c.GetErrorForDeniedFile(policy)
	}
	// Only the missing folders need the permission to create them.
	for dir := parent; ; dir = path.Dir(dir) {
		fs, fsPath, err := c.GetFsAndResolvedPath(dir)
		if err != nil {
			return err
		}
		info, err := fs.Stat(fsPath)
		if err == nil {
			if !info.IsDir() {
				return c.GetOpUnsupportedError()
			}
			return nil
		}
		if !fs.IsNotExist(err) || dir == "/" {
			return c.GetFsError(fs, err)
		}
		if !c.User.HasPerm(dataprovider.PermCreateDirs, path.Dir(dir)) {
			return c.GetPermissionDeniedError()
		}
	}
}

var compoundExtension = regexp.MustCompile(`(?i)\.tar\.(gz|bz2|xz|zst)$`)

// numberedName follows the same rule as the page: "a (1).txt", "x (1).tar.gz".
func numberedName(name string, isDir bool, n int) string {
	dot := -1
	if !isDir {
		dot = strings.LastIndex(name, ".")
		if loc := compoundExtension.FindStringIndex(name); loc != nil && loc[0] > 0 {
			dot = loc[0]
		}
	}
	if dot <= 0 {
		return fmt.Sprintf("%s (%d)", name, n)
	}
	return fmt.Sprintf("%s (%d)%s", name[:dot], n, name[dot:])
}

func (c *BaseConnection) canDeleteTrashItem(item TrashItem) bool {
	perms := []string{dataprovider.PermDelete, dataprovider.PermDeleteFiles}
	if item.IsDir {
		perms[1] = dataprovider.PermDeleteDirs
	}
	return c.User.HasAnyPerm(perms, path.Dir(util.CleanPath(item.VirtualPath)))
}

// DeleteFromTrash removes an item for good.
func (c *BaseConnection) DeleteFromTrash(id string) error {
	trash, err := c.trash()
	if err != nil {
		return err
	}
	item, err := trash.Get(c.User.Username, id)
	if err != nil {
		return c.trashError(err)
	}
	if !c.canDeleteTrashItem(item) {
		return c.GetPermissionDeniedError()
	}
	if err := trash.Delete(c.User.Username, id); err != nil {
		return c.trashError(err)
	}
	c.Log(logger.LevelInfo, "item %s, %q, removed from the trash", id, item.VirtualPath)
	return nil
}

// EmptyTrash removes for good everything the user has in the trash.
func (c *BaseConnection) EmptyTrash() error {
	items, err := c.ListTrash()
	if err != nil {
		return err
	}
	for _, item := range items {
		if !c.canDeleteTrashItem(item) {
			return c.GetPermissionDeniedError()
		}
	}
	if err := currentTrash().store.Empty(c.User.Username); err != nil {
		return c.trashError(err)
	}
	c.Log(logger.LevelInfo, "trash emptied, items: %d", len(items))
	return nil
}
