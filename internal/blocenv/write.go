package blocenv

import (
	"errors"

	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
)

// Write writes body, marked, to path the way mgmtenv.Write does, and
// reports whether the file changed. A file that was edited by hand is
// refused under code in place of mgmtenv's own, and left as it is.
func Write(path string, body []byte, code string) (bool, error) {
	changed, err := mgmtenv.Write(path, body)

	var r *mgmtenv.Refusal
	if errors.As(err, &r) && r.Code == mgmtenv.CodeEnvHandEdited {
		return false, mgmtenv.Refuse(code, "%s", r.Reason)
	}

	return changed, err //nolint:wrapcheck // mgmtenv's errors name the file already
}
