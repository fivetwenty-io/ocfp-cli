package jobexec

import (
	"errors"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

// vaultRefusal is why a verb could not open the bloc's vault or read its
// vault-migrated marker. A marker that cannot be read is refused by its own
// name, whatever the verb, since no vault or step may be chosen without it.
// Any other err is otherwise, which the verb words itself.
func vaultRefusal(err, otherwise error) error {
	if !errors.Is(err, vault.ErrMigratedMarkerUnreadable) {
		return otherwise
	}

	return mgmtenv.Refuse(blocenv.CodeVaultMarkerUnreadable,
		"the bloc's vault-migrated marker cannot be read, so ocfp cannot tell whether the bloc's secrets live in its inception vault or its mgmt vault; repair the marker where it stands, and do not delete it, since a missing marker means that the secrets never moved: %+q",
		err.Error())
}
