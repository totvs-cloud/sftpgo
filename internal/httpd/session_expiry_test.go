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
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestIsBrowserNavigation(t *testing.T) {
	tests := []struct {
		name       string
		secDest    string
		accept     string
		requestedW string
		expected   bool
	}{
		{"top level document", "document", "text/html,*/*", "", true},
		{"iframe", "iframe", "text/html", "", true},
		{"frame", "frame", "text/html", "", true},
		{"fetch or xhr", "empty", "*/*", "", false},
		// Sec-Fetch-Dest vence o Accept: um subresource pedindo text/html
		// continua não sendo navegação.
		{"subresource asking for html", "image", "text/html", "", false},
		// Sem Sec-Fetch-*: só sinal positivo de XHR tira do default.
		{"no sec fetch, accepts html", "", "text/html,application/xhtml+xml", "", true},
		{"no sec fetch, axios default accept", "", "application/json, text/plain, */*", "", false},
		{"no sec fetch, jquery json accept", "", "application/json, text/javascript, */*; q=0.01", "", false},
		{"no sec fetch, x-requested-with", "", "*/*", "XMLHttpRequest", false},
		// Fallback conservador: errar para navegação só reproduz o 302 de
		// hoje; errar para XHR entregaria JSON cru no lugar do login.
		{"no sec fetch, wildcard accept", "", "*/*", "", true},
		{"no sec fetch, no accept", "", "", "", true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, webClientDirsPath, nil)
			assert.NoError(t, err)
			if test.secDest != "" {
				req.Header.Set("Sec-Fetch-Dest", test.secDest)
			}
			if test.accept != "" {
				req.Header.Set("Accept", test.accept)
			}
			if test.requestedW != "" {
				req.Header.Set("X-Requested-With", test.requestedW)
			}
			assert.Equal(t, test.expected, isBrowserNavigation(req))
		})
	}
}

func TestSafeWebClientNext(t *testing.T) {
	tests := []struct {
		name     string
		next     string
		expected string
		ok       bool
	}{
		{"files with query", webClientFilesPath + "?path=%2Fsub", webClientFilesPath + "?path=%2Fsub", true},
		{"files root", webClientFilesPath, webClientFilesPath, true},
		// O upstream só admitia destinos sob /web/client/files; estas quatro
		// páginas passam a ser retornáveis.
		{"shares", webClientSharesPath, webClientSharesPath, true},
		{"profile", webClientProfilePath, webClientProfilePath, true},
		{"mfa", webClientMFAPath, webClientMFAPath, true},
		{"editfile", webClientEditFilePath + "?path=%2Fa.txt", webClientEditFilePath + "?path=%2Fa.txt", true},
		// Denylist: voltar para uma rota de auth ou deslogaria o usuário na
		// hora, ou o jogaria de volta no loop de login.
		{"logout", webClientLogoutPath, "", false},
		{"login", webClientLoginPath, "", false},
		{"oidc login", webClientOIDCLoginPath, "", false},
		{"two factor", webClientTwoFactorPath, "", false},
		{"two factor recovery", webClientTwoFactorRecoveryPath, "", false},
		{"forgot password", webClientForgotPwdPath, "", false},
		{"reset password", webClientResetPwdPath, "", false},
		{"pub shares", webClientPubSharesPath + "/abc/browse", "", false},
		// Herdado do safeRedirectURL do upstream.
		{"empty", "", "", false},
		{"absolute url", "https://evil.example.com" + webClientFilesPath, "", false},
		{"scheme relative", "//evil.example.com" + webClientFilesPath, "", false},
		{"backslash", `/web/client\files`, "", false},
		{"webadmin", webBaseAdminPath + "/users", "", false},
		{"outside webclient", userDirsPath, "", false},
		{"too long", webClientFilesPath + "?path=" + strings.Repeat("a", maxWebClientNextLength), "", false},
		// Prefixo não é fronteira de path: /web/clientevil não pode passar só
		// por ser prefixado por /web/client.
		{"sibling path sharing the prefix", webBaseClientPath + "evil", "", false},
		// path.Clean neutraliza o traversal antes da checagem de prefixo.
		{"traversal escaping webclient", webClientFilesPath + "/../../admin/users", "", false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			target, ok := safeWebClientNext(test.next)
			assert.Equal(t, test.ok, ok)
			assert.Equal(t, test.expected, target)
		})
	}
}
