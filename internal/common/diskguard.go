package common

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"

	"github.com/pkg/sftp"

	"github.com/drakkan/sftpgo/v2/internal/logger"
	"github.com/drakkan/sftpgo/v2/internal/util"
	"github.com/drakkan/sftpgo/v2/internal/vfs"
)

const (
	envUploadDiskMarginKey  = "TCLOUD_UPLOAD_DISK_MARGIN_BYTES"
	defaultMarginFloorBytes = 256 * 1024 * 1024
	// minEnforcedWriteBudget is what CapWriteSizeToDisk returns when the
	// physical budget is known and already exhausted. It is deliberately 1
	// and not 0: see the warning on CapWriteSizeToDisk.
	minEnforcedWriteBudget = 1
)

// ErrDiskCapacityExceeded wraps ErrQuotaExceeded so status-code switches that
// already key off errors.Is(err, ErrQuotaExceeded) (in httpd/api_utils.go,
// and the SFTP/WebDAV protocol error mappers) keep working unchanged, while
// still being distinguishable in logs from a logical per-user quota
// rejection.
var ErrDiskCapacityExceeded = fmt.Errorf("%w: insufficient physical disk space", ErrQuotaExceeded)

// DiskBudget is how many bytes one upload may still physically write, derived
// from a single statfs snapshot.
//
// It exists so the upfront rejection (EvaluateDiskCapacity) and the
// write-time cap (CapWriteSizeToDisk) consume the *same* number: the two run
// at different points of the same handler, and if each recomputed the
// arithmetic they would eventually disagree -- allowing an upload upfront and
// then capping it at something else, or vice versa.
type DiskBudget struct {
	// Bytes is free space minus the reserved margin, plus any bytes this
	// upload itself releases before writing (see the freedBytes argument).
	// It is signed and MAY be zero or negative: a volume can already be at
	// or past the margin. Never coerce that to "unlimited" -- see
	// CapWriteSizeToDisk.
	Bytes int64
	// Margin is the reserved headroom that went into Bytes, kept so
	// rejection messages can quote the actual figures.
	Margin int64
	// Known is false when the backend has no real disk accounting
	// (S3/GCS/Azure/HTTP return vfs.ErrStorageSizeUnavailable) or statfs
	// failed outright. Bytes is meaningless then and every consumer must
	// fail open -- allow the upload, do not cap it. The zero value of
	// DiskBudget is therefore the safe "I don't know" value.
	Known bool
}

// AvailableSpace is the free space a NON-ROOT process may actually write:
// f_bavail * f_frsize.
//
// It exists because sftp.StatVFS.FreeSpace() is f_bfree * f_frsize, and
// f_bfree includes the blocks the filesystem reserves for uid 0 (ext4
// defaults to 5% of the volume, and most CSI drivers format PersistentVolumes
// as ext4 with that default). SFTPGo runs as uid 1000 (see the Dockerfile),
// so those blocks are unreachable: sizing an upload against FreeSpace() would
// authorise up to ~5% of the volume that the process then cannot write,
// letting the transfer die with ENOSPC mid-flight -- exactly the failure the
// guard exists to prevent, and worst when the volume is nearly full, which is
// precisely when the guard matters.
//
// Using f_bavail is never the wrong choice: on a filesystem with no reserve
// (xfs, tmpfs, ext4 formatted with -m 0) f_bavail == f_bfree and this is
// identical to FreeSpace().
//
// Every consumer of "free space" in this codebase must go through here: the
// upload guard (BudgetFromStatVFS) and the /web/client/disk-usage endpoint
// that feeds the WebClient pre-check. If only one of them switched, the
// client and the server would disagree about the budget and the client would
// become the more permissive of the two -- it would green-light an upload the
// server then kills mid-transfer.
func AvailableSpace(st *sftp.StatVFS) uint64 {
	return st.Frsize * st.Bavail
}

