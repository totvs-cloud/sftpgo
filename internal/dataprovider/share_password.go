package dataprovider

import (
	"fmt"
	"unicode/utf8"

	"github.com/drakkan/sftpgo/v2/internal/util"
)

const (
	minSharePasswordLength = 8
	// translated in the tcloud section of the locales
	i18nErrorSharePasswordTooShort = "tcloud.share.password_short"
)

// validateSharePasswordMinLength refuses a short password for a share: the link
// is public, so its password is the only barrier. It runs before hashing, so
// shares saved before this rule keep working until their password changes.
func validateSharePasswordMinLength(password string) error {
	if utf8.RuneCountInString(password) >= minSharePasswordLength {
		return nil
	}
	return util.NewI18nError(
		util.NewValidationError(fmt.Sprintf("the share password must have at least %d characters", minSharePasswordLength)),
		i18nErrorSharePasswordTooShort,
	)
}
