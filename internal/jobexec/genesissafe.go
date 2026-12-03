package jobexec

import (
	"context"
	"fmt"

	"github.com/fivetwenty-io/ocfp-cli/internal/keyfile"
	"github.com/fivetwenty-io/ocfp-cli/internal/progress"
)

// safeTidy deletes the safe targets that would make Genesis refuse to run,
// and returns the ones it deleted. Its error names each target it could not
// delete.
type safeTidy func(ctx context.Context) ([]string, error)

// hostSafeTidy deletes the targets safe local registered for an inception
// vault that only repeat the vault's own target. Genesis refuses every
// command while two safe targets share a URL, and safe local's target sits
// beside the bloc's own on the vault's URL while the vault runs.
func hostSafeTidy(ctx context.Context) ([]string, error) {
	return keyfile.DropRedundantLocalTargets(ctx, keyfile.DeleteSafeTarget)
}

// tidySafeTargets runs tidy, when there is one, before genesis starts, and
// reports as warnings of step each target it deleted and any it could not.
// A target it could not delete leaves genesis to refuse in its own words, so
// the verb goes on. It returns an error only when a warning could not be
// written.
func tidySafeTargets(ctx context.Context, j Job, step string, tidy safeTidy) error {
	if tidy == nil {
		return nil
	}

	dropped, err := tidy(ctx)

	for _, name := range dropped {
		werr := j.Emit(progress.Event{Kind: progress.EventWarning, Step: step, Message: fmt.Sprintf(
			"removed the safe target %s, which repeated the inception vault's own target at its URL, "+
				"since Genesis refuses to run while two safe targets share a URL", quote(name))})
		if werr != nil {
			return werr
		}
	}

	if err != nil {
		return j.Emit(progress.Event{Kind: progress.EventWarning, Step: step, Message: fmt.Sprintf(
			"could not remove a safe target that repeats the inception vault's own target, so Genesis may "+
				"refuse to run: %s", quote(err.Error()))})
	}

	return nil
}
