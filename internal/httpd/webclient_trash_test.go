package httpd_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sftpgo/sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/drakkan/sftpgo/v2/internal/common"
	"github.com/drakkan/sftpgo/v2/internal/httpdtest"
	"github.com/drakkan/sftpgo/v2/internal/vfs"
)

const (
	webClientTrashPath     = "/web/client/trash"
	webClientTrashJSONPath = webClientTrashPath + "/json"
)

// trashTestVolume is set before the server starts. The users of the other tests
// have their home somewhere else, so for them the trash stays off.
var trashTestVolume = func() string {
	dir, err := os.MkdirTemp("", "sftpgo-trash-volume")
	if err != nil {
		panic(err)
	}
	os.Setenv("TCLOUD_TRASH_VOLUME", dir)
	return dir
}()

type trashTestClient struct {
	t           *testing.T
	token, csrf string
}

func (c trashTestClient) do(method, target string, status int) map[string]any {
	c.t.Helper()
	req, err := http.NewRequest(method, target, nil)
	require.NoError(c.t, err)
	req.RemoteAddr = defaultRemoteAddr
	req.Header.Set("X-CSRF-TOKEN", c.csrf)
	setJWTCookieForReq(req, c.token)
	rr := executeRequest(req)
	checkResponseCode(c.t, status, rr)
	resp := map[string]any{}
	_ = json.Unmarshal(rr.Body.Bytes(), &resp)
	return resp
}

func (c trashTestClient) task(method, target string) {
	c.t.Helper()
	id := c.do(method, target, http.StatusAccepted)["message"].(string)
	require.Eventually(c.t, func() bool {
		return c.do(http.MethodGet, "/web/client/tasks/"+url.PathEscape(id), http.StatusOK)["status"].(float64) == http.StatusOK
	}, 3*time.Second, 50*time.Millisecond)
}

func (c trashTestClient) items() []any {
	c.t.Helper()
	return c.do(http.MethodGet, webClientTrashJSONPath, http.StatusOK)["items"].([]any)
}

// page returns the HTML: the menu is in all the pages.
func (c trashTestClient) page(target string, status int) string {
	c.t.Helper()
	req, err := http.NewRequest(http.MethodGet, target, nil)
	require.NoError(c.t, err)
	req.RemoteAddr = defaultRemoteAddr
	req.RequestURI = target
	setJWTCookieForReq(req, c.token)
	rr := executeRequest(req)
	checkResponseCode(c.t, status, rr)
	if status == http.StatusFound {
		return rr.Header().Get("Location")
	}
	return rr.Body.String()
}

func newTrashTestClient(t *testing.T) trashTestClient {
	t.Helper()
	token, err := getJWTWebClientTokenFromTestServer(defaultUsername, defaultPassword)
	require.NoError(t, err)
	csrf, err := getCSRFTokenFromInternalPageMock(webClientProfilePath, token)
	require.NoError(t, err)
	return trashTestClient{t: t, token: token, csrf: csrf}
}

