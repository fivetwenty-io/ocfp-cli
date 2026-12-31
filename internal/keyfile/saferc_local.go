package keyfile

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	yaml "github.com/fivetwenty-io/ocfp-cli/internal/yamlsafe"
)

// RedundantLocalTargets returns, in order, the targets in ~/.saferc that
// safe local registered for an inception vault and that only repeat that
// vault's own target: the two name one URL, the vault's own target holds a
// token, and the other holds that token or none.
//
// While safe local runs a bloc's vault, its LocalTargetName target sits
// beside the bloc's own target on one URL, and Genesis refuses every
// command while two targets share a URL. Once the bloc's own target holds
// the running vault's token, the other adds nothing, and deleting it loses
// nothing: safe local's shutdown deletes it anyway and passes over a name
// it can't find. A target that is current stays, because it is the
// operator's selection, and so does every target when ~/.saferc can't be
// read.
func RedundantLocalTargets() []string {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}

	data, err := os.ReadFile(filepath.Join(home, ".saferc")) // #nosec G304 -- safe's own config under the user's home
	if err != nil {
		return nil
	}

	var safeRC struct {
		Current string `yaml:"current"`
		Vaults  map[string]struct {
			URL   string `yaml:"url"`
			Token string `yaml:"token"`
		} `yaml:"vaults"`
	}

	if yaml.Unmarshal(data, &safeRC) != nil {
		return nil
	}

	var out []string

	for name, local := range safeRC.Vaults {
		if !strings.HasSuffix(name, "inception"+localTargetSuffix) || name == strings.TrimSpace(safeRC.Current) {
			continue
		}

		own, ok := safeRC.Vaults[strings.TrimSuffix(name, localTargetSuffix)]
		if !ok {
			continue
		}

		url, token := strings.TrimRight(local.URL, "/"), strings.TrimSpace(own.Token)
		if url == "" || token == "" || strings.TrimRight(own.URL, "/") != url {
			continue
		}

		if held := strings.TrimSpace(local.Token); held != "" && held != token {
			continue
		}

		out = append(out, name)
	}

	slices.Sort(out)

	return out
}

// DropRedundantLocalTargets deletes each target RedundantLocalTargets
// names with del, and returns the ones it deleted. A failed delete does
// not stop the others, and the error names each target that stayed.
func DropRedundantLocalTargets(ctx context.Context, del func(ctx context.Context, name string) error) ([]string, error) {
	var (
		dropped []string
		errs    []error
	)

	for _, name := range RedundantLocalTargets() {
		if err := del(ctx, name); err != nil {
			errs = append(errs, fmt.Errorf("deleting safe target %s: %w", name, err))

			continue
		}

		dropped = append(dropped, name)
	}

	return dropped, errors.Join(errs...)
}

// DeleteSafeTarget deletes safe's target name with `safe target delete`,
// with SAFE_TARGET left out of safe's environment, since safe fails a
// delete when SAFE_TARGET names a target it does not know. safe's output
// is never shown.
func DeleteSafeTarget(ctx context.Context, name string) error {
	cmd := exec.CommandContext(ctx, "safe", "target", "delete", name) // #nosec G204 -- name is a target RedundantLocalTargets read from safe's own config
	cmd.Env = EnvWithoutSafeTarget()

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("safe target delete: %w", err)
	}

	return nil
}
