package jobexec

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// noProcs is a host on which nothing runs.
func noProcs() ([]mgmtProc, error) { return nil, nil }

func encodeEnvContent(t *testing.T, content string) []byte {
	t.Helper()

	var buf bytes.Buffer

	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write([]byte(content)); err != nil {
		t.Fatal(err)
	}

	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}

	return []byte(base64.StdEncoding.EncodeToString(buf.Bytes()))
}

// envVerbRepo is a deployment "bosh" under git that holds one env file.
func envVerbRepo(t *testing.T, body string) string {
	t.Helper()

	root := t.TempDir()
	dir := filepath.Join(root, "bosh")

	for name, text := range map[string]string{".genesis/config": "x: 1\n", "lab.yml": body} {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	for _, args := range [][]string{{"init", "-q"}, {"add", "-A"}, {"commit", "-q", "-m", "First"}} {
		full := append([]string{"-C", dir, "-c", "user.name=Op", "-c", "user.email=op@invalid", "-c", "commit.gpgsign=false"}, args...)
		if out, err := exec.Command("git", full...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}

	return root
}

func TestEnvFilesCommitVerb(t *testing.T) {
	t.Parallel()

	const (
		before = "params:\n  size: small\n  password: hunter2hunter2\n"
		marker = "note-Zq7Lm2Xc9"
	)

	saved := "params:\n  size: " + marker + "\n  password: \"[redacted]\"\n"
	whole := encodeEnvContent(t, saved)

	for name, tc := range map[string]struct {
		input []byte
		want  string
		code  string
	}{
		"saves":                  {input: whole, want: "params:\n  size: " + marker + "\n  password: hunter2hunter2\n"},
		"refuses a cut line":     {input: whole[:len(whole)-8], want: before, code: codeEnvContentInvalid},
		"refuses a plain line":   {input: []byte("params:"), want: before, code: codeEnvContentInvalid},
		"refuses a stale base":   {input: whole, want: before, code: "ENVFILE_CHANGED"},
		"refuses a large bundle": {input: encodeEnvContent(t, strings.Repeat("a", 4*EnvFileMaxBytes)), want: before, code: "ENVFILE_TOO_LARGE"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			e := EnvFiles{Root: envVerbRepo(t, before)}
			read, err := e.Read(context.Background(), EnvFileRequest{Path: "bosh/lab.yml"})
			if err != nil {
				t.Fatal(err)
			}

			env := map[string]string{
				envFilePathKey: "bosh/lab.yml", envFileBaseKey: read.SHA256,
				envFileSubjectKey: "Grow the lab", envFileAuthorKey: "u-1",
			}

			if tc.code == "ENVFILE_CHANGED" {
				env[envFileBaseKey] = "sha256:" + strings.Repeat("0", 64)
			}

			j, out := newTestJob(t)
			j.input = tc.input

			exit, err := commitEnvFile(context.Background(), j, e, envLocks{stateHome: t.TempDir(), procs: noProcs, self: os.Getpid()}, func(k string) string { return env[k] })
			if err != nil && !errors.Is(err, ErrCanceled) {
				t.Fatal(err)
			}

			got, err := os.ReadFile(filepath.Join(e.Root, "bosh", "lab.yml"))
			if err != nil || string(got) != tc.want {
				t.Fatalf("file %q, %v, want %q", got, err, tc.want)
			}

			if (exit == 0) != (tc.code == "") || !strings.Contains(out.String(), tc.code) {
				t.Fatalf("exit %d, stream %s, want code %q", exit, out.String(), tc.code)
			}

			for _, secret := range []string{marker, "hunter2", string(tc.input)} {
				if strings.Contains(out.String(), secret) {
					t.Fatal("the job's stream carries the file")
				}
			}
		})
	}
}

// A save asked for by a signed job runs in a verb process of its own, which
// reads the save's env from what the wrapper passes it.
func TestAJobSavesAnEnvFile(t *testing.T) {
	t.Parallel()

	const (
		before = "params:\n  size: small\n"
		saved  = "params:\n  size: large\n"
	)

	e := EnvFiles{Root: envVerbRepo(t, before)}

	read, err := e.Read(context.Background(), EnvFileRequest{Path: "bosh/lab.yml"})
	if err != nil {
		t.Fatal(err)
	}

	req := goodRequest()
	req.Verb = verbEnvFilesCommit
	req.Env = map[string]string{
		envFilePathKey: "bosh/lab.yml", envFileBaseKey: read.SHA256,
		envFileSubjectKey: "Grow the lab", envFileAuthorKey: "u-1",
	}

	rc := newRun(t, storeWith(t, liveRecord()), spoolRoot(t), signedRequest(t, req))
	line := append(mustMarshal(t, signedRequest(t, req)), '\n')
	rc.opts.Stdin = bytes.NewReader(append(append(line, encodeEnvContent(t, saved)...), '\n'))
	rc.opts.start = reexec{env: []string{envDeploymentsDir + "=" + e.Root}}.start

	err = rc.run(t)
	if err != nil {
		t.Fatalf("Run: %v\n%s", err, rc.stdout)
	}

	got, err := os.ReadFile(filepath.Join(e.Root, "bosh", "lab.yml"))
	if err != nil || string(got) != saved {
		t.Fatalf("file %q, %v, want %q\n%s", got, err, saved, rc.stdout)
	}
}

func TestOnlyTheSaveTakesALongInputLine(t *testing.T) {
	t.Parallel()

	run := verbs[verbEnvFilesCommit].run

	for name, want := range map[string]bool{verbEnvFilesCommit: true, "other.verb": false} {
		var errs []error

		registerVerb(map[string]verb{}, &errs, verb{
			name: name, cancelBudget: 1, run: run, input: verbInput{max: envInputMax, code: codeEnvContentInvalid},
		})

		if (len(errs) == 0) != want {
			t.Errorf("verb %s with a %d byte line: %v", name, envInputMax, errs)
		}
	}
}