func TestWebClientTrash(t *testing.T) {
	u := getTestUser()
	u.HomeDir = filepath.Join(trashTestVolume, "home")
	mapped := filepath.Join(trashTestVolume, "mapped")
	_, _, err := httpdtest.AddFolder(vfs.BaseVirtualFolder{Name: "trashfolder", MappedPath: mapped}, http.StatusCreated)
	require.NoError(t, err)
	u.VirtualFolders = []vfs.VirtualFolder{{
		BaseVirtualFolder: vfs.BaseVirtualFolder{Name: "trashfolder"}, VirtualPath: "/vf", QuotaSize: -1, QuotaFiles: -1,
	}}
	user, _, err := httpdtest.AddUser(u, http.StatusCreated)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := httpdtest.RemoveUser(user, http.StatusOK)
		assert.NoError(t, err)
		_, err = httpdtest.RemoveFolder(vfs.BaseVirtualFolder{Name: "trashfolder"}, http.StatusOK)
		assert.NoError(t, err)
		for _, name := range []string{"home", "mapped", ".tcloud-trash"} {
			assert.NoError(t, os.RemoveAll(filepath.Join(trashTestVolume, name)))
		}
	})
	write := func(name, content string) {
		require.NoError(t, os.MkdirAll(filepath.Dir(name), os.ModePerm))
		require.NoError(t, os.WriteFile(name, []byte(content), 0o666))
	}
	file := filepath.Join(u.HomeDir, "a.txt")
	write(file, "antigo")
	write(filepath.Join(u.HomeDir, "dir", "b.txt"), "b")
	c := newTrashTestClient(t)

	resp := c.do(http.MethodGet, webClientTrashJSONPath, http.StatusOK)
	assert.Equal(t, true, resp["enabled"])
	assert.Equal(t, float64(7), resp["days"])
	assert.Empty(t, resp["items"])

	menu := `href="` + webClientTrashPath + `"`
	assert.Contains(t, c.page(webClientFilesPath, http.StatusOK), menu)
	trashPage := c.page(webClientTrashPath, http.StatusOK)
	assert.Contains(t, trashPage, `id="tcloud_trash_table"`)
	assert.Contains(t, trashPage, `active" `+menu)

	// file and folder
	c.do(http.MethodDelete, webClientFilesPath+"?path=a.txt", http.StatusOK)
	c.task(http.MethodDelete, webClientDirsPath+"?path=dir")
	assert.NoFileExists(t, file)
	assert.NoDirExists(t, filepath.Join(u.HomeDir, "dir"))
	items := c.items()
	require.Len(t, items, 2)
	dirID := items[0].(map[string]any)["id"].(string)
	fileID := items[1].(map[string]any)["id"].(string)

	// the taken name is never overwritten
	write(file, "novo")
	summary := c.do(http.MethodGet, webClientTrashJSONPath+"?summary=1", http.StatusOK)
	assert.Equal(t, true, summary["enabled"])
	assert.Empty(t, summary["items"])
	c.csrf = summary["csrf_token"].(string) // the page uses this one
	restore := webClientTrashPath + "/" + fileID + "/restore"
	c.do(http.MethodPost, restore, http.StatusConflict)
	assert.Equal(t, "/a (1).txt", c.do(http.MethodPost, restore+"?keep_both=1", http.StatusOK)["path"])
	content, err := os.ReadFile(file)
	require.NoError(t, err)
	assert.Equal(t, "novo", string(content))
	c.do(http.MethodPost, restore, http.StatusNotFound)

	c.do(http.MethodDelete, webClientTrashPath+"/"+dirID, http.StatusOK)
	c.do(http.MethodDelete, webClientTrashPath+"/"+dirID, http.StatusNotFound)

	// moving to another virtual folder removes the source: it is not a deletion
	c.task(http.MethodPost, "/web/client/file-actions/move?path=a.txt&target="+url.QueryEscape("/vf/a.txt"))
	assert.FileExists(t, filepath.Join(mapped, "a.txt"))
	assert.Empty(t, c.items())

	// from a virtual folder, and then emptied
	c.do(http.MethodDelete, webClientFilesPath+"?path="+url.QueryEscape("/vf/a.txt"), http.StatusOK)
	assert.Len(t, c.items(), 1)
	c.do(http.MethodDelete, webClientTrashPath, http.StatusOK)
	assert.Empty(t, c.items())

	// without the token of the page nothing changes
	c.csrf = "invalid"
	c.do(http.MethodDelete, webClientTrashPath, http.StatusForbidden)
}

func TestWebClientTrashOutsideTheVolume(t *testing.T) {
	user, _, err := httpdtest.AddUser(getTestUser(), http.StatusCreated)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := httpdtest.RemoveUser(user, http.StatusOK)
		assert.NoError(t, err)
		assert.NoError(t, os.RemoveAll(user.GetHomeDir()))
	})
	require.NoError(t, os.MkdirAll(user.GetHomeDir(), os.ModePerm))
	require.NoError(t, os.WriteFile(filepath.Join(user.GetHomeDir(), "a.txt"), []byte("x"), 0o666))
	c := newTrashTestClient(t)
	assert.NotContains(t, c.page(webClientFilesPath, http.StatusOK), webClientTrashPath)
	assert.Equal(t, webClientFilesPath, c.page(webClientTrashPath, http.StatusFound))
	assert.Equal(t, false, c.do(http.MethodGet, webClientTrashJSONPath, http.StatusOK)["enabled"])
	c.do(http.MethodDelete, webClientFilesPath+"?path=a.txt", http.StatusOK)
	assert.NoFileExists(t, filepath.Join(user.GetHomeDir(), "a.txt"))
	c.do(http.MethodDelete, webClientTrashPath, http.StatusBadRequest)
}

