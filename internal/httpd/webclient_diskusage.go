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

	"github.com/go-chi/render"
	"github.com/pkg/sftp"

	"github.com/drakkan/sftpgo/v2/internal/common"
)

// diskUsageResponse: uso físico do volume onde o home do usuário está montado.
type diskUsageResponse struct {
	UsedBytes   int64 `json:"used_bytes"`
	TotalBytes  int64 `json:"total_bytes"`
	MarginBytes int64 `json:"margin_bytes"`
}

// diskUsageFromStatVFS deriva used/total do statfs. used = total - livre,
// com clamp para não retornar negativo se livre > total (ex.: fs virtual).
//
// "livre" aqui é common.AvailableSpace (f_bavail), não st.FreeSpace()
// (f_bfree): o SFTPGo roda como uid 1000 e não alcança os blocos reservados
// para root — num ext4 default isso é 5% do volume. Reportar f_bfree faria a
// barra mostrar como livre um espaço que ninguém consegue usar, e — pior — o
// pré-check do WebClient deriva o orçamento de upload deste mesmo
// `total - used - margin`: se este endpoint usasse f_bfree enquanto o guard
// server-side usa f_bavail, o cliente ficaria MAIS permissivo que o servidor
// e liberaria uploads que o servidor mata no meio da transferência. Os dois
// lados têm que ler o mesmo número. Ver common.AvailableSpace.
//
// physical indica se o statfs veio de um volume real
// (common.HasPhysicalDiskAccounting). Quando falso, o backend é sftpfs/httpfs
// e o statvfs é sintético — derivado da quota lógica do usuário, não de um
// volume. Aí a margem é reportada como 0: ela só faz sentido sobre capacidade
// física, e o guard server-side também fica desligado nesses backends
// (common.CheckDiskCapacity). Reportar a margem assim mesmo faria o pré-check
// do WebClient bloquear uploads que o servidor aceitaria — pior ainda, para
// um usuário com quota menor que os 256MiB da margem o orçamento ficaria
// negativo e NADA passaria.
func diskUsageFromStatVFS(st *sftp.StatVFS, physical bool) diskUsageResponse {
	total := st.TotalSpace()
	free := common.AvailableSpace(st)
	used := total
	if free <= total {
		used = total - free
	}
	margin := int64(0)
	if physical {
		margin = common.ComputeMargin(int64(total))
	}
	return diskUsageResponse{
		UsedBytes:   int64(used),
		TotalBytes:  int64(total),
		MarginBytes: margin,
	}
}

func (s *httpdServer) handleClientDiskUsage(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestSize)
	connection, err := getUserConnection(w, r)
	if err != nil {
		return // getUserConnection já respondeu ao cliente
	}
	defer common.Connections.Remove(connection.GetID())

	fs, p, err := connection.GetFsAndResolvedPath("/")
	if err != nil {
		sendAPIResponse(w, r, err, "Unable to resolve home directory", getRespStatus(err))
		return
	}
	st, err := fs.GetAvailableDiskSize(p)
	if err != nil {
		sendAPIResponse(w, r, err, "Unable to get disk usage", getRespStatus(err))
		return
	}
	render.JSON(w, r, diskUsageFromStatVFS(st, common.HasPhysicalDiskAccounting(fs)))
}
