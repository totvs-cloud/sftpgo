package common

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"github.com/rs/xid"
	"github.com/sftpgo/sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/drakkan/sftpgo/v2/internal/dataprovider"
	"github.com/drakkan/sftpgo/v2/internal/vfs"
)

// statVFS10GiB builds a statvfs snapshot for a 10GiB volume with freeBytes
// free. margin for a 10GiB volume = max(1% = 100MiB, 256MiB floor) = 256MiB.
//
// Bfree and Bavail are set to the same value: this models a filesystem with
// no root reserve (tmpfs, xfs, ext4 -m 0), which keeps the arithmetic in the
// other tests readable. The case that actually distinguishes the two fields
// lives in TestBudgetFromStatVFSUsesBavailNotBfree.
func statVFS10GiB(freeBytes int64) *sftp.StatVFS {
	blocks := uint64(freeBytes / 4096)
	return &sftp.StatVFS{
		Frsize: 4096,
		Blocks: 2_621_440, // 10GiB
		Bfree:  blocks,
		Bavail: blocks,
	}
}

// TestBudgetFromStatVFSUsesBavailNotBfree guards the distinction that no
// other test in this file can see, because every other snapshot has
// Bfree == Bavail.
//
// A real ext4 volume (what most CSI drivers format a PersistentVolume as)
// reserves 5% of its blocks for uid 0. SFTPGo runs as uid 1000, so f_bfree
// overstates what the process can write by exactly that reserve. If the
// budget were derived from st.FreeSpace() (f_bfree) the guard would authorise
// uploads into the reserve and the transfer would die with ENOSPC mid-flight.
//
// This test also cannot be reproduced by the docker-compose tmpfs fixture
// used for the end-to-end runs: tmpfs has no reserve, so there Bfree ==
// Bavail and both implementations agree. Hence the unit test.
func TestBudgetFromStatVFSUsesBavailNotBfree(t *testing.T) {
	os.Unsetenv("TCLOUD_UPLOAD_DISK_MARGIN_BYTES")

	// 10GiB volume: 2GiB free in total, but 512MiB of that is the root
	// reserve, leaving 1536MiB reachable by a non-root process.
	st := &sftp.StatVFS{
		Frsize: 4096,
		Blocks: 2_621_440,                 // 10GiB
		Bfree:  uint64(2 * gib / 4096),    // 2GiB   (includes root reserve)
		Bavail: uint64(1536 * mib / 4096), // 1.5GiB (what uid 1000 can write)
	}

	b := BudgetFromStatVFS(st, 0)
	assert.True(t, b.Known)
	assert.Equal(t, 256*mib, b.Margin)
	// 1536MiB - 256MiB = 1280MiB. Using Bfree would have yielded 1792MiB.
	assert.Equal(t, 1280*mib, b.Bytes)

	// The 1536MiB..1792MiB band is where the two implementations disagree:
	// it fits under f_bfree and does not fit under f_bavail. It must be
	// refused.
	assert.Error(t, EvaluateDiskCapacity(b, 1400*mib))
	assert.NoError(t, EvaluateDiskCapacity(b, 1200*mib))
}

const (
	gib = int64(1024 * 1024 * 1024)
	mib = int64(1024 * 1024)
)

func TestComputeMargin(t *testing.T) {
	os.Unsetenv("TCLOUD_UPLOAD_DISK_MARGIN_BYTES")

	// 1% of 100GiB (107_374_182_400) = 1_073_741_824, above the 256MiB floor.
	assert.Equal(t, int64(1_073_741_824), ComputeMargin(107_374_182_400))

	// 1% of 1GiB (1_073_741_824) is below the floor -> floor wins.
	assert.Equal(t, int64(256*1024*1024), ComputeMargin(1_073_741_824))

	t.Setenv("TCLOUD_UPLOAD_DISK_MARGIN_BYTES", "1000")
	assert.Equal(t, int64(1000), ComputeMargin(107_374_182_400))

	t.Setenv("TCLOUD_UPLOAD_DISK_MARGIN_BYTES", "-5")
	assert.Equal(t, int64(256*1024*1024), ComputeMargin(1_073_741_824)) // invalid -> default rule

	t.Setenv("TCLOUD_UPLOAD_DISK_MARGIN_BYTES", "not-a-number")
	assert.Equal(t, int64(256*1024*1024), ComputeMargin(1_073_741_824)) // invalid -> default rule
}

