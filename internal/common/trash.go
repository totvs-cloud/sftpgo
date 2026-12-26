package common

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/rs/xid"
)

// TrashDirName is the folder, at the root of the volume, that holds what was
// deleted from the WebClient.
const TrashDirName = ".tcloud-trash"

const (
	trashMetaName = "meta.json"
	trashItemName = "item"
)

// TrashItem describes a deleted file or folder that can still be restored.
type TrashItem struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	VirtualPath string    `json:"virtual_path"`
	IsDir       bool      `json:"is_dir"`
	Size        int64     `json:"size"`
	DeletedAt   time.Time `json:"deleted_at"`
	// Replaced: an upload took its place, nobody deleted it
	Replaced bool `json:"replaced,omitempty"`
}

// Trash keeps deleted items in <volume>/.tcloud-trash/<user>/<id>/, each with
// its record (meta.json) and its content (item).
//
// It lives in the same volume as the files, so deleting and restoring are a
// rename: instantaneous even for a large folder, and with no extra disk space.
// All the access goes through os.Root, so neither a symlink nor a crafted name
// reaches outside the volume.
//
// The other side of the move is a folder the caller already opened, confined to
// what the user reaches (vfs.OsFs.OpenParent). A path would not do: the volume
// has the folders of every user, and a folder replaced by a link between the
// check and the move would reach the files of someone else.
//
// Trash knows nothing about permissions: the caller checks them before calling.
type Trash struct {
	root *os.Root
}

// OpenTrash opens the trash of the volume mounted at dir.
func OpenTrash(dir string) (*Trash, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("unable to open the trash volume: %w", err)
	}
	return &Trash{root: root}, nil
}

// prepare creates the trash folder and checks that it can be written, so a
// volume that refuses it is known at startup and not at the first deletion.
func (t *Trash) prepare() error {
	if err := t.root.MkdirAll(TrashDirName, 0o700); err != nil {
		return fmt.Errorf("unable to create the trash folder: %w", err)
	}
	probe := path.Join(TrashDirName, ".probe")
	if err := t.root.WriteFile(probe, nil, 0o600); err != nil {
		return fmt.Errorf("unable to write to the trash folder: %w", err)
	}
	return t.root.Remove(probe)
}

// Close releases the volume.
func (t *Trash) Close() error {
	return t.root.Close()
}

// checkParent refuses a folder outside the volume or inside the trash. It climbs
// from the open folder instead of looking at names, which a link would deceive.
func (t *Trash) checkParent(parent *os.Root) error {
	volume, err := t.root.Stat(".")
	if err != nil {
		return err
	}
	trash, err := t.root.Stat(TrashDirName)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	dir, err := parent.Open(".")
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	for {
		info, err := dir.Stat()
		if err != nil {
			return err
		}
		if os.SameFile(info, trash) {
			return fmt.Errorf("the folder belongs to the trash: %w", os.ErrInvalid)
		}
		if os.SameFile(info, volume) {
			return nil
		}
		above, err := openDirAbove(dir)
		if err != nil {
			return err
		}
		_ = dir.Close()
		dir = above
		if next, err := dir.Stat(); err != nil || os.SameFile(next, info) {
			return errors.Join(fmt.Errorf("the folder is not inside the trash volume: %w", os.ErrInvalid), err)
		}
	}
}

// validEntryName accepts a single path component.
func validEntryName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.Contains(name, "/")
}

