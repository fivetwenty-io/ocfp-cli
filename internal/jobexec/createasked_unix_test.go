//go:build unix

package jobexec

import (
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
)

// fakeAsked is how the fakes of genesis answer bosh for one deployment by
// name: with what the file asked holds, or else that the director has no
// such deployment.
const fakeAsked = `asked() {
	case "$1" in --deployment=*) ;; *) return 0 ;; esac
	if [ -f "$out/asked" ]; then cat "$out/asked"; exit 1; fi
	cat <<JSON
{"Lines":["Finding deployment 'x':\n Director responded with non-successful status code '404' response '{\"code\":70000,\"description\":\"Deployment 'x' doesn't exist\"}\\n'"]}
JSON
	exit 1
}`

// askedCreate is a create of one deployment that its director's list leaves
// out, on a host that holds every marker and record of it.
type askedCreate struct {
	question       string
	hidden, unread string
	fake           *blocFake
	run            func(t *testing.T) (int, mgmtRecords)
}

// askedCreates gives a fresh host for each create, by the verb's name.
func askedCreates() map[string]func(t *testing.T) askedCreate {
	return map[string]func(t *testing.T) askedCreate{
		verbVaultMgmtCreate: func(t *testing.T) askedCreate {
			t.Helper()

			f := vaultFakeWith(t)
			f.write(t, "deployments.json", rows())

			return askedCreate{
				question: "bosh --deployment=" + testVaultDeployment + " manifest --json",
				hidden:   blocenv.CodeVaultStateUnknown, unread: mgmtenv.CodeEnvLoadFailed, fake: f.blocFake,
				run: func(t *testing.T) (int, mgmtRecords) { t.Helper(); return runVault(t, f) },
			}
		},
		verbOCFCreate: func(t *testing.T) askedCreate {
			t.Helper()

			f := ocfFakeWith(t)
			f.write(t, "parent-deployments.json", rows())

			return askedCreate{
				question: "bosh --parent --deployment=" + testOCFDeployment + " manifest --json",
				hidden:   blocenv.CodeOCFStateMissing, unread: mgmtenv.CodeEnvLoadFailed, fake: f.blocFake,
				run: func(t *testing.T) (int, mgmtRecords) { t.Helper(); return runOCF(t, f) },
			}
		},
		verbCFCreate: func(t *testing.T) askedCreate {
			t.Helper()

			f := cfFakeWith(t)
			f.write(t, "deployments.json", rows())

			return askedCreate{
				question: "bosh --deployment=" + testCFDeploy + " manifest --json",
				hidden:   blocenv.CodeCFStateMissing, unread: blocenv.CodeCFPreflightFailed, fake: f.blocFake,
				run: func(t *testing.T) (int, mgmtRecords) { t.Helper(); return runCF(t, f, verbCFCreate) },
			}
		},
	}
}

// kept are the contents of every file of the host's state but its locks.
func (f *blocFake) kept(t *testing.T) map[string]string {
	t.Helper()

	out := map[string]string{}

	err := filepath.WalkDir(f.state, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() || d.Name() == "lock" {
			return err
		}

		b, err := os.ReadFile(p)
		out[p] = string(b)

		return err
	})
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}

	return out
}

// A director leaves what the login may not read out of its list. So a create
// asks for its deployment by name, and only the director's word that it has
// none lets the create go on.
func TestCreatesRefuseADeploymentTheDirectorDoesNotSettle(t *testing.T) {
	t.Parallel()

	const (
		tooSlow  = `{"Lines":["Finding deployment 'x': Performing request GET '/deployments/x': net/http: timeout awaiting response headers"]}`
		manifest = `{"Tables":null,"Blocks":["name: x\n"],"Lines":["Succeeded"]}`
	)

	for verb, host := range askedCreates() {
		for name, c := range map[string]struct {
			answer string
			hidden bool
		}{
			"hidden":            {askedHidden, true},
			"another 404":       {askedNoCode, false},
			"director is down":  {askedDown, false},
			"no answer in time": {tooSlow, false},
			"a manifest":        {manifest, false},
			"no output":         {"", false},
		} {
			for _, marked := range []bool{false, true} {
				if marked {
					name += ", with records"
				}

				t.Run(verb+"/"+name, func(t *testing.T) {
					t.Parallel()

					h := host(t)
					h.fake.write(t, "asked", c.answer)

					if marked {
						h.mark(t, verb)
					}

					before := h.fake.kept(t)

					want := h.unread
					if c.hidden {
						want = h.hidden
					}

					code, got := h.run(t)
					wantRefused(t, code, got, blocStepPreflight, want)

					msg := got.finished(blocStepPreflight).Message
					if c.hidden != strings.Contains(msg, "may not read it") || !strings.Contains(msg, verb+" again") {
						t.Errorf("the refusal says %q", msg)
					}

					if after := h.fake.kept(t); !maps.Equal(before, after) {
						t.Errorf("the host's state went from %q to %q", before, after)
					}

					if calls := h.fake.calls(t); !slices.Contains(calls, h.question) || slices.Contains(calls, "deploy --yes --redact") {
						t.Errorf("genesis calls %q, want %q and no deploy", calls, h.question)
					}

					if logs := strings.Join(got.logs, "\n"); strings.Contains(logs, "name: x") || strings.Contains(logs, "bosh.admin") {
						t.Errorf("the job's log holds the director's answer: %q", logs)
					}
				})
			}
		}
	}
}

// mark gives the host every marker and record of the create's deployment.
func (h askedCreate) mark(t *testing.T, verb string) {
	t.Helper()

	dir, env, dep := "vault", testBlocBloc+"-mgmt", testVaultDeployment

	switch verb {
	case verbOCFCreate:
		dir, env, dep = "ocf", testBlocBloc+"-ocf", testOCFDeployment
	case verbCFCreate:
		dir, env, dep = "cf", testBlocBloc+"-ocf", testCFDeploy
	}

	state := filepath.Join(h.fake.state, dir, env)
	must(t, os.MkdirAll(state, 0o700))
	must(t, os.WriteFile(filepath.Join(state, "gate-passed"), nil, 0o600))
	must(t, os.WriteFile(filepath.Join(state, updatePendingFile), nil, 0o600))
	must(t, os.WriteFile(filepath.Join(state, startedFile), []byte(`{"verb":"`+verb+`","deployment":"`+dep+`"}`+"\n"), 0o600))
}

// With the director's word that the deployment isn't there, the create goes
// on. It asks once, right after the list.
func TestCreatesGoOnOnceTheDirectorHasNoDeployment(t *testing.T) {
	t.Parallel()

	for verb, host := range askedCreates() {
		t.Run(verb, func(t *testing.T) {
			t.Parallel()

			h := host(t)

			code, got := h.run(t)
			if code != 0 {
				t.Fatalf("exit code %d: %q", code, got.logs)
			}

			calls := h.fake.calls(t)
			asked := slices.Index(calls, h.question)

			if asked < 1 || !strings.HasSuffix(calls[asked-1], "deployments --json") || slices.Index(calls, "deploy --yes --redact") < asked {
				t.Errorf("genesis calls %q, want %q between the list and the deploy", calls, h.question)
			}

			if slices.Contains(calls[asked+1:], h.question) {
				t.Errorf("genesis calls %q ask more than once", calls)
			}
		})
	}
}