// TestBudgetFromStatVFS pins the one piece of arithmetic the whole guard is
// built on: available - margin + freedBytes. Both the upfront rejection and
// the write-time cap consume the value produced here, so if this drifts they
// drift together (which is the point) -- but they can never disagree.
func TestBudgetFromStatVFS(t *testing.T) {
	os.Unsetenv("TCLOUD_UPLOAD_DISK_MARGIN_BYTES")

	// 10GiB volume, 2GiB free, margin 256MiB.
	b := BudgetFromStatVFS(statVFS10GiB(2*gib), 0)
	assert.True(t, b.Known)
	assert.Equal(t, 256*mib, b.Margin)
	assert.Equal(t, 2*gib-256*mib, b.Bytes)

	// Same volume, but the upload will truncate a 5GiB file in place first:
	// those bytes are part of the budget.
	b = BudgetFromStatVFS(statVFS10GiB(2*gib), 5*gib)
	assert.Equal(t, 2*gib-256*mib+5*gib, b.Bytes)

	// Volume already below the margin: the budget goes negative and must stay
	// negative (a zero budget must never be confused with "unlimited").
	b = BudgetFromStatVFS(statVFS10GiB(128*mib), 0)
	assert.Equal(t, 128*mib-256*mib, b.Bytes)
	assert.True(t, b.Known)
}

func TestEvaluateDiskCapacity(t *testing.T) {
	os.Unsetenv("TCLOUD_UPLOAD_DISK_MARGIN_BYTES")

	// capacity 10GiB, free 2GiB -> budget 1.75GiB.
	budget := BudgetFromStatVFS(statVFS10GiB(2*gib), 0)

	// fits: 1GiB < (2GiB - 256MiB)
	assert.NoError(t, EvaluateDiskCapacity(budget, 1*gib))

	// doesn't fit: 2GiB > (2GiB - 256MiB)
	assert.Error(t, EvaluateDiskCapacity(budget, 2*gib))

	// unknown size (0), budget positive: passes
	assert.NoError(t, EvaluateDiskCapacity(budget, 0))

	// free right at the margin: budget 0, rejects even with unknown size
	assert.Error(t, EvaluateDiskCapacity(BudgetFromStatVFS(statVFS10GiB(256*mib), 0), 0))

	// unknown budget (cloud backend / statfs error): fail open, always allowed
	assert.NoError(t, EvaluateDiskCapacity(DiskBudget{}, 500*gib))
	assert.NoError(t, EvaluateDiskCapacity(DiskBudget{}, 0))
}

// TestEvaluateDiskCapacityCreditsFreedBytes is the Gap C case: replacing a
// 5GiB file with another 5GiB file on a nearly full volume. Truncating the
// original in place frees its 5GiB *before* the first byte of the replacement
// is written, so the upload fits and must not be rejected. Without the credit
// the same upload is refused even though it would have succeeded.
func TestEvaluateDiskCapacityCreditsFreedBytes(t *testing.T) {
	os.Unsetenv("TCLOUD_UPLOAD_DISK_MARGIN_BYTES")

	// 10GiB volume with only 512MiB free; margin 256MiB -> 256MiB of usable
	// space if nothing is freed.
	st := statVFS10GiB(512 * mib)

	// Nothing freed (new file, or an atomic upload whose temp copy coexists
	// with the original): 5GiB cannot possibly fit.
	assert.Error(t, EvaluateDiskCapacity(BudgetFromStatVFS(st, 0), 5*gib))

	// The upload truncates a pre-existing 5GiB file in place: 5GiB + 256MiB
	// of budget, the replacement fits.
	assert.NoError(t, EvaluateDiskCapacity(BudgetFromStatVFS(st, 5*gib), 5*gib))

	// The credit is not a blank cheque: 6GiB still does not fit in
	// 5GiB + 256MiB.
	assert.Error(t, EvaluateDiskCapacity(BudgetFromStatVFS(st, 5*gib), 6*gib))
}

