package releaseverify

import (
	"errors"
	"fmt"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/sigchain"
)

// Reason returns the sentence an operator reads for a refusal from this
// package or from sigchain. A refusal with no code returns its own text.
// The sentence for a lapsed signature names both the signature's end and
// this machine's clock reading, so a lapsed signature and a wrong clock
// read differently.
func Reason(err error) string {
	if err == nil {
		return ""
	}

	var e *sigchain.Error
	if !errors.As(err, &e) {
		return err.Error()
	}

	switch e.Code {
	case CodeRootMissing:
		return "This ocfp build has no release signing root built in, so it cannot verify an ocfp release. " +
			"Use an ocfp build that carries the root, or install the bastion's ocfp from a local binary."
	case CodeVersionInvalid:
		return "The ocfp version to install is not a release version such as 0.7.0."
	case CodeSetIncomplete:
		return "The ocfp release has no complete signature set, so it cannot be verified. " +
			"Releases published before release signing began have none, so pin a signed release."
	case CodeSumsInvalid:
		return "The ocfp release's SHA256SUMS file is not in the layout the release build writes, so nothing was installed."
	case CodeAssetMissing:
		return "The ocfp release's signed SHA256SUMS file does not list the file the bastion needs."
	case CodeFetchFailed:
		return "The ocfp release's files could not be downloaded. Check the network and the version, then run the command again."
	case sigchain.CodeSignatureInvalid:
		return "The ocfp release's signature set does not verify against the release signing root built into this ocfp, " +
			"so the release may have been altered and nothing was installed."
	case sigchain.CodeSigningKeyRevoked:
		return "The release signing key that signed this ocfp release has been withdrawn. Pin a release signed by a current key."
	case sigchain.CodeSigningKeyWindowInvalid:
		return "The release signing key's statement allows it to sign for longer than 92 days, which the root never allows."
	case sigchain.CodeSignatureExpired:
		return expiredReason(e)
	default:
		return e.Error()
	}
}

func expiredReason(e *sigchain.Error) string {
	if e.NotAfter.IsZero() || e.Clock.IsZero() {
		return "The ocfp release's signature is outside its validity window by this machine's clock."
	}

	end := e.NotAfter.UTC().Format(time.DateOnly)
	clock := e.Clock.UTC().Format(time.RFC3339)

	if e.Clock.Before(e.NotAfter) {
		return fmt.Sprintf("The ocfp release's signature is not valid yet by this machine's clock, which reads %s. "+
			"Check this machine's clock.", clock)
	}

	return fmt.Sprintf("The ocfp release's signature lapsed on %s, and this machine's clock reads %s. "+
		"Pin a release that the current release signing key has signed, or correct this machine's clock.", end, clock)
}
