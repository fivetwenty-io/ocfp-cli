package vault

import (
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// genesisDeclaredEnv is the pattern Genesis 3.2 uses to read an env
// file's genesis.env from its text, before it parses any YAML. It takes
// the value only from a key indented by exactly two spaces under a
// block-style genesis: key, so a file indented any other way declares
// no environment as far as Genesis can tell, and every command on it
// stops.
var genesisDeclaredEnv = regexp.MustCompile(`(?m)^genesis: *\r?\n\r?  (?:.*\r?\n\r?  )*env:\s+(\S*)`)

// TestRenderedEnvFileDeclaresItsEnvToGenesis renders an env file of each
// shape the CLI writes, with every optional block present, and requires
// Genesis's own text reader to find exactly one genesis.env, equal to
// the rendered environment's name.
func TestRenderedEnvFileDeclaresItsEnvToGenesis(t *testing.T) {
	cases := []struct {
		name string
		opts WriteEnvFileV32Opts
		want string
	}{
		{
			name: "create-env director with every block",
			opts: WriteEnvFileV32Opts{
				Path: "unused.yml", EnvName: "mgmt", UseCreateEnv: true,
				Bloc: "ocfp-pve-dc1", IAAS: "pve", Kit: "bosh",
				Features:     []string{"ocfp", "internal-db"},
				Params:       map[string]any{"ocfp_bloc": "ocfp-pve-dc1", "pve_director_cpu": 4},
				CPIOverrides: map[string]any{"pve_node": "node-0", "pve_port": 8006},
			},
			want: "ocfp-pve-dc1-mgmt",
		},
		{
			name: "plain deployment",
			opts: WriteEnvFileV32Opts{Path: "unused.yml", EnvName: "ocf", Bloc: "ocfp-aws-us-east-1", Kit: "cf"},
			want: "ocfp-aws-us-east-1-ocf",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body, err := RenderEnvFileV32(tc.opts)
			require.NoError(t, err)

			matches := genesisDeclaredEnv.FindAllStringSubmatch(string(body), -1)
			require.Len(t, matches, 1, "Genesis finds no single genesis.env in:\n%s", body)
			assert.Equal(t, tc.want, matches[0][1])
		})
	}
}
