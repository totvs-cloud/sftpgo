// Copyright (C) 2019 Nicola Murino
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published
// by the Free Software Foundation, version 3.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program. If not, see <https://www.gnu.org/licenses/>.

package httpd

import (
	"errors"
	"io"
	"net/http"
	"os"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/drakkan/sftpgo/v2/internal/common"
	"github.com/drakkan/sftpgo/v2/internal/dataprovider"
	"github.com/drakkan/sftpgo/v2/internal/logger"
	"github.com/drakkan/sftpgo/v2/internal/util"
	"github.com/drakkan/sftpgo/v2/internal/vfs"
)

// Connection details for a HTTP connection used to inteact with an SFTPGo filesystem
type Connection struct {
	*common.BaseConnection
	request *http.Request
	// rcMu protects rc: a request handler removes the connection before returning
	rcMu sync.Mutex
	rc   *http.ResponseController
}

func newConnection(conn *common.BaseConnection, w http.ResponseWriter, r *http.Request) *Connection {
	rc := http.NewResponseController(w)
	responseControllerDeadlines(rc, time.Time{}, time.Time{})
	return &Connection{
		BaseConnection: conn,
		request:        r,
		rc:             rc,
	}
}

// GetClientVersion returns the connected client's version.
func (c *Connection) GetClientVersion() string {
	if c.request != nil {
		return c.request.UserAgent()
	}
	return ""
}

// GetLocalAddress returns local connection address
func (c *Connection) GetLocalAddress() string {
	return util.GetHTTPLocalAddress(c.request)
}

// GetRemoteAddress returns the connected client's address
func (c *Connection) GetRemoteAddress() string {
	if c.request != nil {
		return c.request.RemoteAddr
	}
	return ""
}

// Disconnect closes the active transfer
func (c *Connection) Disconnect() (err error) {
	c.rcMu.Lock()
	if c.rc != nil {
		responseControllerDeadlines(c.rc, time.Now().Add(5*time.Second), time.Now().Add(5*time.Second))
	}
	c.rcMu.Unlock()
	return c.SignalTransfersAbort()
}

// GetCommand returns the request method
func (c *Connection) GetCommand() string {
	if c.request != nil {
		return strings.ToUpper(c.request.Method)
	}
	return ""
}

// CloseFS releases the response controller, that cannot be used once the
// request handler returns, and closes the filesystem
func (c *Connection) CloseFS() error {
	c.rcMu.Lock()
	c.rc = nil
	c.rcMu.Unlock()
	return c.BaseConnection.CloseFS()
}

// Stat returns a FileInfo describing the named file/directory, or an error,
// if any happens
func (c *Connection) Stat(name string, mode int) (os.FileInfo, error) {
	c.UpdateLastActivity()

	if !c.User.HasPerm(dataprovider.PermListItems, path.Dir(name)) {
		return nil, c.GetPermissionDeniedError()
	}

	fi, err := c.DoStat(name, mode, true)
	if err != nil {
		return nil, err
	}
	return fi, err
}

// ReadDir returns a list of directory entries
func (c *Connection) ReadDir(name string) (vfs.DirLister, error) {
	c.UpdateLastActivity()

	return c.ListDir(name)
}

func (c *Connection) getFileReader(name string, offset int64, method string) (*httpdFile, error) {
	c.UpdateLastActivity()

	if err := common.Connections.IsNewTransferAllowed(c.BaseConnection); err != nil {
		c.Log(logger.LevelInfo, "denying file read due to transfer count limits")
		return nil, util.NewI18nError(c.GetPermissionDeniedError(), util.I18nError403Message)
	}

	transferQuota := c.GetTransferQuota()
	if !transferQuota.HasDownloadSpace() {
		c.Log(logger.LevelInfo, "denying file read due to quota limits")
		return nil, util.NewI18nError(c.GetReadQuotaExceededError(), util.I18nErrorQuotaRead)
	}

	if !c.User.HasPerm(dataprovider.PermDownload, path.Dir(name)) {
		return nil, util.NewI18nError(c.GetPermissionDeniedError(), util.I18nError403Message)
	}

	if ok, policy := c.User.IsFileAllowed(name); !ok {
		c.Log(logger.LevelWarn, "reading file %q is not allowed", name)
		return nil, util.NewI18nError(c.GetErrorForDeniedFile(policy), util.I18nError403Message)
	}

	fs, p, err := c.GetFsAndResolvedPath(name)
	if err != nil {
		return nil, err
	}

	if method != http.MethodHead {
		if _, err := common.ExecutePreAction(c.BaseConnection, common.OperationPreDownload, p, name, 0, 0); err != nil {
			c.Log(logger.LevelDebug, "download for file %q denied by pre action: %v", name, err)
			return nil, util.NewI18nError(c.GetPermissionDeniedError(), util.I18nError403Message)
		}
	}

	file, r, cancelFn, err := fs.Open(p, offset)
	if err != nil {
		c.Log(logger.LevelError, "could not open file %q for reading: %+v", p, err)
		return nil, c.GetFsError(fs, err)
	}

	baseTransfer := common.NewBaseTransfer(file, c.BaseConnection, cancelFn, p, p, name, common.TransferDownload,
		0, 0, 0, 0, false, fs, transferQuota)
	return newHTTPDFile(baseTransfer, nil, r), nil
}