func TestWebClientTrashWriteDisabled(t *testing.T) {
	u := getTestUser()
	u.HomeDir = filepath.Join(trashTestVolume, "home")
	u.Filters.WebClient = []string{sdk.WebClientWriteDisabled}
	user, _, err := httpdtest.AddUser(u, http.StatusCreated)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := httpdtest.RemoveUser(user, http.StatusOK)
		assert.NoError(t, err)
		for _, name := range []string{"home", "mapped", ".tcloud-trash"} {
			assert.NoError(t, os.RemoveAll(filepath.Join(trashTestVolume, name)))
		}
	})
	c := newTrashTestClient(t)
	assert.Equal(t, webClientFilesPath, c.page(webClientTrashPath, http.StatusFound))
	assert.Equal(t, false, c.do(http.MethodGet, webClientTrashJSONPath, http.StatusOK)["enabled"])
}

func (c trashTestClient) send(target, body string) int {
	c.t.Helper()
	req, err := http.NewRequest(http.MethodPost, target, strings.NewReader(body))
	require.NoError(c.t, err)
	req.RemoteAddr = defaultRemoteAddr
	req.Header.Set("X-CSRF-TOKEN", c.csrf)
	setJWTCookieForReq(req, c.token)
	return executeRequest(req).Code
}

func (c trashTestClient) upload(target, body string) {
	c.t.Helper()
	require.Equal(c.t, http.StatusCreated, c.send(target, body))
}

func (c trashTestClient) taskStatus(target string) int {
	c.t.Helper()
	id := c.do(http.MethodPost, target, http.StatusAccepted)["message"].(string)
	status := 0
	require.Eventually(c.t, func() bool {
		status = int(c.do(http.MethodGet, "/web/client/tasks/"+url.PathEscape(id), http.StatusOK)["status"].(float64))
		return status != 0
	}, 3*time.Second, 50*time.Millisecond)
	return status
}

