package boshinventory

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// fakeGenesis writes a script that stands in for genesis. It records its
// working directory and arguments in a file beside it, writes a secret to
// stderr, and then runs body.
func fakeGenesis(t *testing.T, body string) (string, string) {
	t.Helper()

	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	path := filepath.Join(dir, "genesis")

	script := "#!/bin/sh\n" +
		"echo \"$(pwd -P)|$*\" >> '" + calls + "'\n" +
		"echo 'client secret s3cr3t at https://10.0.0.6:25555' >&2\n" +
		body

	err := os.WriteFile(path, []byte(script), 0o700) //nolint:gosec // a test script that must run
	if err != nil {
		t.Fatal(err)
	}

	return path, calls
}

// envJSON is what `bosh env --json` prints, with the fields a director
// shows beside its version.
const envJSON = `{"Tables":[{"Content":"","Header":{"name":"Name","version":"Version"},"Rows":[` +
	`{"name":"lab-mgmt","uuid":"0f0e","version":"282.0.1 (00000000)","cpi":"pve_cpi","user":"admin",` +
	`"features":"config_server: enabled"}],"Notes":null}],"Blocks":null,"Lines":["Using environment 'https://10.0.0.6:25555' as client 'admin'","Succeeded"]}`

// deploymentsJSON is what `bosh deployments --json` prints.
const deploymentsJSON = `{"Tables":[{"Content":"deployments","Header":{"name":"Name"},"Rows":[` +
	`{"name":"lab-mgmt-vault","release_s":"vault/1.0","stemcell_s":"noble/1.1","team_s":""},` +
	`{"name":"lab-ocf-bosh","release_s":"bosh/282","stemcell_s":"noble/1.1","team_s":""}],"Notes":null}],"Blocks":null,"Lines":[]}`

// TestGenesisReaderMarksItsCallsReadOnly checks that every genesis the
// reader runs carries the read-only marker, so that a build of the same
// env does not take the read for a run that changes it.
func TestGenesisReaderMarksItsCallsReadOnly(t *testing.T) {
	t.Parallel()

	name, value, _ := strings.Cut(ReadOnlyGenesis, "=")
	path, _ := fakeGenesis(t, `[ "$`+name+`" = '`+value+`' ] || exit 7
echo '`+envJSON+`'
`)

	v, err := GenesisReader{Path: path}.Version(context.Background(), t.TempDir(), "lab-mgmt")
	if err != nil || v != "282.0.1 (00000000)" {
		t.Fatalf("Version = %q, %v, want the version read by a marked genesis", v, err)
	}
}

// TestGenesisReaderAsksTheDirectorItself checks the exact command the
// reader runs, in the environment's repository, and that it reads the
// version and the deployment names from bosh's tables even after a line
// Genesis wrote first.
func TestGenesisReaderAsksTheDirectorItself(t *testing.T) {
	t.Parallel()

	path, calls := fakeGenesis(t, `case "$4" in
env) echo 'notice: a line ahead of the answer'; echo '`+envJSON+`' ;;
deployments) echo '`+deploymentsJSON+`' ;;
*) exit 9 ;;
esac
`)
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	g := GenesisReader{Path: path}

	v, err := g.Version(context.Background(), repo, "lab-mgmt")
	if err != nil || v != "282.0.1 (00000000)" {
		t.Fatalf("Version = %q, %v", v, err)
	}

	names, err := g.Deployments(context.Background(), repo, "lab-mgmt")
	if err != nil || !slices.Equal(names, []string{"lab-mgmt-vault", "lab-ocf-bosh"}) {
		t.Fatalf("Deployments = %v, %v", names, err)
	}

	b, err := os.ReadFile(calls) //nolint:gosec // the test's own file
	if err != nil {
		t.Fatal(err)
	}

	want := repo + "|lab-mgmt bosh --self env --json\n" + repo + "|lab-mgmt bosh --self deployments --json\n"
	if string(b) != want {
		t.Fatalf("genesis ran as\n%s\nwant\n%s", b, want)
	}
}