func (c *Connection) getFileWriter(name string, incomingSize int64) (io.WriteCloser, error) {
	c.UpdateLastActivity()

	if ok, _ := c.User.IsFileAllowed(name); !ok {
		c.Log(logger.LevelWarn, "writing file %q is not allowed", name)
		return nil, c.GetPermissionDeniedError()
	}

	fs, p, err := c.GetFsAndResolvedPath(name)
	if err != nil {
		return nil, err
	}
	filePath := p
	if common.Config.IsAtomicUploadEnabled() && fs.IsAtomicUploadSupported() {
		filePath = fs.GetAtomicUploadPath(p)
	}

	stat, statErr := fs.Lstat(p)
	if (statErr == nil && stat.Mode()&os.ModeSymlink != 0) || fs.IsNotExist(statErr) {
		if !c.User.HasPerm(dataprovider.PermUpload, path.Dir(name)) {
			return nil, c.GetPermissionDeniedError()
		}
		return c.handleUploadFile(fs, p, filePath, name, true, 0, incomingSize)
	}

	if statErr != nil {
		c.Log(logger.LevelError, "error performing file stat %q: %+v", p, statErr)
		return nil, c.GetFsError(fs, statErr)
	}

	// This happen if we upload a file that has the same name of an existing directory
	if stat.IsDir() {
		c.Log(logger.LevelError, "attempted to open a directory for writing to: %q", p)
		return nil, c.GetOpUnsupportedError()
	}

	if !c.User.HasPerm(dataprovider.PermOverwrite, path.Dir(name)) {
		return nil, c.GetPermissionDeniedError()
	}

	if filePath == p && c.KeepsReplaced(stat, name) {
		// Without the credit of the old file, which stays in the disk. If only
		// the credit makes it fit, it is overwritten in place as always.
		if _, err := common.CheckDiskCapacity(fs, p, incomingSize, 0); err == nil {
			return c.replaceKeepingOld(fs, p, name, stat, incomingSize)
		}
	}
	return c.handleUploadFile(fs, p, filePath, name, false, stat.Size(), incomingSize)
}

// replaceKeepingOld sends the existing file to the trash and uploads a new one
// in its place, with the same mode.
func (c *Connection) replaceKeepingOld(fs vfs.Fs, p, name string, old os.FileInfo, incomingSize int64) (io.WriteCloser, error) {
	putBack, err := c.MoveReplacedToTrash(name)
	if err != nil {
		return nil, err
	}
	w, err := c.handleUploadFile(fs, p, p, name, true, 0, incomingSize)
	if err != nil {
		putBack()
		return nil, err
	}
	if err := fs.Chmod(p, old.Mode().Perm()); err != nil {
		c.Log(logger.LevelWarn, "unable to keep the mode of the replaced file %q: %v", p, err)
	}
	return w, nil
}