// HasPhysicalDiskAccounting reports whether fs is backed by a real local
// volume, i.e. whether its GetAvailableDiskSize is an actual statfs(2) of a
// mounted filesystem. Only *vfs.OsFs and *vfs.CryptFs (which embeds *OsFs and
// inherits its statfs) qualify.
//
// This gate is NOT redundant with the error check in DiskWriteBudget. The
// object-store backends (S3/GCS/Azure) return vfs.ErrStorageSizeUnavailable
// and are therefore already handled by the error path -- but *vfs.SFTPFs and
// *vfs.HTTPFs return a statvfs that SUCCEEDS while being entirely synthetic:
// for sftpfs the remote SFTPGo builds it from the user's logical QUOTA
// (internal/sftpd/handler.go, getStatVFSFromQuotaResult), inventing an 8TB
// pseudo-volume when no quota is set.
//
// Feeding that through the physical guard is wrong twice over. The numbers do
// not describe a volume, so the margin is meaningless; and worse, a user
// whose quota is smaller than the 256MiB margin floor gets a NEGATIVE budget
// and can no longer upload anything at all, over any protocol. That was a
// live regression caught by TestSCPBasicHandling, whose sftpfs user has a
// quota of a few MiB: every upload was refused with "insufficient physical
// disk space".
//
// Non-local backends therefore fail open here, which is the posture the
// design already specifies for storage without real disk accounting -- their
// logical quota is enforced by SFTPGo's own quota checks, which are untouched
// by this guard.
func HasPhysicalDiskAccounting(fs vfs.Fs) bool {
	switch fs.(type) {
	case *vfs.OsFs, *vfs.CryptFs:
		return true
	default:
		return false
	}
}

// ComputeMargin returns the bytes to keep free on the volume: an operator
// override via TCLOUD_UPLOAD_DISK_MARGIN_BYTES (positive int64, bytes) wins;
// otherwise max(1% of capacityBytes, 256MiB). Shared by the disk-usage
// endpoint (internal/httpd) and the upload capacity guard (internal/httpd,
// internal/sftpd, internal/webdavd) so all of them agree on the same number.
func ComputeMargin(capacityBytes int64) int64 {
	if raw := os.Getenv(envUploadDiskMarginKey); raw != "" {
		if v, err := strconv.ParseInt(raw, 10, 64); err == nil && v > 0 {
			return v
		}
	}
	margin := capacityBytes / 100
	if margin < defaultMarginFloorBytes {
		return defaultMarginFloorBytes
	}
	return margin
}

// BudgetFromStatVFS turns a statvfs snapshot into a write budget. This is the
// single place the arithmetic lives; everything else in this file (and every
// protocol handler) consumes DiskBudget rather than recomputing it.
//
// freedBytes is what the upload itself releases *before* writing its first
// byte -- the size of an existing file that is about to be truncated in
// place. Crediting it is not an optimisation, it is correctness: replacing a
// 5GiB file with another 5GiB file needs no new space at all, and without the
// credit the guard rejects an upload that would have succeeded.
//
// Callers must pass 0 whenever the old bytes are NOT released first, i.e.
// whenever the old content and the new content coexist on disk at any point
// (a brand-new file has nothing to free; an upload resume appends instead of
// truncating). See the per-handler comments injected by
// upload-size-guard*.patch for the reasoning applied at each call site.
func BudgetFromStatVFS(st *sftp.StatVFS, freedBytes int64) DiskBudget {
	margin := ComputeMargin(int64(st.TotalSpace()))
	return DiskBudget{
		// AvailableSpace, not st.FreeSpace(): f_bavail, not f_bfree. See
		// AvailableSpace and TestBudgetFromStatVFSUsesBavailNotBfree.
		Bytes:  int64(AvailableSpace(st)) - margin + freedBytes,
		Margin: margin,
		Known:  true,
	}
}

// EvaluateDiskCapacity is the upfront decision: given a budget and the size
// of the data about to arrive, should this upload be refused before it starts?
//
// incomingSize <= 0 means unknown -- SFTP's SSH_FXP_OPEN carries no size at
// all, and HTTP/WebDAV clients can use chunked transfer-encoding. There is
// nothing to compare against in that case, so the only thing that can be
// enforced here is "is there any room left at all". Uploads of unknown size
// are NOT unguarded, though: the handler caps the transfer at budget.Bytes
// via CapWriteSizeToDisk, and BaseTransfer.CheckWrite aborts it mid-write
// once that is exceeded. Do not "strengthen" this branch into rejecting
// unknown-size uploads outright -- that would break every SFTP upload.
func EvaluateDiskCapacity(budget DiskBudget, incomingSize int64) error {
	if !budget.Known {
		return nil // no physical accounting on this backend: fail open
	}
	if incomingSize > 0 {
		if incomingSize > budget.Bytes {
			return diskCapacityError("upload of %s exceeds available space %s",
				util.ByteCountIEC(incomingSize), util.ByteCountIEC(budget.Bytes))
		}
		return nil
	}
	if budget.Bytes <= 0 {
		// budget.Bytes + Margin is the usable free space (statfs free plus
		// whatever this upload would free), which is what the operator
		// actually needs to see next to the margin it fell under.
		return diskCapacityError("free space %s is at or below the reserved margin %s",
			util.ByteCountIEC(budget.Bytes+budget.Margin), util.ByteCountIEC(budget.Margin))
	}
	return nil
}

