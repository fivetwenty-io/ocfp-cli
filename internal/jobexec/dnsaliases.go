package jobexec

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
)

// blocStepDNSAliases is the step that gives a director the bloc's runtime
// config of bosh-dns aliases, before the step's verb deploys anything that
// needs them.
const blocStepDNSAliases = "dns-aliases"

// ensureDNSAliases gives the director that the run's env reaches the
// runtime config rc, through `genesis <env> bosh`. A director whose copy of
// the config already matches rc is left alone, so a run that changes
// nothing writes nothing. Bosh applies the config to each deployment when
// that deployment next deploys. A genesis run that fails is a refusal with
// code, and director names the director in the step's messages.
func (x *blocRun) ensureDNSAliases(ctx context.Context, rc blocenv.RenderedDNSAliases, director, code string) (string, error) {
	held, err := x.heldDNSAliases(ctx, rc.Name, code)
	if err != nil {
		return "", err
	}

	aliased := strings.Join(rc.Domains, ", ")

	if held != nil && strings.TrimSpace(*held) == strings.TrimSpace(string(rc.Body)) {
		return fmt.Sprintf("%s already holds runtime config %s, which aliases %s", director, rc.Name, aliased), nil
	}

	dir, err := os.MkdirTemp("", "ocfp-dns-aliases-")
	if err != nil {
		return "", stepFailed(fmt.Errorf("make a directory for runtime config %s: %w", rc.Name, err))
	}

	defer func() { _ = os.RemoveAll(dir) }()

	file := filepath.Join(dir, rc.Name+".yml")

	err = os.WriteFile(file, rc.Body, 0o600)
	if err != nil {
		return "", stepFailed(fmt.Errorf("write runtime config %s: %w", rc.Name, err))
	}

	exit, err := x.runGenesis(ctx, blocStepDNSAliases, nil, "bosh", "update-config", "-n", "--type", "runtime", "--name", rc.Name, file)
	if err != nil {
		return "", err
	}

	if exit != 0 {
		return "", mgmtenv.Refuse(code, "genesis bosh update-config exited %d while giving %s runtime config %s for %s; the job's log holds its output", exit, director, rc.Name, x.rendered.Env)
	}

	verb := "now holds"
	if held != nil {
		verb = "holds the changed"
	}

	return fmt.Sprintf("%s %s runtime config %s, which aliases %s, and each deployment takes it on its next deploy", director, verb, rc.Name, aliased), nil
}

// heldDNSAliases returns the content of the director's runtime config of
// name, or nil when the director holds none.
func (x *blocRun) heldDNSAliases(ctx context.Context, name, code string) (*string, error) {
	rows, exit, err := x.boshList(ctx, blocStepDNSAliases, "configs", "--type", "runtime", "--name", name)
	if err != nil {
		return nil, err
	}

	if exit != 0 {
		return nil, mgmtenv.Refuse(code, "genesis bosh configs exited %d for %s; the job's log holds its output%s", exit, x.rendered.Env, x.fatalNote())
	}

	if !slices.ContainsFunc(rows, func(r map[string]any) bool { return isRuntimeConfig(r, name) }) {
		return nil, nil //nolint:nilnil // no config is not an error
	}

	rows, exit, err = x.boshList(ctx, blocStepDNSAliases, "config", "--type", "runtime", "--name", name)
	if err != nil {
		return nil, err
	}

	if exit != 0 {
		return nil, mgmtenv.Refuse(code, "genesis bosh config exited %d for %s; the job's log holds its output%s", exit, x.rendered.Env, x.fatalNote())
	}

	// A copy that cannot be read is held but unknown, so it is uploaded
	// again, which the director keeps as a new version only if it differs.
	content := ""
	if len(rows) == 1 {
		content = rowString(rows[0], "content")
	}

	return &content, nil
}

// isRuntimeConfig reports whether a row of bosh configs is the runtime
// config of name.
func isRuntimeConfig(r map[string]any, name string) bool {
	return rowString(r, "type") == "runtime" && rowString(r, "name") == name
}