// validTrashComponent is for what comes from outside, the user and the id.
func validTrashComponent(name string) bool {
	return validEntryName(name) && !strings.Contains(name, `\`)
}

func userTrashDir(username string) (string, error) {
	if !validTrashComponent(username) {
		return "", fmt.Errorf("invalid trash user %q: %w", username, os.ErrInvalid)
	}
	return path.Join(TrashDirName, username), nil
}

// entry returns the folder of an item that exists and belongs to the user.
func (t *Trash) entry(username, id string) (string, error) {
	base, err := userTrashDir(username)
	if err != nil {
		return "", err
	}
	if !validTrashComponent(id) {
		return "", fmt.Errorf("invalid trash item %q: %w", id, os.ErrNotExist)
	}
	dir := path.Join(base, id)
	if _, err := t.root.Lstat(dir); err != nil {
		return "", err
	}
	return dir, nil
}

// Put moves the entry name of an open folder to the trash of the user. The record
// is written before the move: if the process dies in between, what is left is
// a record without content, never content that nobody can find.
func (t *Trash) Put(username string, parent *os.Root, name, virtualPath string, now time.Time) (TrashItem, error) {
	return t.put(username, parent, name, virtualPath, false, now)
}

// PutReplaced is Put for a file that an upload is about to replace.
func (t *Trash) PutReplaced(username string, parent *os.Root, name, virtualPath string, now time.Time) (TrashItem, error) {
	return t.put(username, parent, name, virtualPath, true, now)
}

func (t *Trash) put(username string, parent *os.Root, name, virtualPath string, replaced bool, now time.Time) (TrashItem, error) {
	base, err := userTrashDir(username)
	if err != nil {
		return TrashItem{}, err
	}
	if !validEntryName(name) {
		return TrashItem{}, fmt.Errorf("invalid name %q: %w", name, os.ErrInvalid)
	}
	if err := t.checkParent(parent); err != nil {
		return TrashItem{}, err
	}
	info, err := parent.Lstat(name)
	if err != nil {
		return TrashItem{}, err
	}
	if trash, err := t.root.Stat(TrashDirName); err == nil && os.SameFile(info, trash) {
		return TrashItem{}, fmt.Errorf("the trash cannot be deleted: %w", os.ErrInvalid)
	}
	item := TrashItem{
		ID:          xid.NewWithTime(now).String(),
		Name:        path.Base(virtualPath),
		VirtualPath: virtualPath,
		IsDir:       info.IsDir(),
		Size:        sizeOf(parent, name, info),
		DeletedAt:   now.UTC(),
		Replaced:    replaced,
	}
	meta, err := json.Marshal(item)
	if err != nil {
		return TrashItem{}, err
	}
	if err := t.root.MkdirAll(base, 0o700); err != nil {
		return TrashItem{}, err
	}
	dir := path.Join(base, item.ID)
	if err := t.root.Mkdir(dir, 0o700); err != nil {
		return TrashItem{}, err
	}
	err = t.root.WriteFile(path.Join(dir, trashMetaName), meta, 0o600)
	if err == nil {
		err = t.withEntry(dir, func(entry *os.Root) error {
			return renameBetween(parent, name, entry, trashItemName)
		})
	}
	if err != nil {
		return TrashItem{}, errors.Join(err, t.root.RemoveAll(dir))
	}
	return item, nil
}

// withEntry gives fn the open folder of an item.
func (t *Trash) withEntry(dir string, fn func(*os.Root) error) error {
	entry, err := t.root.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer entry.Close()
	return fn(entry)
}

// sizeOf is informative: an unreadable subfolder must not prevent a deletion.
func sizeOf(parent *os.Root, name string, info os.FileInfo) int64 {
	if !info.IsDir() {
		return info.Size()
	}
	var total int64
	_ = fs.WalkDir(parent.FS(), name, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil //nolint:nilerr // keep counting what can be read
		}
		if fi, err := d.Info(); err == nil && fi.Mode().IsRegular() {
			total += fi.Size()
		}
		return nil
	})
	return total
}

func (t *Trash) readDir(name string) ([]fs.DirEntry, error) {
	entries, err := fs.ReadDir(t.root.FS(), name)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return entries, err
}

func (t *Trash) read(dir string) (TrashItem, error) {
	data, err := t.root.ReadFile(path.Join(dir, trashMetaName))
	if err != nil {
		return TrashItem{}, err
	}
	var item TrashItem
	if err := json.Unmarshal(data, &item); err != nil {
		return TrashItem{}, err
	}
	if _, err := t.root.Lstat(path.Join(dir, trashItemName)); err != nil {
		return TrashItem{}, err
	}
	item.ID = path.Base(dir) // the folder is the truth, not the record
	return item, nil
}

// List returns what the user can restore, most recent first.
func (t *Trash) List(username string) ([]TrashItem, error) {
	base, err := userTrashDir(username)
	if err != nil {
		return nil, err
	}
	entries, err := t.readDir(base)
	if err != nil {
		return nil, err
	}
	items := make([]TrashItem, 0, len(entries))
	for _, e := range entries {
		item, err := t.read(path.Join(base, e.Name()))
		if err != nil {
			continue // unreadable entries are left for the purge
		}
		items = append(items, item)
	}
	slices.SortFunc(items, func(a, b TrashItem) int { return b.DeletedAt.Compare(a.DeletedAt) })
	return items, nil
}

// Get returns one item of the user.
func (t *Trash) Get(username, id string) (TrashItem, error) {
	dir, err := t.entry(username, id)
	if err != nil {
		return TrashItem{}, err
	}
	return t.read(dir)
}

// Restore moves an item to an open folder, as name. It never overwrites: if
// something is there, it returns os.ErrExist.
func (t *Trash) Restore(username, id string, parent *os.Root, name string) error {
	dir, err := t.entry(username, id)
	if err != nil {
		return err
	}
	if _, err := t.read(dir); err != nil {
		return err
	}
	if !validEntryName(name) {
		return fmt.Errorf("invalid name %q: %w", name, os.ErrInvalid)
	}
	if err := t.checkParent(parent); err != nil {
		return err
	}
	err = t.withEntry(dir, func(entry *os.Root) error {
		return renameNoReplace(entry, trashItemName, parent, name)
	})
	if err != nil {
		return err
	}
	return t.root.RemoveAll(dir)
}

// Delete removes an item for good.
func (t *Trash) Delete(username, id string) error {
	dir, err := t.entry(username, id)
	if err != nil {
		return err
	}
	return t.root.RemoveAll(dir)
}

// Empty removes everything the user has in the trash.
func (t *Trash) Empty(username string) error {
	base, err := userTrashDir(username)
	if err != nil {
		return err
	}
	return t.root.RemoveAll(base)
}

type trashEntry struct {
	dir string
	at  time.Time
}

// entries returns the items of all users, oldest first. Without a readable
// record, the date is the one of the folder.
func (t *Trash) entries() ([]trashEntry, error) {
	users, err := t.readDir(TrashDirName)
	if err != nil {
		return nil, err
	}
	var all []trashEntry
	var errs []error
	for _, u := range users {
		base := path.Join(TrashDirName, u.Name())
		items, err := t.readDir(base)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, e := range items {
			entry := trashEntry{dir: path.Join(base, e.Name())}
			if item, err := t.read(entry.dir); err == nil {
				entry.at = item.DeletedAt
			} else if fi, err := t.root.Lstat(entry.dir); err == nil {
				entry.at = fi.ModTime()
			} else {
				errs = append(errs, err)
				continue
			}
			all = append(all, entry)
		}
	}
	slices.SortFunc(all, func(a, b trashEntry) int { return a.at.Compare(b.at) })
	return all, errors.Join(errs...)
}

func (t *Trash) purge(keep func(trashEntry) bool) (int, error) {
	all, err := t.entries()
	errs := []error{err}
	removed := 0
	for _, e := range all {
		if keep(e) {
			break // oldest first: the next ones are kept as well
		}
		if err := t.root.RemoveAll(e.dir); err != nil {
			errs = append(errs, err)
			continue
		}
		removed++
	}
	return removed, errors.Join(errs...)
}

// PurgeOlderThan removes for good what was deleted before limit.
func (t *Trash) PurgeOlderThan(limit time.Time) (int, error) {
	return t.purge(func(e trashEntry) bool { return !e.at.Before(limit) })
}

// PurgeWhile removes the oldest items while needed returns true.
func (t *Trash) PurgeWhile(needed func() bool) (int, error) {
	return t.purge(func(trashEntry) bool { return !needed() })
}