// diskCapacityError builds a per-call error whose text states the actionable
// figures (requested vs. available, or free vs. margin) while still
// satisfying errors.Is against both ErrDiskCapacityExceeded (distinguishable
// in logs from a logical per-user quota rejection) and, transitively,
// ErrQuotaExceeded (drives the existing HTTP 413 / SFTP-WebDAV status-code
// mapping in httpd/api_utils.go and connection.go's IsQuotaExceededError).
// Wrapping ErrDiskCapacityExceeded with %w preserves both.
//
// Note there is deliberately no util.NewI18nError wrapper here. An earlier
// revision attached the i18n key "general.err_disk_capacity" to these errors,
// but no locale ever defined it and the upload API (sendAPIResponse)
// serializes err.Error() verbatim without ever rendering I18nError.Message --
// so the key was inert. The user-facing pt-BR wording lives in the WebClient
// overlay (tcloud.disk.* in branding/locales/pt/translation.json); what
// crosses this boundary is a number-rich English diagnostic for API, SFTP and
// WebDAV clients. Do not re-add an i18n key here without also proving it is
// rendered somewhere.
func diskCapacityError(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrDiskCapacityExceeded}, args...)...)
}

// DiskWriteBudget statfs's the filesystem that will hold resolvedPath and
// returns the resulting budget, with Known=false (fail open) on any error.
//
// resolvedPath is the *file's* resolved (real, OS) path -- not a directory,
// despite what "path" suggests. statfs(2) requires an existing path, and for
// a brand-new upload resolvedPath itself does not exist yet (it's about to be
// created): calling GetAvailableDiskSize(resolvedPath) directly returns
// ENOENT, which the fail-open branch below then (mis)treats as "storage
// backend without real disk accounting" and lets the upload through
// unchecked -- the exact bug this function must not regress to. So this
// always statfs's the *parent* directory of resolvedPath instead: the parent
// is guaranteed to exist (the caller could not have gotten this far
// otherwise) and is guaranteed to be on the same filesystem/mount as the file
// being written, including the atomic-upload temp path. Do NOT "simplify"
// this back to passing resolvedPath straight through -- see
// TestCheckDiskCapacityStatsParentDir.
// This function does NOT decide whether the guard applies to fs at all --
// that gate lives in CheckDiskCapacity, the entry point every handler uses.
// Keeping it out of here is deliberate: it leaves this function drivable by a
// vfs.Fs test double, which is what pins the parent-dir behaviour above (see
// TestDiskWriteBudgetStatsParentDir).
func DiskWriteBudget(fs vfs.Fs, resolvedPath string, freedBytes int64) DiskBudget {
	st, err := fs.GetAvailableDiskSize(filepath.Dir(resolvedPath))
	if err != nil {
		return DiskBudget{} // Known=false: statfs failed
	}
	return BudgetFromStatVFS(st, freedBytes)
}

// CheckDiskCapacity is the upload-path entry point, called from httpd's
// handleUploadFile, sftpd's handleSFTPUploadToNewFile/ExistingFile, sftpd's
// scp handleUploadFile and webdavd's handleUploadToNewFile/ExistingFile.
//
// It both rejects hopeless uploads upfront AND returns the budget the caller
// must feed to CapWriteSizeToDisk just before common.NewBaseTransfer. Getting
// the budget back from the same call is the point: one statfs, one number,
// no way for the upfront check and the write-time cap to drift apart.
func CheckDiskCapacity(fs vfs.Fs, resolvedPath string, incomingSize, freedBytes int64) (DiskBudget, error) {
	// Backends whose statvfs is not a real statfs(2) are out of scope: their
	// numbers describe a logical quota, not a volume, and applying the margin
	// to them locks small-quota users out of uploading entirely. Note this
	// cannot be folded into the error check inside DiskWriteBudget -- sftpfs
	// and httpfs return a statvfs that succeeds. See
	// HasPhysicalDiskAccounting.
	if !HasPhysicalDiskAccounting(fs) {
		return DiskBudget{}, nil // Known=false: fail open
	}
	budget := DiskWriteBudget(fs, resolvedPath, freedBytes)
	return budget, EvaluateDiskCapacity(budget, incomingSize)
}