// TestEvaluateDiskCapacityErrorMessageKnownSize is a regression test for the
// bug where the known-size rejection told the caller nothing but "insufficient
// physical disk space" -- actionable to a human staring at a browser, useless
// to an API/SFTP/WebDAV client that needs the actual numbers to decide what to
// retry with. The message must state both the requested upload size and the
// space actually available (capacity minus margin), in IEC units, and the
// error must still satisfy errors.Is against both sentinels so status-code
// mapping (413) and log-level disambiguation keep working.
func TestEvaluateDiskCapacityErrorMessageKnownSize(t *testing.T) {
	os.Unsetenv("TCLOUD_UPLOAD_DISK_MARGIN_BYTES")

	// capacity 10GiB, free 2GiB. margin = 256MiB -> available = 2GiB - 256MiB = 1.75GiB.
	err := EvaluateDiskCapacity(BudgetFromStatVFS(statVFS10GiB(2*gib), 0), 2*gib) // 2GiB incoming, doesn't fit
	if assert.Error(t, err) {
		msg := err.Error()
		assert.Contains(t, msg, "2.0 GiB", "message must state the requested upload size")
		assert.Contains(t, msg, "1.8 GiB", "message must state the available space")
		assert.True(t, errors.Is(err, ErrDiskCapacityExceeded),
			"must still be identifiable as a disk-capacity rejection")
		assert.True(t, errors.Is(err, ErrQuotaExceeded),
			"must still map to HTTP 413 via the existing ErrQuotaExceeded status-code switch")
	}
}

// TestEvaluateDiskCapacityErrorMessageUnknownSize covers the SFTP/chunked path
// where incomingSize is unknown upfront: there's no upload size to report, so
// the message must instead state the free space and the reserved margin it
// fell at-or-below, and preserve the same dual error identity.
func TestEvaluateDiskCapacityErrorMessageUnknownSize(t *testing.T) {
	os.Unsetenv("TCLOUD_UPLOAD_DISK_MARGIN_BYTES")

	// 10GiB total, 256MiB free -- right at the margin.
	err := EvaluateDiskCapacity(BudgetFromStatVFS(statVFS10GiB(256*mib), 0), 0)
	if assert.Error(t, err) {
		msg := err.Error()
		assert.Contains(t, msg, "256.0 MiB", "message must state the free space and/or margin")
		assert.True(t, errors.Is(err, ErrDiskCapacityExceeded),
			"must still be identifiable as a disk-capacity rejection")
		assert.True(t, errors.Is(err, ErrQuotaExceeded),
			"must still map to HTTP 413 via the existing ErrQuotaExceeded status-code switch")
	}
}

// TestCapWriteSizeToDisk covers how the physical budget composes with the
// logical (quota / MaxUploadFileSize) limit that GetMaxWriteSize returns,
// where 0 means "no limit" on the logical side.
func TestCapWriteSizeToDisk(t *testing.T) {
	known := func(bytes int64) DiskBudget {
		return DiskBudget{Bytes: bytes, Margin: 256 * mib, Known: true}
	}

	// unlimited logical (0) + finite physical -> physical wins
	assert.Equal(t, 1*gib, CapWriteSizeToDisk(0, known(1*gib)))

	// finite logical smaller than physical -> logical wins
	assert.Equal(t, 100*mib, CapWriteSizeToDisk(100*mib, known(1*gib)))

	// finite logical larger than physical -> physical wins
	assert.Equal(t, 100*mib, CapWriteSizeToDisk(10*gib, known(100*mib)))

	// both equal -> that value
	assert.Equal(t, 1*gib, CapWriteSizeToDisk(1*gib, known(1*gib)))

	// unknown budget (cloud backend / statfs error) -> fail open, the logical
	// limit is returned untouched, including the "unlimited" 0.
	assert.Equal(t, int64(0), CapWriteSizeToDisk(0, DiskBudget{}))
	assert.Equal(t, 500*mib, CapWriteSizeToDisk(500*mib, DiskBudget{}))
}

// TestCapWriteSizeToDiskNonPositiveBudget guards the trap that makes this
// whole mechanism silently useless: BaseTransfer.CheckWrite reads
// `MaxWriteSize > 0` as "there is a limit", so a physical budget of 0 or less
// assigned straight into maxWriteSize would DISABLE enforcement instead of
// making it maximally strict -- and would look fine in a casual test, because
// the upload succeeds. The cap must never hand back a non-positive value when
// the budget is known and exhausted.
func TestCapWriteSizeToDiskNonPositiveBudget(t *testing.T) {
	for _, budgetBytes := range []int64{0, -1, -5 * gib} {
		for _, maxWriteSize := range []int64{0, 1 * gib} {
			got := CapWriteSizeToDisk(maxWriteSize, DiskBudget{Bytes: budgetBytes, Known: true})
			assert.Greater(t, got, int64(0),
				"budget %d / maxWriteSize %d: a non-positive cap means UNLIMITED to CheckWrite",
				budgetBytes, maxWriteSize)
			assert.LessOrEqual(t, got, int64(1),
				"budget %d / maxWriteSize %d: an exhausted budget must abort the transfer immediately",
				budgetBytes, maxWriteSize)
		}
	}
}

