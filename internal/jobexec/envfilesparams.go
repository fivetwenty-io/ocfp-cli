package jobexec

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"

	yaml "github.com/fivetwenty-io/ocfp-cli/internal/yamlsafe"
)

// envInheritLimit bounds how many files one environment's chain may hold.
const envInheritLimit = 32

// envName is the name of an environment, or of a file it inherits.
var envName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// EnvParam is one param of an environment and the file that set it.
type EnvParam struct {
	Key   string `json:"key"`
	Value string `json:"value"`
	File  string `json:"file"`
}

// EnvParams is the params of an environment as its files set them. Graft
// operators are shown as written, and a list is one value.
type EnvParams struct {
	Env      string     `json:"env"`
	Chain    []string   `json:"chain"`
	Ops      []string   `json:"ops"`
	Withheld []string   `json:"withheld"`
	Params   []EnvParam `json:"params"`
}

// envDoc is one masked file of a chain.
type envDoc struct {
	path     string
	docs     []any
	withheld bool
}

// lookup returns the value at keys in an ordered map.
func lookup(v any, keys ...string) any {
	for _, k := range keys {
		m, ok := v.(yaml.MapSlice)
		if !ok {
			return nil
		}

		v = nil

		for _, item := range m {
			if fmt.Sprint(item.Key) == k {
				v = item.Value
			}
		}
	}

	return v
}

func stringList(v any) []string {
	list, _ := v.([]any)

	var out []string

	for _, e := range list {
		if s, ok := e.(string); ok {
			out = append(out, s)
		}
	}

	return out
}

// loadEnvDoc reads one file of a chain, masked, and reports whether it is
// there.
func loadEnvDoc(root *os.Root, p string) (envDoc, bool, error) {
	body, err := readEnvFile(root, p)
	if EnvFileCode(err) == errEnvNotFound.code {
		return envDoc{}, false, nil
	}

	if err != nil {
		return envDoc{}, false, err
	}

	m := maskEnvFile(body)
	if m.withheld {
		return envDoc{path: p, withheld: true}, true, nil
	}

	docs, err := envDocuments([]byte(m.text))
	if err != nil {
		return envDoc{path: p, withheld: true}, true, nil //nolint:nilerr // a file that does not parse is withheld
	}

	return envDoc{path: p, docs: docs}, true, nil
}

// flatten sets in params each leaf of v under key.
func flatten(v any, key, file string, params map[string]EnvParam) {
	if m, ok := v.(yaml.MapSlice); ok && len(m) > 0 {
		for _, item := range m {
			k := fmt.Sprint(item.Key)
			if key != "" {
				k = key + "." + k
			}

			flatten(item.Value, k, file, params)
		}

		return
	}

	if key == "" {
		return
	}

	text, ok := v.(string)
	if !ok {
		b, err := json.Marshal(v)
		if err != nil {
			b = []byte(fmt.Sprint(v))
		}

		text = string(b)
	}

	// A map replaces a plain value and a plain value replaces a map.
	for k := range params {
		if strings.HasPrefix(k, key+".") || strings.HasPrefix(key, k+".") {
			delete(params, k)
		}
	}

	params[key] = EnvParam{Key: key, Value: text, File: file}
}

// envChain reads the files of an environment's hyphenated chain, each after
// the files it inherits.
func envChain(root *os.Root, deployment, env string) ([]envDoc, error) {
	var (
		chain []envDoc
		seen  = map[string]bool{}
		add   func(name string) error
	)

	add = func(name string) error {
		if seen[name] || !envName.MatchString(name) || len(seen) == envInheritLimit {
			return nil
		}

		seen[name] = true

		doc, ok, err := loadEnvDoc(root, path.Join(deployment, name+".yml"))
		if err != nil || !ok {
			return err
		}

		for _, d := range doc.docs {
			for _, parent := range stringList(lookup(d, "genesis", "inherits")) {
				err := add(parent)
				if err != nil {
					return err
				}
			}
		}

		chain = append(chain, doc)

		return nil
	}

	parts := strings.Split(env, "-")
	for i := range parts {
		err := add(strings.Join(parts[:i+1], "-"))
		if err != nil {
			return nil, err
		}
	}

	return chain, nil
}

// envOps reads the ops files that the chain's kit.features name.
func envOps(root *os.Root, deployment string, chain []envDoc) ([]envDoc, error) {
	var (
		features []string
		out      []envDoc
	)

	for _, doc := range chain {
		for _, d := range doc.docs {
			if f := stringList(lookup(d, "kit", "features")); f != nil {
				features = f
			}
		}
	}

	for _, f := range features {
		if !envName.MatchString(f) {
			continue
		}

		doc, ok, err := loadEnvDoc(root, path.Join(deployment, envOpsDir, f+".yml"))
		if err != nil {
			return nil, err
		}

		if ok {
			out = append(out, doc)
		}
	}

	return out, nil
}

// Params returns the params of one environment from the files of its
// hyphenated chain, the files those inherit, and the ops files that its
// kit.features name.
func (e EnvFiles) Params(_ context.Context, req EnvFileRequest) (EnvParams, error) {
	out := EnvParams{Env: req.Env, Chain: []string{}, Ops: []string{}, Withheld: []string{}, Params: []EnvParam{}}
	if !envName.MatchString(req.Env) || !envName.MatchString(req.Deployment) {
		return out, errEnvPath
	}

	root, _, err := e.open()
	if err != nil {
		return out, err
	}

	if root == nil {
		return out, errEnvNotFound
	}
	defer func() { _ = root.Close() }()

	chain, err := envChain(root, req.Deployment, req.Env)
	if err != nil {
		return out, err
	}

	if len(chain) == 0 || chain[len(chain)-1].path != path.Join(req.Deployment, req.Env+".yml") {
		return out, errEnvNotFound
	}

	for _, doc := range chain {
		out.Chain = append(out.Chain, doc.path)
	}

	ops, err := envOps(root, req.Deployment, chain)
	if err != nil {
		return out, err
	}

	for _, doc := range ops {
		out.Ops = append(out.Ops, doc.path)
	}

	chain = append(chain, ops...)

	params := map[string]EnvParam{}

	for _, doc := range chain {
		if doc.withheld {
			out.Withheld = append(out.Withheld, doc.path)
		}

		for _, d := range doc.docs {
			flatten(lookup(d, "params"), "", doc.path, params)
		}
	}

	for _, p := range params {
		out.Params = append(out.Params, p)
	}

	slices.SortFunc(out.Params, func(a, b EnvParam) int { return strings.Compare(a.Key, b.Key) })

	return out, nil
}