// incomingSize is the size of the data about to be written, independent of
// fileSize (which is the pre-existing file's size, used for quota bytes
// bookkeeping on overwrite). incomingSize <= 0 means unknown (chunked
// transfer-encoding): common.CheckDiskCapacity can then only enforce the
// margin floor upfront, and the physical limit is instead applied to
// maxWriteSize via common.CapWriteSizeToDisk, which BaseTransfer.CheckWrite
// enforces mid-transfer. An unknown Content-Length is therefore not a way
// around the guard.
func (c *Connection) handleUploadFile(fs vfs.Fs, resolvedPath, filePath, requestPath string, isNewFile bool, fileSize int64, incomingSize int64) (io.WriteCloser, error) {
	if err := common.Connections.IsNewTransferAllowed(c.BaseConnection); err != nil {
		c.Log(logger.LevelInfo, "denying file write due to transfer count limits")
		return nil, util.NewI18nError(c.GetPermissionDeniedError(), util.I18nError403Message)
	}
	diskQuota, transferQuota := c.HasSpace(isNewFile, false, requestPath)
	if !diskQuota.HasSpace || !transferQuota.HasUploadSpace() {
		c.Log(logger.LevelInfo, "denying file write due to quota limits")
		return nil, common.ErrQuotaExceeded
	}
	// Overwrite in place releases the old file's bytes before the new ones are
	// written: fs.Create below passes O_TRUNC on the same path, so those bytes
	// are part of this upload's budget. With atomic uploads (SFTPGo >= 2.8.0)
	// the upload goes to a separate temporary file and the existing one stays
	// on disk, unchanged, until the upload completes: both contents coexist
	// and nothing is released upfront.
	freedBytes := int64(0)
	if !isNewFile && filePath == resolvedPath {
		freedBytes = fileSize
	}
	diskBudget, err := common.CheckDiskCapacity(fs, resolvedPath, incomingSize, freedBytes)
	if err != nil {
		c.Log(logger.LevelInfo, "denying file write due to physical disk capacity, path %q, incoming size %d: %v",
			requestPath, incomingSize, err)
		return nil, err
	}
	_, err = common.ExecutePreAction(c.BaseConnection, common.OperationPreUpload, resolvedPath, requestPath, fileSize, os.O_TRUNC)
	if err != nil {
		c.Log(logger.LevelDebug, "upload for file %q denied by pre action: %v", requestPath, err)
		return nil, c.GetPermissionDeniedError()
	}

	maxWriteSize, _ := c.GetMaxWriteSize(diskQuota, false, fileSize, fs.IsUploadResumeSupported())

	file, w, cancelFn, err := fs.Create(filePath, c.UploadFlags(fs, filePath, isNewFile), c.GetCreateChecks(requestPath, isNewFile, false))
	if err != nil {
		c.Log(logger.LevelError, "error opening existing file, source: %q, err: %+v", filePath, err)
		return nil, c.GetFsError(fs, err)
	}

	initialSize := int64(0)
	truncatedSize := int64(0) // bytes truncated and not included in quota
	if !isNewFile && filePath == resolvedPath {
		if vfs.HasTruncateSupport(fs) {
			vfolder, err := c.User.GetVirtualFolderForPath(path.Dir(requestPath))
			if err == nil {
				dataprovider.UpdateUserFolderQuota(&vfolder, &c.User, 0, -fileSize, false)
			} else {
				_ = dataprovider.UpdateUserQuota(&c.User, 0, -fileSize, false)
			}
		} else {
			initialSize = fileSize
			truncatedSize = fileSize
		}
	} else if !isNewFile {
		truncatedSize = fileSize
	}

	vfs.SetPathPermissions(fs, filePath, c.User.GetUID(), c.User.GetGID())

	// Applied last, after every logical adjustment above (including the
	// maxWriteSize += fileSize truncate credit), so nothing can inflate the
	// transfer past what the volume can physically take. This is what stops
	// a chunked upload with no Content-Length: CheckDiskCapacity above saw
	// incomingSize 0 and could only check the margin floor.
	maxWriteSize = common.CapWriteSizeToDisk(maxWriteSize, diskBudget)

	baseTransfer := common.NewBaseTransfer(file, c.BaseConnection, cancelFn, resolvedPath, filePath, requestPath,
		common.TransferUpload, 0, initialSize, maxWriteSize, truncatedSize, isNewFile, fs, transferQuota)
	if !isNewFile && filePath != resolvedPath {
		baseTransfer.SetFreshTemp()
	}
	return newHTTPDFile(baseTransfer, w, nil), nil
}

func newThrottledReader(r io.ReadCloser, limit int64, conn *Connection) *throttledReader {
	t := &throttledReader{
		id:    conn.GetTransferID(),
		limit: limit,
		r:     r,
		start: time.Now(),
		conn:  conn,
	}
	t.bytesRead.Store(0)
	t.abortTransfer.Store(false)
	conn.AddTransfer(t)
	return t
}

