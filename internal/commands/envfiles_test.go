package commands

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/jobexec"
)

func TestEnvFilesCommandAnswersOneLine(t *testing.T) {
	t.Parallel()

	root := t.TempDir()

	for name, body := range map[string]string{"bosh/.genesis/config": "a: 1\n", "bosh/lab.yml": "password: hunter2hunter2\n"} {
		p := filepath.Join(root, name)

		err := os.MkdirAll(filepath.Dir(p), 0o750)
		if err != nil {
			t.Fatal(err)
		}

		err = os.WriteFile(p, []byte(body), 0o600)
		if err != nil {
			t.Fatal(err)
		}
	}

	run := func(stdin string, args ...string) string {
		cmd := newEnvFilesCmd(jobexec.EnvFiles{Root: root})

		var out bytes.Buffer

		cmd.SetIn(strings.NewReader(stdin))
		cmd.SetOut(&out)
		cmd.SetArgs(args)

		err := cmd.Execute()
		if err != nil {
			t.Fatal(err)
		}

		return out.String()
	}

	if got := run("", "list", "--output", "json"); !strings.HasPrefix(got, `{"ok":{"files":[{"path":"bosh/lab.yml"`) {
		t.Errorf("list = %s", got)
	}

	got := run(`{"path":"bosh/lab.yml"}`, "read", "--output", "json")
	if strings.Contains(got, "hunter2") || !strings.Contains(got, "[redacted]") || strings.Count(got, "\n") != 1 {
		t.Errorf("read = %s", got)
	}

	for stdin, want := range map[string]string{
		`{"path":"../x.yml"}`: `{"code":"ENVFILE_PATH_INVALID"}` + "\n",
		`{"path":"a","x":1}`:  `{"code":"ENVFILE_REQUEST_INVALID"}` + "\n",
		`not json`:            `{"code":"ENVFILE_REQUEST_INVALID"}` + "\n",
	} {
		if got := run(stdin, "read"); got != want {
			t.Errorf("read %s = %s", stdin, got)
		}
	}
}