// mockFsError is a minimal Fs implementation that returns an error for GetAvailableDiskSize.
// Used to test fail-open behavior when statfs is unavailable (S3/GCS/Azure/HTTP backends).
type mockFsError struct{}

func (m *mockFsError) Name() string                           { return "mockFsError" }
func (m *mockFsError) ConnectionID() string                   { return "" }
func (m *mockFsError) Stat(name string) (os.FileInfo, error)  { return nil, nil }
func (m *mockFsError) Lstat(name string) (os.FileInfo, error) { return nil, nil }
func (m *mockFsError) Open(name string, offset int64) (vfs.File, vfs.PipeReader, func(), error) {
	return nil, nil, nil, nil
}
func (m *mockFsError) Create(name string, flag, checks int) (vfs.File, vfs.PipeWriter, func(), error) {
	return nil, nil, nil, nil
}
func (m *mockFsError) Rename(source, target string, checks int) (int, int64, error) { return 0, 0, nil }
func (m *mockFsError) Remove(name string, isDir bool) error                         { return nil }
func (m *mockFsError) Mkdir(name string) error                                      { return nil }
func (m *mockFsError) Symlink(source, target string) error                          { return nil }
func (m *mockFsError) Chown(name string, uid int, gid int) error                    { return nil }
func (m *mockFsError) Chmod(name string, mode os.FileMode) error                    { return nil }
func (m *mockFsError) Chtimes(name string, atime, mtime time.Time, isUploading bool) error {
	return nil
}
func (m *mockFsError) Truncate(name string, size int64) error               { return nil }
func (m *mockFsError) ReadDir(dirname string) (vfs.DirLister, error)        { return nil, nil }
func (m *mockFsError) Readlink(name string) (string, error)                 { return "", nil }
func (m *mockFsError) IsUploadResumeSupported() bool                        { return false }
func (m *mockFsError) IsConditionalUploadResumeSupported(size int64) bool   { return false }
func (m *mockFsError) IsAtomicUploadSupported() bool                        { return false }
func (m *mockFsError) CheckRootPath(username string, uid int, gid int) bool { return false }
func (m *mockFsError) ResolvePath(virtualPath string) (string, error)       { return "", nil }
func (m *mockFsError) IsNotExist(err error) bool                            { return false }
func (m *mockFsError) IsPermission(err error) bool                          { return false }
func (m *mockFsError) IsNotSupported(err error) bool                        { return false }
func (m *mockFsError) ScanRootDirContents() (int, int64, error)             { return 0, 0, nil }
func (m *mockFsError) GetDirSize(dirname string) (int, int64, error)        { return 0, 0, nil }
func (m *mockFsError) GetAtomicUploadPath(name string) string               { return "" }
func (m *mockFsError) GetRelativePath(name string) string                   { return "" }
func (m *mockFsError) Walk(root string, walkFn filepath.WalkFunc) error     { return nil }
func (m *mockFsError) Join(elem ...string) string                           { return "" }
func (m *mockFsError) HasVirtualFolders() bool                              { return false }
func (m *mockFsError) GetMimeType(name string) (string, error)              { return "", nil }
func (m *mockFsError) GetAvailableDiskSize(dirName string) (*sftp.StatVFS, error) {
	return nil, errors.New("simulated statfs error")
}
func (m *mockFsError) Close() error { return nil }

// TestDiskWriteBudgetFailsOpen: when GetAvailableDiskSize returns an error
// (S3/GCS/Azure return vfs.ErrStorageSizeUnavailable, or a genuinely broken
// statfs) the budget is flagged unknown, the upload is allowed, and the
// write-time cap leaves the logical limit alone instead of clamping every
// cloud upload to a made-up number.
func TestDiskWriteBudgetFailsOpen(t *testing.T) {
	os.Unsetenv("TCLOUD_UPLOAD_DISK_MARGIN_BYTES")

	budget := DiskWriteBudget(&mockFsError{}, "/home/user/big.bin", 0)
	assert.False(t, budget.Known)
	assert.NoError(t, EvaluateDiskCapacity(budget, 1*gib))
	assert.Equal(t, int64(0), CapWriteSizeToDisk(0, budget))
	assert.Equal(t, 7*gib, CapWriteSizeToDisk(7*gib, budget))
}