func TestWebClientReplacedFiles(t *testing.T) {
	// the mode of the tool: with the atomic ones the old file is not kept
	oldMode := common.Config.UploadMode
	common.Config.UploadMode = common.UploadModeStandard
	defer func() { common.Config.UploadMode = oldMode }()
	u := getTestUser()
	u.HomeDir = filepath.Join(trashTestVolume, "home")
	user, _, err := httpdtest.AddUser(u, http.StatusCreated)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := httpdtest.RemoveUser(user, http.StatusOK)
		assert.NoError(t, err)
		for _, name := range []string{"home", ".tcloud-trash"} {
			assert.NoError(t, os.RemoveAll(filepath.Join(trashTestVolume, name)))
		}
	})
	at := func(name string) string { return filepath.Join(user.HomeDir, name) }
	read := func(name string) string {
		data, err := os.ReadFile(at(name))
		require.NoError(t, err)
		return string(data)
	}
	require.NoError(t, os.MkdirAll(at("d"), 0o755))
	for _, name := range []string{"a", "b", "d/a"} {
		require.NoError(t, os.WriteFile(at(name), []byte("old "+name), 0o604))
		require.NoError(t, os.Chmod(at(name), 0o604))
	}
	client := newTrashTestClient(t)

	// the editor saves in place
	client.upload("/web/client/file?path=%2Fa", "edited a")
	assert.Equal(t, "edited a", read("a"))
	assert.Empty(t, client.items())

	client.upload("/web/client/file?path=%2Fa&mkdir_parents=false", "new a")
	assert.Equal(t, "new a", read("a"))
	info, err := os.Stat(at("a"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o604), info.Mode().Perm())

	client.upload("/web/client/file?path=%2Fb&mkdir_parents=true", "new b")
	assert.Equal(t, "new b", read("b"))

	client.upload("/web/client/file?path=%2Fc&mkdir_parents=false", "new c")
	items := client.items()
	require.Len(t, items, 2) // nothing was in the place of c
	old := map[any]any{}
	for _, i := range items {
		item := i.(map[string]any)
		assert.Equal(t, true, item["replaced"])
		old[item["name"]] = item["size"]
	}
	assert.Equal(t, map[any]any{"a": float64(len("edited a")), "b": float64(len("old b"))}, old)

	// The disk has room for the new file only if the old one leaves: it is
	// overwritten in place, as it always was, instead of being refused.
	const size = 64 << 20
	require.NoError(t, os.WriteFile(at("big"), make([]byte, size), 0o600))
	st, err := vfs.NewOsFs("", trashTestVolume, "", nil).GetAvailableDiskSize(trashTestVolume)
	require.NoError(t, err)
	t.Setenv("TCLOUD_UPLOAD_DISK_MARGIN_BYTES", strconv.FormatUint(common.AvailableSpace(st)-size/2, 10))
	client.upload("/web/client/file?path=%2Fbig&mkdir_parents=false", strings.Repeat("x", size))
	os.Unsetenv("TCLOUD_UPLOAD_DISK_MARGIN_BYTES")
	assert.Equal(t, "xxx", read("big")[:3])
	assert.Len(t, client.items(), 2)

	// an upload to a link writes to its target
	require.NoError(t, os.WriteFile(at("target"), []byte("old"), 0o600))
	require.NoError(t, os.Symlink("target", at("link")))
	client.upload("/web/client/file?path=%2Flink&mkdir_parents=false", "new")
	content, err := os.ReadFile(at("target"))
	require.NoError(t, err)
	require.Equal(t, "new", string(content))
	info, err = os.Lstat(at("link"))
	require.NoError(t, err)
	require.NotZero(t, info.Mode()&os.ModeSymlink)

	// Another session creates the file while the upload starts: only one has it.
	sent, refused := 0, 0
	for end := time.Now().Add(time.Second); time.Now().Before(end); {
		created := make(chan bool)
		go func() {
			for range sent % 400 {
				runtime.Gosched()
			}
			f, err := os.OpenFile(at("race"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
			if err == nil {
				f.Close()
			}
			created <- err == nil
		}()
		status := client.send("/web/client/file?path=%2Frace&mkdir_parents=false", "mine")
		other := <-created
		switch {
		case !other:
			sent++
			require.Equal(t, http.StatusCreated, status)
		case status == http.StatusCreated: // it was there before: kept in the trash
			require.Equal(t, "race", client.items()[0].(map[string]any)["name"])
			client.do(http.MethodDelete, webClientTrashPath+"/"+url.PathEscape(client.items()[0].(map[string]any)["id"].(string)), http.StatusOK)
		default:
			refused++
			require.Equal(t, http.StatusConflict, status)
		}
		require.NoError(t, os.Remove(at("race")))
	}
	t.Logf("sent %d, refused %d", sent, refused)

	// moving and copying never replace
	for _, action := range []string{"move", "copy"} {
		base := "/web/client/file-actions/" + action
		assert.Equal(t, http.StatusConflict, client.taskStatus(base+"?path=%2Fa&target=%2Fb"), action)
		assert.Equal(t, http.StatusConflict, client.taskStatus(base+"?path=%2Fa&target=%2Fd%2Fa"), action)
	}
	assert.Equal(t, "new b", read("b"))
	assert.Equal(t, "old d/a", read("d/a"))
	assert.Equal(t, http.StatusOK, client.taskStatus("/web/client/file-actions/copy?path=%2Fa&target=%2Fd%2Fnew"))
	assert.Equal(t, http.StatusOK, client.taskStatus("/web/client/file-actions/move?path=%2Fa&target=%2Fd%2Fmoved"))
	assert.Equal(t, "new a", read("d/new")+read("d/moved")[5:])
}