// TestGenesisReaderNeverPassesOnWhatGenesisWrote checks that a failed run,
// output that is not bosh's table, a row without the field asked for, and
// output past the bound all give ErrDirectorUnread, and that the error holds
// nothing Genesis wrote.
func TestGenesisReaderNeverPassesOnWhatGenesisWrote(t *testing.T) {
	t.Parallel()

	for name, body := range map[string]string{
		"failed":    "echo '" + envJSON + "'; exit 1\n",
		"not json":  "echo 'Using environment https://10.0.0.6:25555 as admin'\n",
		"no tables": "echo '{\"Tables\":[]}'\n",
		"no field":  "echo '{\"Tables\":[{\"Rows\":[{\"uuid\":\"x\"}]}]}'\n",
		"too long":  "echo '" + envJSON + "'; head -c 5000000 /dev/zero\n",
	} {
		path, _ := fakeGenesis(t, body)
		g := GenesisReader{Path: path}

		_, err := g.Version(context.Background(), t.TempDir(), "lab-mgmt")
		if !errors.Is(err, ErrDirectorUnread) {
			t.Errorf("%s: Version = %v, want ErrDirectorUnread", name, err)

			continue
		}

		for _, leak := range []string{"s3cr3t", "10.0.0.6", "admin"} {
			if strings.Contains(err.Error(), leak) {
				t.Errorf("%s: the error %q holds %q", name, err, leak)
			}
		}
	}
}

// TestGenesisReaderRefusesAnEnvOutOfForm checks that a name that could read
// as a flag is never passed to genesis.
func TestGenesisReaderRefusesAnEnvOutOfForm(t *testing.T) {
	t.Parallel()

	path, calls := fakeGenesis(t, "echo '"+envJSON+"'\n")
	g := GenesisReader{Path: path}

	_, err := g.Version(context.Background(), t.TempDir(), "--help")
	if !errors.Is(err, ErrDirectorUnread) {
		t.Fatalf("Version = %v", err)
	}

	if _, err := os.Stat(calls); err == nil {
		t.Fatal("genesis ran for a name out of form")
	}
}

// TestGenesisReaderAsksForADeploymentByName checks the exact command that
// asks a director for one deployment, and that only the director's own word
// for a missing one, which bosh gives with a failure, says that it is
// missing.
func TestGenesisReaderAsksForADeploymentByName(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		body string
		want bool
	}{
		"missing":       {"cat <<'JSON'\n" + askedOutput(t, answered("404", `{"code":70000,"description":"x"}`)) + "\nJSON\nexit 1\n", true},
		"hidden":        {"cat <<'JSON'\n" + askedOutput(t, answered("401", `{"code":600000,"description":"x"}`)) + "\nJSON\nexit 1\n", false},
		"held":          {"echo '{\"Blocks\":[\"name: x\"]}'\n", false},
		"no answer":     {"exit 1\n", false},
		"killed midway": {"cat <<'JSON'\n" + askedOutput(t, answered("404", `{"code":70000,"description":"x"}`)) + "\nJSON\nkill -9 $$\n", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			path, calls := fakeGenesis(t, tc.body)

			got := GenesisReader{Path: path}.Missing(context.Background(), t.TempDir(), "lab-mgmt", "lab-mgmt-shield")
			if got != tc.want {
				t.Errorf("Missing = %v, want %v", got, tc.want)
			}

			data, err := os.ReadFile(calls) //nolint:gosec // the test's own file
			if err != nil {
				t.Fatal(err)
			}

			if _, args, _ := strings.Cut(strings.TrimSpace(string(data)), "|"); args != "lab-mgmt bosh --self --deployment=lab-mgmt-shield manifest --json" {
				t.Errorf("genesis ran with %q", args)
			}
		})
	}
}
