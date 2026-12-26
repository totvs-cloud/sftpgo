package httpd

import (
	"errors"
	"io/fs"
	"net/http"
	"slices"
	"strings"

	"github.com/go-chi/render"
	"github.com/sftpgo/sdk"

	"github.com/drakkan/sftpgo/v2/internal/common"
	"github.com/drakkan/sftpgo/v2/internal/dataprovider"
)

const (
	templateClientTrash = "trash.html"
	i18nTrashTitle      = "tcloud.trash.title"
)

type trashResponse struct {
	Enabled  bool `json:"enabled"`
	Days     int  `json:"days"`
	LowSpace bool `json:"low_space"`
	// CSRFToken is the one the page needs to restore and delete
	CSRFToken string             `json:"csrf_token"`
	Items     []common.TrashItem `json:"items"`
}

type trashRestoreResponse struct {
	Path string `json:"path"`
}

// removeFromWebClient sends the item to the trash when it is on.
func removeFromWebClient(connection *Connection, name string) error {
	if connection.TrashEnabled() {
		_, err := connection.MoveToTrash(name)
		return err
	}
	return connection.RemoveAll(name)
}

func trashAvailable(user *dataprovider.User) bool {
	return !slices.Contains(user.Filters.WebClient, sdk.WebClientWriteDisabled) && common.TrashAvailable(user)
}

// trashURLFor returns the address of the trash page for the menu, or an empty
// string for who does not have it. The user of the token has no folders nor
// permissions, so the whole user is read.
func trashURLFor(r *http.Request) string {
	if strings.HasPrefix(r.RequestURI, webClientPubSharesPath) {
		return ""
	}
	username := getUserFromToken(r).Username
	if username == "" {
		return ""
	}
	user, err := dataprovider.GetUserWithGroupSettings(username, "")
	if err != nil || !trashAvailable(&user) {
		return ""
	}
	return webClientTrashPath
}

// handleClientTrashPage renders the page. The items come from handleClientTrash.
func (s *httpdServer) handleClientTrashPage(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestSize)
	data := s.getBaseClientPageData(i18nTrashTitle, webClientTrashPath, w, r)
	if data.TrashURL == "" {
		http.Redirect(w, r, webClientFilesPath, http.StatusFound)
		return
	}
	renderClientTemplate(w, templateClientTrash, data)
}

func trashStatusCode(err error) int {
	if errors.Is(err, fs.ErrExist) {
		return http.StatusConflict
	}
	return getMappedStatusCode(err)
}

// handleClientTrash tells whether the trash is on and what is in it. With
// summary=1 the items are left out: the files page asks for it when it opens.
func (s *httpdServer) handleClientTrash(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestSize)
	connection, err := getUserConnection(w, r)
	if err != nil {
		return
	}
	defer common.Connections.Remove(connection.GetID())

	resp := trashResponse{Items: []common.TrashItem{}}
	if trashAvailable(&connection.User) {
		resp.Enabled = true
		resp.Days = common.TrashDays()
		resp.LowSpace = common.TrashLowSpace()
		resp.CSRFToken = createCSRFToken(w, r, s.csrfTokenAuth, "", webBaseClientPath)
		if r.URL.Query().Get("summary") != "1" {
			items, err := connection.ListTrash()
			if err != nil {
				sendAPIResponse(w, r, err, "Unable to list the trash", trashStatusCode(err))
				return
			}
			resp.Items = items
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	render.JSON(w, r, resp)
}

func restoreUserTrashItem(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestSize)
	connection, err := getUserConnection(w, r)
	if err != nil {
		return
	}
	defer common.Connections.Remove(connection.GetID())

	target, err := connection.RestoreFromTrash(getURLParam(r, "id"), r.URL.Query().Get("keep_both") == "1")
	if err != nil {
		sendAPIResponse(w, r, err, "Unable to restore the item", trashStatusCode(err))
		return
	}
	render.JSON(w, r, trashRestoreResponse{Path: target})
}

func deleteUserTrashItem(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestSize)
	connection, err := getUserConnection(w, r)
	if err != nil {
		return
	}
	defer common.Connections.Remove(connection.GetID())

	if err := connection.DeleteFromTrash(getURLParam(r, "id")); err != nil {
		sendAPIResponse(w, r, err, "Unable to delete the item", trashStatusCode(err))
		return
	}
	sendAPIResponse(w, r, nil, "Item deleted", http.StatusOK)
}

func emptyUserTrash(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestSize)
	connection, err := getUserConnection(w, r)
	if err != nil {
		return
	}
	defer common.Connections.Remove(connection.GetID())

	if err := connection.EmptyTrash(); err != nil {
		sendAPIResponse(w, r, err, "Unable to empty the trash", trashStatusCode(err))
		return
	}
	sendAPIResponse(w, r, nil, "Trash emptied", http.StatusOK)
}
