package jobexec

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	yaml "github.com/fivetwenty-io/ocfp-cli/internal/yamlsafe"
)

// blocStepDNSAliases is the step that gives a director the bloc's runtime
// config of bosh-dns aliases, before the step's verb deploys anything that
// needs them.
const blocStepDNSAliases = "dns-aliases"

// ensureDNSAliases gives the director that the run's env reaches the
// runtime config rc, through `genesis <env> bosh`, and first the release of
// the config's job, which the director needs before it takes the config. A
// director that holds the release's version, or a copy of the config that
// reads as the same YAML as rc, is left alone, so a run that changes
// nothing writes nothing. Bosh applies the config to each deployment when
// that deployment next deploys. A genesis run that fails is a refusal with
// code, and director names the director in the step's messages.
func (x *blocRun) ensureDNSAliases(ctx context.Context, rc blocenv.RenderedDNSAliases, director, code string) (string, error) {
	uploaded, err := x.ensureDNSAliasesRelease(ctx, rc.Release, director, code)
	if err != nil {
		return "", err
	}

	gave := ""
	if uploaded {
		gave = fmt.Sprintf(" from release %s/%s, which it now holds", rc.Release.Name, rc.Release.Version)
	}

	held, err := x.heldDNSAliases(ctx, rc.Name, code)
	if err != nil {
		return "", err
	}

	aliased := strings.Join(rc.Domains, ", ")

	if held != nil && sameYAML(*held, rc.Body) {
		return fmt.Sprintf("%s already holds runtime config %s, which aliases %s%s", director, rc.Name, aliased, gave), nil
	}

	file, done, err := dnsAliasesFile(rc.Name+".yml", rc.Body)
	if err != nil {
		return "", err
	}

	defer done()

	exit, err := x.runGenesis(ctx, blocStepDNSAliases, nil, "bosh", "update-config", "-n", "--type=runtime", "--name="+rc.Name, file)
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

	return fmt.Sprintf("%s %s runtime config %s, which aliases %s%s, and each deployment takes it on its next deploy", director, verb, rc.Name, aliased, gave), nil
}

// ensureDNSAliasesRelease gives the director rel unless it holds rel's
// version already, and reports whether it gave it.
func (x *blocRun) ensureDNSAliasesRelease(ctx context.Context, rel blocenv.DNSAliasesRelease, director, code string) (bool, error) {
	rows, exit, err := x.boshList(ctx, blocStepDNSAliases, "releases")
	if err != nil {
		return false, err
	}

	if exit != 0 {
		return false, mgmtenv.Refuse(code, "genesis bosh releases exited %d for %s; the job's log holds its output%s", exit, x.rendered.Env, x.fatalNote())
	}

	// bosh marks a version that a deployment uses with a trailing star.
	if slices.ContainsFunc(rows, func(r map[string]any) bool {
		return rowString(r, "name") == rel.Name && strings.TrimSuffix(rowString(r, "version"), "*") == rel.Version
	}) {
		return false, nil
	}

	file, done, err := dnsAliasesFile(rel.Name+"-"+rel.Version+".tgz", rel.Tarball)
	if err != nil {
		return false, err
	}

	defer done()

	exit, err = x.runGenesis(ctx, blocStepDNSAliases, nil, "bosh", "upload-release", "-n", file)
	if err != nil {
		return false, err
	}

	if exit != 0 {
		return false, mgmtenv.Refuse(code, "genesis bosh upload-release exited %d while giving %s release %s/%s for %s; the job's log holds its output", exit, director, rel.Name, rel.Version, x.rendered.Env)
	}

	return true, nil
}

// dnsAliasesFile writes body to a file named name in a directory of its
// own, and returns its path and a func that removes the directory.
func dnsAliasesFile(name string, body []byte) (string, func(), error) {
	dir, err := os.MkdirTemp("", "ocfp-dns-aliases-")
	if err != nil {
		return "", nil, stepFailed(fmt.Errorf("make a directory for %s: %w", name, err))
	}

	done := func() { _ = os.RemoveAll(dir) }
	file := filepath.Join(dir, name)

	err = os.WriteFile(file, body, 0o600)
	if err != nil {
		done()

		return "", nil, stepFailed(fmt.Errorf("write %s: %w", name, err))
	}

	return file, done, nil
}

// sameYAML reports whether held and body read as the same YAML. The director
// returns a config in its own form, with a document marker and its keys
// sorted, so the text differs from what it was given. A held copy that does
// not parse is not body.
func sameYAML(held string, body []byte) bool {
	var a, b any

	if yaml.Unmarshal([]byte(held), &a) != nil || yaml.Unmarshal(body, &b) != nil {
		return false
	}

	return reflect.DeepEqual(normalYAML(a), normalYAML(b))
}

// normalYAML is v with every map keyed by string and every scalar as its
// text, so that a number and the same number written another way compare
// equal.
func normalYAML(v any) any {
	switch v := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, e := range v {
			out[k] = normalYAML(e)
		}

		return out
	case map[any]any:
		out := make(map[string]any, len(v))
		for k, e := range v {
			out[fmt.Sprint(k)] = normalYAML(e)
		}

		return out
	case []any:
		out := make([]any, len(v))
		for i, e := range v {
			out[i] = normalYAML(e)
		}

		return out
	case nil:
		return nil
	default:
		return fmt.Sprint(v)
	}
}

// heldDNSAliases returns the content of the director's runtime config of
// name, or nil when the director holds none.
func (x *blocRun) heldDNSAliases(ctx context.Context, name, code string) (*string, error) {
	rows, exit, err := x.boshList(ctx, blocStepDNSAliases, "configs", "--type=runtime", "--name="+name)
	if err != nil {
		return nil, err
	}

	if exit != 0 {
		return nil, mgmtenv.Refuse(code, "genesis bosh configs exited %d for %s; the job's log holds its output%s", exit, x.rendered.Env, x.fatalNote())
	}

	if !slices.ContainsFunc(rows, func(r map[string]any) bool { return isRuntimeConfig(r, name) }) {
		return nil, nil //nolint:nilnil // no config is not an error
	}

	rows, exit, err = x.boshList(ctx, blocStepDNSAliases, "config", "--type=runtime", "--name="+name)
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