// TestCheckDiskCapacityFailsOpenWithoutPhysicalDisk is the regression test for
// the sftpfs lockout.
//
// mockFsRecording returns a *successful* statvfs, so the error path exercised
// by TestDiskWriteBudgetFailsOpen never fires -- yet it is not a *vfs.OsFs,
// which is precisely the shape of vfs.SFTPFs and vfs.HTTPFs: their statvfs is
// synthesised from the user's logical quota, not measured from a volume.
//
// Applying the physical guard there is wrong, and for a quota smaller than the
// 256MiB margin floor it is catastrophic: the budget goes negative and the
// user cannot upload a single byte over any protocol. That shipped and broke
// TestSCPBasicHandling, whose sftpfs user has a few MiB of quota. The guard
// must fail open on any backend without real disk accounting.
func TestCheckDiskCapacityFailsOpenWithoutPhysicalDisk(t *testing.T) {
	os.Unsetenv("TCLOUD_UPLOAD_DISK_MARGIN_BYTES")

	// 6MiB of "free space" -- far under the 256MiB margin, so the physical
	// arithmetic would yield a negative budget and refuse everything.
	mockFs := &mockFsRecording{freeBytes: 6 * mib}

	budget, err := CheckDiskCapacity(mockFs, "/home/user/uploads/small.bin", 128*1024, 0)
	assert.NoError(t, err, "backend sem disco físico deve passar batido, não recusar")
	assert.False(t, budget.Known)
	assert.Equal(t, "", mockFs.calledWith, "nem deve chegar a chamar statfs")

	// And the write-time cap must not clamp either, otherwise the transfer
	// would be aborted mid-write instead of being refused upfront -- the same
	// lockout by another route.
	assert.Equal(t, int64(0), CapWriteSizeToDisk(0, budget))
	assert.Equal(t, 7*gib, CapWriteSizeToDisk(7*gib, budget))

	// Sanity: the same numbers through the physical path DO refuse, which is
	// what makes this test meaningful rather than tautological.
	assert.Error(t, EvaluateDiskCapacity(DiskWriteBudget(mockFs, "/home/user/uploads/small.bin", 0), 128*1024))
}

// TestHasPhysicalDiskAccounting pins the allowlist itself. *vfs.CryptFs
// embeds *vfs.OsFs and inherits its real statfs, so it must be trusted too --
// a type switch on *vfs.OsFs alone would silently disable the guard for every
// encrypted-folder user.
func TestHasPhysicalDiskAccounting(t *testing.T) {
	assert.True(t, HasPhysicalDiskAccounting(vfs.NewOsFs("", os.TempDir(), "", nil)))
	assert.False(t, HasPhysicalDiskAccounting(&mockFsError{}))
}

// mockFsRecording embeds mockFsError (reusing its ~30-method vfs.Fs stub) and
// overrides only GetAvailableDiskSize to record the path it was called with
// and return a valid statvfs snapshot, instead of erroring.
type mockFsRecording struct {
	mockFsError
	calledWith string
	freeBytes  int64
}

func (m *mockFsRecording) GetAvailableDiskSize(dirName string) (*sftp.StatVFS, error) {
	m.calledWith = dirName
	free := m.freeBytes
	if free == 0 {
		free = 2 * gib // plenty of room, not the point of the test
	}
	return statVFS10GiB(free), nil
}

// TestDiskWriteBudgetStatsParentDir is a regression test for the bug where the
// guard statfs'd the file's own resolved path instead of its parent
// directory. For a brand-new upload that path does not exist yet, so statfs(2)
// returns ENOENT and the guard fails open, silently allowing unbounded
// new-file uploads through. It must statfs the parent directory instead,
// which always exists.
//
// Driven through DiskWriteBudget rather than CheckDiskCapacity because the
// latter now short-circuits on any fs that is not a real local filesystem,
// and a test double never is.
func TestDiskWriteBudgetStatsParentDir(t *testing.T) {
	os.Unsetenv("TCLOUD_UPLOAD_DISK_MARGIN_BYTES")

	mockFs := &mockFsRecording{}
	budget := DiskWriteBudget(mockFs, "/home/user/uploads/newbig.bin", 0)

	assert.True(t, budget.Known)
	assert.Equal(t, "/home/user/uploads", mockFs.calledWith,
		"must statfs the parent directory of resolvedPath, not resolvedPath itself")
}

