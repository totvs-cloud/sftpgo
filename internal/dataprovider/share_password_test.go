package dataprovider

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/drakkan/sftpgo/v2/internal/util"
)

func TestSharePasswordMinLength(t *testing.T) {
	for _, password := range []string{"123456", "1234567", "áéíóúãõ"} {
		share := Share{}
		share.SetPlainPassword(password)
		err := share.hashPassword()
		assert.ErrorIs(t, err, util.ErrValidation, password)
		var i18nErr *util.I18nError
		if assert.ErrorAs(t, err, &i18nErr, password) {
			assert.Equal(t, i18nErrorSharePasswordTooShort, i18nErr.Message, password)
		}
	}
	for _, password := range []string{"12345678", "áéíóúãõç"} {
		assert.NoError(t, validateSharePasswordMinLength(password), password)
	}
	// no password, and one saved before the rule, are not touched
	share := Share{}
	assert.NoError(t, share.hashPassword())
	share.Password = "$2a$10$abcdefghijklmnopqrstuv"
	assert.NoError(t, share.hashPassword())
}
