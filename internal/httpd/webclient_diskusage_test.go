package httpd

import (
	"testing"

	"github.com/pkg/sftp"
	"github.com/stretchr/testify/assert"
)

func TestDiskUsageFromStatVFS(t *testing.T) {
	// Frsize=1024, Blocks=1000 -> total=1_024_000; Bavail=400 -> livre=409_600
	st := &sftp.StatVFS{Frsize: 1024, Blocks: 1000, Bfree: 400, Bavail: 400}
	got := diskUsageFromStatVFS(st, true)
	assert.Equal(t, int64(1_024_000), got.TotalBytes)
	assert.Equal(t, int64(614_400), got.UsedBytes)         // total - livre
	assert.Equal(t, int64(256*1024*1024), got.MarginBytes) // 1% of total is tiny -> floor wins

	// Livre maior que total (não deve dar negativo): used = total
	st2 := &sftp.StatVFS{Frsize: 1024, Blocks: 10, Bfree: 999, Bavail: 999}
	got2 := diskUsageFromStatVFS(st2, true)
	assert.Equal(t, int64(10_240), got2.TotalBytes)
	assert.Equal(t, int64(10_240), got2.UsedBytes)
	assert.Equal(t, int64(256*1024*1024), got2.MarginBytes)
}

// TestDiskUsageFromStatVFSUsesBavailNotBfree: os blocos reservados para root
// (5% num ext4 default, que é como a maioria dos CSI formata um PV) contam
// como USADOS, porque o SFTPGo roda como uid 1000 e não consegue escrever
// neles.
//
// Isto não é cosmético: o pré-check do WebClient calcula o orçamento de
// upload como `total - used_bytes - margin_bytes` em cima desta resposta. Se
// aqui saísse f_bfree enquanto o guard server-side usa f_bavail
// (common.BudgetFromStatVFS), o cliente liberaria uploads maiores do que o
// servidor aceita e o usuário levaria um 413 depois de esperar a
// transferência. Os dois lados leem o mesmo número: f_bavail.
func TestDiskUsageFromStatVFSUsesBavailNotBfree(t *testing.T) {
	// total = 1_024_000; f_bfree = 400 blocos, mas só 300 alcançáveis.
	st := &sftp.StatVFS{Frsize: 1024, Blocks: 1000, Bfree: 400, Bavail: 300}
	got := diskUsageFromStatVFS(st, true)
	assert.Equal(t, int64(1_024_000), got.TotalBytes)
	// 1_024_000 - 307_200 = 716_800. Com Bfree teria dado 614_400.
	assert.Equal(t, int64(716_800), got.UsedBytes)
}

// TestDiskUsageFromStatVFSNoMarginWithoutPhysicalDisk: em backend sem
// contabilidade física real (sftpfs/httpfs), a margem vai zerada.
//
// Regressão: nesses backends o statvfs é sintético, derivado da QUOTA lógica
// do usuário (o SFTPGo remoto monta em getStatVFSFromQuotaResult). Um usuário
// com quota de poucos MiB receberia margin_bytes=256MiB, o pré-check do
// WebClient calcularia `total - used - margin` NEGATIVO e nenhum upload
// passaria — enquanto o servidor, que faz fail-open nesses backends
// (common.HasPhysicalDiskAccounting), aceitaria todos. Os dois lados
// precisam desligar juntos.
func TestDiskUsageFromStatVFSNoMarginWithoutPhysicalDisk(t *testing.T) {
	// "Volume" de 5MiB (quota do usuário), 1MiB livre.
	st := &sftp.StatVFS{Frsize: 1024, Blocks: 5 * 1024, Bfree: 1024, Bavail: 1024}

	got := diskUsageFromStatVFS(st, false)
	assert.Equal(t, int64(5*1024*1024), got.TotalBytes)
	assert.Equal(t, int64(4*1024*1024), got.UsedBytes)
	assert.Equal(t, int64(0), got.MarginBytes, "sem disco físico não há margem a reservar")

	// Com disco físico o piso de 256MiB se aplica e, num volume desse
	// tamanho, engoliria tudo -- exatamente o que não pode acontecer no
	// backend sintético.
	assert.Equal(t, int64(256*1024*1024), diskUsageFromStatVFS(st, true).MarginBytes)
}