func parseUploadMultipartForm(w http.ResponseWriter, r *http.Request, connection *Connection,
	parentDir string, transferQuota dataprovider.TransferQuota,
) error {
	if !connection.User.HasAnyPerm([]string{dataprovider.PermUpload, dataprovider.PermOverwrite}, parentDir) {
		return connection.GetPermissionDeniedError()
	}
	if limit := getUploadBodyLimit(transferQuota); limit > 0 {
		r.Body = http.MaxBytesReader(w, r.Body, limit)
	}
	t := newThrottledReader(r.Body, connection.User.UploadBandwidth, connection)
	defer connection.RemoveTransfer(t)

	r.Body = t
	err := r.ParseMultipartForm(maxMultipartMem)
	if err != nil && r.MultipartForm != nil {
		_ = r.MultipartForm.RemoveAll()
	}
	return err
}

func getUploadParseErrorStatus(err error) int {
	var maxBytesErr *http.MaxBytesError
	if errors.As(err, &maxBytesErr) {
		return http.StatusRequestEntityTooLarge
	}
	if errors.Is(err, os.ErrPermission) {
		return http.StatusForbidden
	}
	return http.StatusBadRequest
}

// getUploadBodyLimit returns the maximum size allowed for a multipart upload
// body based on the remaining data transfer quota, 0 means no limit
func getUploadBodyLimit(transferQuota dataprovider.TransferQuota) int64 {
	if transferQuota.TotalSize <= 0 && transferQuota.ULSize <= 0 {
		return 0
	}
	allowed := transferQuota.AllowedTotalSize
	if transferQuota.TotalSize <= 0 || (transferQuota.ULSize > 0 && transferQuota.AllowedULSize < allowed) {
		allowed = transferQuota.AllowedULSize
	}
	return max(allowed, 0) + maxMultipartOverhead
}

type throttledReader struct {
	bytesRead     atomic.Int64
	id            int64
	limit         int64
	r             io.ReadCloser
	abortTransfer atomic.Bool
	start         time.Time
	conn          *Connection
	mu            sync.Mutex
	errAbort      error
}

func (t *throttledReader) GetID() int64 {
	return t.id
}

func (t *throttledReader) GetType() int {
	return common.TransferUpload
}

func (t *throttledReader) GetSize() int64 {
	return t.bytesRead.Load()
}

func (t *throttledReader) GetDownloadedSize() int64 {
	return 0
}

func (t *throttledReader) GetUploadedSize() int64 {
	return t.bytesRead.Load()
}

func (t *throttledReader) GetVirtualPath() string {
	return "**reading request body**"
}

func (t *throttledReader) GetStartTime() time.Time {
	return t.start
}

func (t *throttledReader) GetAbortError() error {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.errAbort != nil {
		return t.errAbort
	}
	return common.ErrTransferAborted
}

func (t *throttledReader) SignalClose(err error) {
	t.mu.Lock()
	t.errAbort = err
	t.mu.Unlock()
	t.abortTransfer.Store(true)
}

func (t *throttledReader) GetTruncatedSize() int64 {
	return 0
}

func (t *throttledReader) HasSizeLimit() bool {
	return false
}

func (t *throttledReader) Truncate(_ string, _ int64) (int64, error) {
	return 0, vfs.ErrVfsUnsupported
}

func (t *throttledReader) GetRealFsPath(_ string) string {
	return ""
}

func (t *throttledReader) GetFsPath() string {
	return ""
}

func (t *throttledReader) SetTimes(_ string, _ time.Time, _ time.Time) bool {
	return false
}

func (t *throttledReader) Read(p []byte) (n int, err error) {
	if t.abortTransfer.Load() {
		return 0, t.GetAbortError()
	}

	t.conn.UpdateLastActivity()
	n, err = t.r.Read(p)
	if t.limit > 0 {
		t.bytesRead.Add(int64(n))
		trasferredBytes := t.bytesRead.Load()
		elapsed := time.Since(t.start).Nanoseconds() / 1000000
		wantedElapsed := 1000 * (trasferredBytes / 1024) / t.limit
		if wantedElapsed > elapsed {
			toSleep := time.Duration(wantedElapsed - elapsed)
			time.Sleep(toSleep * time.Millisecond)
		}
	}
	return
}

func (t *throttledReader) Close() error {
	return t.r.Close()
}