// TestCheckDiskCapacityBudgetDrivesTheCap ties the two halves together: the
// budget returned by the upfront check is exactly what the write-time cap
// clamps to, which is what closes Gap A (SFTP never knows the size) and Gap B
// (chunked/unknown Content-Length). Both arrive here as incomingSize == 0, so
// the upfront check cannot reject them -- only the cap can.
func TestCheckDiskCapacityBudgetDrivesTheCap(t *testing.T) {
	os.Unsetenv("TCLOUD_UPLOAD_DISK_MARGIN_BYTES")

	mockFs := &mockFsRecording{freeBytes: 2 * gib}

	// Unknown incoming size on a volume with room: allowed upfront...
	budget := DiskWriteBudget(mockFs, "/home/user/uploads/unknown.bin", 0)
	assert.NoError(t, EvaluateDiskCapacity(budget, 0))

	// ...but the transfer is capped at the physical budget, so CheckWrite
	// aborts it instead of writing until ENOSPC.
	assert.Equal(t, 2*gib-256*mib, CapWriteSizeToDisk(0, budget))

	// Overwriting a 1GiB file in place credits those bytes to the cap too.
	budget = DiskWriteBudget(mockFs, "/home/user/uploads/unknown.bin", 1*gib)
	assert.NoError(t, EvaluateDiskCapacity(budget, 0))
	assert.Equal(t, 2*gib-256*mib+1*gib, CapWriteSizeToDisk(0, budget))
}

// TestCheckDiskCapacityErrorIdentity: both rejection branches must keep the
// dual error identity end to end, on the error the handlers actually return
// to the protocol layer that maps it to 413 / SSH_FX_QUOTA_EXCEEDED.
func TestCheckDiskCapacityErrorIdentity(t *testing.T) {
	os.Unsetenv("TCLOUD_UPLOAD_DISK_MARGIN_BYTES")

	// known size that does not fit
	mockFs := &mockFsRecording{freeBytes: 512 * mib}
	err := EvaluateDiskCapacity(DiskWriteBudget(mockFs, "/home/user/uploads/big.bin", 0), 5*gib)
	if assert.Error(t, err) {
		assert.True(t, errors.Is(err, ErrDiskCapacityExceeded))
		assert.True(t, errors.Is(err, ErrQuotaExceeded))
	}

	// unknown size on a volume already at the margin
	mockFs = &mockFsRecording{freeBytes: 128 * mib}
	err = EvaluateDiskCapacity(DiskWriteBudget(mockFs, "/home/user/uploads/big.bin", 0), 0)
	if assert.Error(t, err) {
		assert.True(t, errors.Is(err, ErrDiskCapacityExceeded))
		assert.True(t, errors.Is(err, ErrQuotaExceeded))
	}
}