// CapWriteSizeToDisk clamps an upload's write limit to what the volume can
// actually take, and is what gives the guard teeth for uploads whose size is
// unknown upfront (all of SFTP, and any chunked HTTP/WebDAV request).
//
// The returned value goes into common.NewBaseTransfer's maxWriteSize, which
// BaseTransfer.CheckWrite enforces on the write path of every protocol
// (httpd/file.go, sftpd/transfer.go, webdavd/file.go, ftpd/transfer.go):
// once BytesReceived exceeds it the transfer is aborted with the connection's
// quota-exceeded error, reusing the existing cleanup/partial-file handling.
//
// maxWriteSize is the *logical* limit from BaseConnection.GetMaxWriteSize
// (remaining user quota / MaxUploadFileSize), where 0 means "no logical
// limit". The result is the min of the two limits under that convention.
//
// !! The trap !!
// CheckWrite reads `MaxWriteSize > 0` as "a limit exists", so a
// non-positive value means UNLIMITED, not "nothing may be written". Assigning
// an exhausted budget (0 or negative -- a volume can legitimately be past the
// margin) straight into maxWriteSize would therefore silently switch
// enforcement OFF at exactly the moment it matters most, and the upload would
// succeed, which reads as "working" in a casual test. So an exhausted known
// budget is clamped to minEnforcedWriteBudget (1 byte) instead: CheckWrite
// then kills the transfer on its first write. In practice
// EvaluateDiskCapacity has already refused such uploads; this is the
// belt-and-braces for any future caller that skips the upfront check.
func CapWriteSizeToDisk(maxWriteSize int64, budget DiskBudget) int64 {
	if !budget.Known {
		return maxWriteSize // no physical accounting: leave the logical limit alone
	}
	physical := budget.Bytes
	if physical <= 0 {
		physical = minEnforcedWriteBudget
	}
	if maxWriteSize <= 0 || physical < maxWriteSize {
		return physical
	}
	return maxWriteSize
}

// checkCopyDiskCapacity refuses a copy the target volume cannot take. It is
// called twice for a directory: by Copy with the whole tree, so that a tree
// that does not fit leaves nothing behind, and by copyFile with each file,
// because other writers consume the same volume while the copy runs.
//
// The source size is the logical one, as io.Copy writes holes as zeros. No
// bytes are credited for a file being overwritten: that makes a replacement
// stricter than strictly needed, never more permissive.
//
// A tree that cannot be fully measured is not refused here: a file rotated
// away during the walk is enough to fail it, and the copy itself skips missing
// entries. The per file check still applies.
func (c *BaseConnection) checkCopyDiskCapacity(virtualSourcePath, virtualTargetPath string, srcInfo os.FileInfo) error {
	dstFs, targetPath, err := c.GetFsAndResolvedPath(virtualTargetPath)
	if err != nil {
		return err
	}
	if !HasPhysicalDiskAccounting(dstFs) {
		return nil
	}
	size := srcInfo.Size()
	if srcInfo.IsDir() {
		srcFs, sourcePath, err := c.GetFsAndResolvedPath(virtualSourcePath)
		if err != nil {
			return err
		}
		if _, size, err = srcFs.GetDirSize(sourcePath); err != nil {
			c.Log(logger.LevelWarn, "unable to measure %q before copying it, checking each file instead: %v",
				virtualSourcePath, err)
			return nil
		}
	}
	if _, err := CheckDiskCapacity(dstFs, targetPath, size, 0); err != nil {
		c.Log(logger.LevelInfo, "denying copy due to physical disk capacity, %q => %q: %v",
			virtualSourcePath, virtualTargetPath, err)
		return err
	}
	return nil
}

// checkMoveDiskCapacity is the counterpart for a move between two local roots,
// that is between virtual folders or between one of them and the home
// directory. vfs.RenameAcrossRoots copies each file and removes it from the
// source before the next one, so the volume has to hold the largest file twice,
// not the whole tree. A tree that cannot be fully read is not refused, as for a
// copy: the move reports the proper error.
func (c *BaseConnection) checkMoveDiskCapacity(fsSrc, fsDst vfs.Fs, sourcePath, targetPath string, srcInfo os.FileInfo) error {
	if !HasPhysicalDiskAccounting(fsDst) {
		return nil
	}
	size := srcInfo.Size()
	if srcInfo.IsDir() {
		size = 0
		err := fsSrc.Walk(sourcePath, func(_ string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			if info.Mode().IsRegular() {
				size = max(size, info.Size())
			}
			return nil
		})
		if err != nil {
			c.Log(logger.LevelWarn, "unable to measure %q before moving it across roots: %v", sourcePath, err)
			return nil
		}
	}
	if _, err := CheckDiskCapacity(fsDst, targetPath, size, 0); err != nil {
		c.Log(logger.LevelInfo, "denying move across roots due to physical disk capacity, %q => %q: %v",
			sourcePath, targetPath, err)
		return err
	}
	return nil
}
