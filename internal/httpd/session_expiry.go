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
	"net/url"
	"strings"
)

// isBrowserNavigation reporta se a request é navegação de página (top-level,
// frame ou iframe) e não fetch/XHR.
//
// O upstream responde à sessão expirada com um 302 para a tela de login. Numa
// navegação isso é o certo — o browser resolve sozinho, sem depender de JS.
// Numa chamada de fetch/XHR o 302 é seguido em silêncio e o JS recebe 200 +
// HTML do login, sem nenhum sinal utilizável: é por isso que o WebClient
// upstream detecta expiração farejando content-type e status torto (`case
// 200:` onde esperava 201, `case 405:` no delete) e não consegue redirecionar.
// Distinguir os dois casos permite devolver um 401 de verdade ao AJAX.
//
// Sec-Fetch-Dest é enviado por todo browser moderno e é a fonte primária: um
// subresource que peça text/html continua não sendo navegação.
//
// Sem Sec-Fetch-*, o fallback é deliberadamente conservador — na dúvida,
// navegação. Errar para "navegação" só reproduz o comportamento de hoje (302
// seguido pelo cliente); errar para "XHR" entregaria um JSON cru de 401 no
// lugar da tela de login numa navegação de verdade. Só saem do default os dois
// sinais positivos de XHR: X-Requested-With (os fetch do overlay TOTVS) e um
// Accept que pede JSON (axios manda "application/json, text/plain, */*",
// jQuery com dataType json manda "application/json, text/javascript").
func isBrowserNavigation(r *http.Request) bool {
	switch r.Header.Get("Sec-Fetch-Dest") {
	case "document", "frame", "iframe":
		return true
	case "":
		if strings.EqualFold(r.Header.Get("X-Requested-With"), "XMLHttpRequest") {
			return false
		}
		accept := r.Header.Get("Accept")
		if strings.Contains(accept, "text/html") {
			return true
		}
		return !strings.Contains(accept, "application/json")
	default:
		return false
	}
}

// webClientNextDenylist: rotas do WebClient que nunca podem ser destino de
// redirect pós-login. Voltar para logout deslogaria o usuário no instante
// seguinte ao login; voltar para qualquer uma das telas de auth o jogaria de
// volta no início do fluxo.
func webClientNextDenylist() []string {
	return []string{
		webClientLoginPath,
		webClientOIDCLoginPath,
		webClientLogoutPath,
		webClientTwoFactorPath,
		webClientTwoFactorRecoveryPath,
		webClientForgotPwdPath,
		webClientResetPwdPath,
		webClientPubSharesPath,
	}
}

// safeWebClientNext normaliza next para um destino same-origin retornável do
// WebClient, devolvendo ("", false) quando não é seguro.
//
// O upstream valida com safeRedirectTarget(next, webClientFilesPath), então só
// o navegador de arquivos sobrevive: expirar em /web/client/shares, /profile,
// /mfa ou /editfile perde o destino e o usuário cai em /files depois do login.
// Aqui a base é o /web/client inteiro, menos a denylist de rotas de auth.
//
// Substitui safeRedirectTarget em TODOS os pontos do fluxo do WebClient — o
// destino atravessa vários saltos e basta um deles estreitar para o next se
// perder no caminho: o redirect da sessão expirada (middleware.go), o action do
// form e o redirect pós-login (server.go), o action do form de segundo fator
// (webclient.go) e os dois lados do fluxo OIDC (oidc.go). O share público fica
// de fora de propósito: tem base (/web/client/pubshares/<id>) e audience
// próprias, validadas por checkShareRedirectURL.
//
// A validação anti-open-redirect (scheme, host, backslash, tamanho máximo,
// path.Clean) é a do próprio upstream — safeRedirectURL —, não uma cópia. O
// que se acrescenta é a fronteira de path: safeRedirectURL usa HasPrefix puro,
// que com a base curta "/web/client" deixaria passar um irmão como
// "/web/clientevil".
func safeWebClientNext(next string) (string, bool) {
	u := safeRedirectURL(next, webBaseClientPath)
	if u == nil {
		return "", false
	}
	if u.Path != webBaseClientPath && !strings.HasPrefix(u.Path, webBaseClientPath+"/") {
		return "", false
	}
	for _, denied := range webClientNextDenylist() {
		if u.Path == denied || strings.HasPrefix(u.Path, denied+"/") {
			return "", false
		}
	}
	return u.String(), true
}

// webClientExpiredLoginURL monta a URL da tela de login para a navegação cuja
// sessão expirou: o destino original em next e expired=1, que o branding TOTVS
// usa para exibir o aviso de sessão expirada — sem ele a tela de login fica
// idêntica à de um logout voluntário.
//
// Os dois parâmetros andam juntos de propósito. Não haver next quer dizer que
// não havia página para onde voltar — na prática, uma das rotas da denylist,
// e a mais comum delas é o próprio logout, onde o aviso de expiração seria
// mentira.
func webClientExpiredLoginURL(requestURI string) string {
	target, ok := safeWebClientNext(requestURI)
	if !ok {
		return webClientLoginPath
	}
	return webClientLoginPath + "?next=" + url.QueryEscape(target) + "&expired=1"
}