// TestCopyRespectsDiskCapacity drives BaseConnection.Copy against the real
// filesystem. The margin is set so that about 1GiB is left to write, and the
// sources are sparse: the refused copies cost no disk space.
func TestCopyRespectsDiskCapacity(t *testing.T) {
	homeDir := t.TempDir()
	st, err := vfs.NewOsFs("", homeDir, "", nil).GetAvailableDiskSize(homeDir)
	require.NoError(t, err)
	available := int64(AvailableSpace(st))
	if available < 2*gib {
		t.Skip("not enough free space to leave a 1GiB budget")
	}
	t.Setenv("TCLOUD_UPLOAD_DISK_MARGIN_BYTES", strconv.FormatInt(available-1*gib, 10))

	sparse := func(name string, size int64) {
		t.Helper()
		target := filepath.Join(homeDir, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(target), os.ModePerm))
		require.NoError(t, os.WriteFile(target, nil, 0666))
		require.NoError(t, os.Truncate(target, size))
	}
	sparse("big.bin", 3*gib)
	// each file fits, the tree does not
	sparse("tree/a.bin", 700*mib)
	sparse("tree/sub/b.bin", 700*mib)
	sparse("small/ok.txt", 10)
	sparse("small/sub/ok.txt", 10)

	user := dataprovider.User{
		BaseUser: sdk.BaseUser{
			Username:    userTestUsername,
			HomeDir:     homeDir,
			Permissions: map[string][]string{"/": {dataprovider.PermAny}},
		},
	}
	conn := NewBaseConnection(xid.New().String(), ProtocolHTTP, "", "", user)
	defer conn.CloseFS()

	for source, target := range map[string]string{"/big.bin": "/big copy.bin", "/tree": "/tree copy"} {
		err = conn.Copy(source, target)
		assert.ErrorIs(t, err, ErrDiskCapacityExceeded, source)
		assert.ErrorIs(t, err, ErrQuotaExceeded, source)
		assert.NoFileExists(t, filepath.Join(homeDir, target), source)
		assert.NoDirExists(t, filepath.Join(homeDir, target), source)
	}

	require.NoError(t, conn.Copy("/small", "/small copy"))
	assert.FileExists(t, filepath.Join(homeDir, "small copy", "sub", "ok.txt"))

	// Each file is checked too: here the tree check is skipped, as it is when
	// the tree cannot be measured.
	info, err := os.Stat(filepath.Join(homeDir, "big.bin"))
	require.NoError(t, err)
	err = conn.copyFile("/big.bin", "/big copy.bin", info, nil)
	assert.ErrorIs(t, err, ErrDiskCapacityExceeded)
	assert.NoFileExists(t, filepath.Join(homeDir, "big copy.bin"))
}

// TestMoveAcrossRootsRespectsDiskCapacity moves between a virtual folder and the
// home directory, with about 1GiB left to write. It uses the permissions this
// tool renders for a user that can write but not delete: such a move needs
// only the rename permission and leaves nothing at the source.
func TestMoveAcrossRootsRespectsDiskCapacity(t *testing.T) {
	homeDir := t.TempDir()
	mappedPath := t.TempDir()
	st, err := vfs.NewOsFs("", homeDir, "", nil).GetAvailableDiskSize(homeDir)
	require.NoError(t, err)
	available := int64(AvailableSpace(st))
	if available < 2*gib {
		t.Skip("not enough free space to leave a 1GiB budget")
	}
	t.Setenv("TCLOUD_UPLOAD_DISK_MARGIN_BYTES", strconv.FormatInt(available-1*gib, 10))

	sparse := func(name string, size int64) {
		t.Helper()
		target := filepath.Join(mappedPath, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(target), os.ModePerm))
		require.NoError(t, os.WriteFile(target, nil, 0666))
		require.NoError(t, os.Truncate(target, size))
	}
	sparse("big.bin", 3*gib)
	sparse("tree/sub/big.bin", 3*gib)
	// fits, so it is moved
	for _, name := range []string{"a", "b", "c", "d"} {
		sparse("many/"+name+".txt", 10)
	}

	perms := []string{dataprovider.PermListItems, dataprovider.PermDownload, dataprovider.PermUpload,
		dataprovider.PermOverwrite, dataprovider.PermCreateDirs, dataprovider.PermRename, dataprovider.PermCopy}
	conn := NewBaseConnection(xid.New().String(), ProtocolHTTP, "", "", dataprovider.User{
		BaseUser: sdk.BaseUser{
			Username:    userTestUsername,
			HomeDir:     homeDir,
			Permissions: map[string][]string{"/": perms},
		},
		VirtualFolders: []vfs.VirtualFolder{{
			BaseVirtualFolder: vfs.BaseVirtualFolder{Name: "vf", MappedPath: mappedPath},
			VirtualPath:       "/vf",
		}},
	})
	defer conn.CloseFS()
	require.True(t, conn.IsSameResource("/vf/many", "/many"))

	for _, name := range []string{"big.bin", "tree"} {
		err = conn.Rename("/vf/"+name, "/"+name)
		assert.ErrorIs(t, err, ErrDiskCapacityExceeded, name)
		_, err = os.Stat(filepath.Join(homeDir, name))
		assert.ErrorIs(t, err, os.ErrNotExist, name)
	}
	assert.FileExists(t, filepath.Join(mappedPath, "tree", "sub", "big.bin"))

	require.NoError(t, conn.Rename("/vf/many", "/many"))
	assert.FileExists(t, filepath.Join(homeDir, "many", "d.txt"))
	assert.NoDirExists(t, filepath.Join(mappedPath, "many"))
}
