package boshinventory

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

// errFake is the failure a fake reader gives.
var errFake = errors.New("dial https://10.0.0.6:25555 as admin: refused")

// fakeReader answers from tables kept in memory and records whom it asked.
type fakeReader struct {
	versions    map[string]string
	deployments map[string][]string
	asked       []string

	// unsettled are the deployments that the director does not say it lacks,
	// and named the ones it was asked for by name, as <dir>/<env> <name>.
	unsettled []string
	mu        sync.Mutex
	named     []string
}

func (f *fakeReader) Missing(_ context.Context, dir, env, deployment string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.named = append(f.named, filepath.Base(dir)+"/"+env+" "+deployment)

	return !slices.Contains(f.unsettled, deployment)
}

func (f *fakeReader) Version(_ context.Context, dir, env string) (string, error) {
	f.asked = append(f.asked, filepath.Base(dir)+"/"+env)

	v, ok := f.versions[env]
	if !ok {
		return "", errFake
	}

	return v, nil
}

func (f *fakeReader) Deployments(_ context.Context, _, env string) ([]string, error) {
	d, ok := f.deployments[env]
	if !ok {
		return nil, errFake
	}

	return d, nil
}

// writeFile writes body to path under root, making its directories.
func writeFile(t *testing.T, root, path, body string) {
	t.Helper()

	full := filepath.Join(root, filepath.FromSlash(path))

	err := os.MkdirAll(filepath.Dir(full), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(full, []byte(body), 0o600)
	if err != nil {
		t.Fatal(err)
	}
}

// envFile is an environment file that declares name.
func envFile(name string) string {
	return "---\nkit:\n  name: x\ngenesis:\n  env: " + name + "\n  secrets_path: (( concat genesis.env \"/x\" ))\nparams: {}\n"
}

// labDeployments lays out a deployments directory with a director repo, a
// vault repo, and a cf repo, plus files and directories that are not
// environments.
func labDeployments(t *testing.T) string {
	t.Helper()

	root := t.TempDir()

	writeFile(t, root, "bosh/.genesis/config", "---\ndeployment_type: bosh\nversion: 2\n")
	writeFile(t, root, "bosh/lab-mgmt.yml", envFile("lab-mgmt"))
	writeFile(t, root, "bosh/lab-ocf.yml", envFile("lab-ocf"))
	writeFile(t, root, "bosh/lab.yml", "---\nkit:\n  name: bosh\n  version: 4.1.0\n")
	writeFile(t, root, "bosh/bosh.yml", "---\ncloud_provider:\n  mbus: https://mbus:((p))@((ip)):6868\n")
	writeFile(t, root, "bosh/renamed.yml", envFile("lab-other"))
	writeFile(t, root, "bosh/.hidden.yml", envFile(".hidden"))
	writeFile(t, root, "vault/.genesis/config", "deployment_type: vault\n")
	writeFile(t, root, "vault/lab-mgmt.yml", envFile("lab-mgmt"))
	writeFile(t, root, "cf/.genesis/config", "deployment_type: cf\n")
	writeFile(t, root, "cf/lab-ocf.yml", envFile("lab-ocf"))
	writeFile(t, root, "notes/lab-mgmt.yml", envFile("lab-mgmt"))
	writeFile(t, root, "untyped/.genesis/config", "version: 2\n")
	writeFile(t, root, "untyped/lab-mgmt.yml", envFile("lab-mgmt"))
	writeFile(t, root, "README.md", "not a repository\n")

	return root
}

// TestReadListsTheDirectorsAndTheirDeployments checks that the directors are
// the environments of the bosh repository that declare their own name, that
// each carries the version and the deployments its director answers, and
// that a deployment belongs to the environment whose name and repository
// type make its name.
func TestReadListsTheDirectorsAndTheirDeployments(t *testing.T) {
	t.Parallel()

	r := &fakeReader{
		versions: map[string]string{"lab-mgmt": "282.0.1 (00000000)", "lab-ocf": "282.0.1 (00000000)"},
		deployments: map[string][]string{
			"lab-mgmt": {"lab-mgmt-vault", "lab-ocf-bosh", "lab-mgmt-vault", "hand-made"},
			"lab-ocf":  {"lab-ocf-cf", "lab-ocf-vault"},
		},
	}

	inv, err := Read(context.Background(), Options{DeploymentsDir: labDeployments(t), Reader: r})
	if err != nil {
		t.Fatal(err)
	}

	got, err := json.Marshal(inv)
	if err != nil {
		t.Fatal(err)
	}

	want := `{"directors":[` +
		`{"name":"lab-mgmt","version":"282.0.1 (00000000)","deployments":[` +
		`{"name":"hand-made","environment":""},` +
		`{"name":"lab-mgmt-vault","environment":"lab-mgmt"},` +
		`{"name":"lab-ocf-bosh","environment":"lab-ocf"}]},` +
		`{"name":"lab-ocf","version":"282.0.1 (00000000)","deployments":[` +
		`{"name":"lab-ocf-cf","environment":"lab-ocf"},` +
		`{"name":"lab-ocf-vault","environment":""}]}]}`

	if string(got) != want {
		t.Fatalf("the inventory is\n%s\nwant\n%s", got, want)
	}

	slices.Sort(r.asked)

	if !slices.Equal(r.asked, []string{"bosh/lab-mgmt", "bosh/lab-ocf"}) {
		t.Fatalf("the reader was asked about %v", r.asked)
	}
}

// TestReadLeavesOutADirectorItCannotRead checks that a director whose read
// fails is left out and named to Skipped, and that the error never reaches
// the inventory.
func TestReadLeavesOutADirectorItCannotRead(t *testing.T) {
	t.Parallel()

	r := &fakeReader{
		versions:    map[string]string{"lab-mgmt": "282.0.1", "lab-ocf": "282.0.1"},
		deployments: map[string][]string{"lab-mgmt": {}},
	}

	var skipped []string

	inv, err := Read(context.Background(), Options{
		DeploymentsDir: labDeployments(t),
		Reader:         r,
		Skipped:        func(env string) { skipped = append(skipped, env) },
	})
	if err != nil {
		t.Fatal(err)
	}

	if len(inv.Directors) != 1 || inv.Directors[0].Name != "lab-mgmt" || inv.Directors[0].Deployments == nil {
		t.Fatalf("the inventory is %+v", inv)
	}

	if !slices.Equal(skipped, []string{"lab-ocf"}) {
		t.Fatalf("the skipped directors are %v", skipped)
	}
}

// TestReadRefusesWhenNoDirectorCanBeRead checks that a host whose directors
// all fail to answer gives an error, so an empty inventory never stands in
// for directors that could not be reached, and that the error names nothing
// a director's read gave.
func TestReadRefusesWhenNoDirectorCanBeRead(t *testing.T) {
	t.Parallel()

	_, err := Read(context.Background(), Options{DeploymentsDir: labDeployments(t), Reader: &fakeReader{}})
	if !errors.Is(err, ErrNoDirectorRead) {
		t.Fatalf("Read = %v, want ErrNoDirectorRead", err)
	}

	if strings.Contains(err.Error(), "10.0.0.6") || strings.Contains(err.Error(), "admin") {
		t.Fatalf("the error %q carries the reader's error", err)
	}
}

// TestReadOfAHostWithNoDirectors checks that a host with no director
// environment gives an empty, non-null list, and that one whose deployments
// directory cannot be listed gives ErrDeploymentsUnreadable.
func TestReadOfAHostWithNoDirectors(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeFile(t, root, "vault/.genesis/config", "deployment_type: vault\n")
	writeFile(t, root, "vault/lab-mgmt.yml", envFile("lab-mgmt"))

	inv, err := Read(context.Background(), Options{DeploymentsDir: root, Reader: &fakeReader{}})
	if err != nil {
		t.Fatal(err)
	}

	got, err := json.Marshal(inv)
	if err != nil {
		t.Fatal(err)
	}

	if string(got) != `{"directors":[]}` {
		t.Fatalf("the inventory is %s", got)
	}

	_, err = Read(context.Background(), Options{DeploymentsDir: filepath.Join(root, "missing"), Reader: &fakeReader{}})
	if !errors.Is(err, ErrDeploymentsUnreadable) {
		t.Fatalf("Read of a missing directory = %v", err)
	}
}

// TestHostDeploymentsDir checks that DEPLOYMENTS_DIR wins and that the
// default is ~/ocfp/deployments.
func TestHostDeploymentsDir(t *testing.T) {
	t.Setenv(envDeploymentsDir, "/srv/deployments")

	if got := HostDeploymentsDir(); got != "/srv/deployments" {
		t.Fatalf("HostDeploymentsDir = %q", got)
	}

	home := t.TempDir()
	t.Setenv(envDeploymentsDir, "")
	t.Setenv("HOME", home)

	if got := HostDeploymentsDir(); got != filepath.Join(home, "ocfp", "deployments") {
		t.Fatalf("HostDeploymentsDir = %q", got)
	}
}

// TestReadLeavesOutADirectorNotReadyToRead checks that a director Pending
// names is neither asked nor counted: the others are read as before, it
// is not named as skipped, and a host whose only director is pending
// reads as an inventory of none rather than a failure.
func TestReadLeavesOutADirectorNotReadyToRead(t *testing.T) {
	t.Parallel()

	root := labDeployments(t)
	r := &fakeReader{
		versions:    map[string]string{"lab-ocf": "282.0.1 (00000000)"},
		deployments: map[string][]string{"lab-ocf": {"lab-ocf-cf"}},
	}

	var skipped, pended []string

	inv, err := Read(context.Background(), Options{
		DeploymentsDir: root,
		Reader:         r,
		Skipped:        func(env string) { skipped = append(skipped, env) },
		Pending: func(dir, env string) bool {
			pended = append(pended, filepath.Base(dir)+"/"+env)

			return env == "lab-mgmt"
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	if len(inv.Directors) != 1 || inv.Directors[0].Name != "lab-ocf" {
		t.Errorf("the directors are %+v, want lab-ocf alone", inv.Directors)
	}

	if !slices.Equal(r.asked, []string{"bosh/lab-ocf"}) || len(skipped) != 0 {
		t.Errorf("asked %v and skipped %v, want lab-ocf asked and none skipped", r.asked, skipped)
	}

	slices.Sort(pended)

	if !slices.Equal(pended, []string{"bosh/lab-mgmt", "bosh/lab-ocf"}) {
		t.Errorf("Pending was asked about %v", pended)
	}

	inv, err = Read(context.Background(), Options{
		DeploymentsDir: root,
		Reader:         &fakeReader{},
		Pending:        func(string, string) bool { return true },
	})
	if err != nil || len(inv.Directors) != 0 {
		t.Errorf("Read = %+v, %v, want no directors and no error", inv, err)
	}
}

// TestReadListsOnlyTheEnvironmentsKeepAllows checks that Read neither asks
// a director that Keep drops nor gives a deployment to an environment it
// drops, so a host whose deployments directory holds other blocs' envs
// never runs genesis against them.
func TestReadListsOnlyTheEnvironmentsKeepAllows(t *testing.T) {
	t.Parallel()

	root := labDeployments(t)
	writeFile(t, root, "bosh/other-mgmt.yml", envFile("other-mgmt"))
	writeFile(t, root, "vault/other-mgmt.yml", envFile("other-mgmt"))

	r := &fakeReader{
		versions: map[string]string{"lab-mgmt": "282.0.1 (00000000)", "lab-ocf": "282.0.1 (00000000)", "other-mgmt": "282.0.1 (00000000)"},
		deployments: map[string][]string{
			"lab-mgmt":   {"lab-mgmt-vault", "other-mgmt-vault"},
			"lab-ocf":    {"lab-ocf-cf"},
			"other-mgmt": {"other-mgmt-vault"},
		},
	}

	inv, err := Read(context.Background(), Options{
		DeploymentsDir: root,
		Reader:         r,
		Keep:           func(env string) bool { return strings.HasPrefix(env, "lab-") },
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, asked := range r.asked {
		if strings.Contains(asked, "other-mgmt") {
			t.Errorf("Read asked %s, which Keep drops", asked)
		}
	}

	var names []string

	for _, d := range inv.Directors {
		names = append(names, d.Name)

		for _, dep := range d.Deployments {
			if dep.Name == "other-mgmt-vault" && dep.Environment != "" {
				t.Errorf("deployment %s belongs to %q, an environment Keep drops", dep.Name, dep.Environment)
			}
		}
	}

	if !slices.Equal(names, []string{"lab-mgmt", "lab-ocf"}) {
		t.Errorf("directors = %v, want lab-mgmt and lab-ocf", names)
	}
}

// servicesRead reads a host that holds the env files of three services of
// lab-mgmt and one of lab-ocf, whose directors list what listed says, and
// returns the directors it read and the ones it skipped.
func servicesRead(t *testing.T, r *fakeReader, mgmt ...string) ([]string, []string, error) {
	t.Helper()

	root := labDeployments(t)

	for repo, env := range map[string]string{"shield": "lab-mgmt", "concourse": "lab-mgmt", "jumpbox": "lab-mgmt", "scheduler": "lab-ocf"} {
		writeFile(t, root, repo+"/.genesis/config", "deployment_type: "+repo+"\n")
		writeFile(t, root, repo+"/"+env+".yml", envFile(env))
	}

	r.versions = map[string]string{"lab-mgmt": "282.0.1", "lab-ocf": "282.0.1"}
	r.deployments = map[string][]string{"lab-mgmt": mgmt, "lab-ocf": {"lab-ocf-scheduler"}}

	var skipped []string

	inv, err := Read(context.Background(), Options{
		DeploymentsDir: root, Reader: r, Services: []string{"shield", "prometheus", "concourse", "jumpbox", "scheduler"},
		Skipped: func(env string) { skipped = append(skipped, env) },
	})

	var read []string
	for _, d := range inv.Directors {
		read = append(read, d.Name)
	}

	slices.Sort(r.named)

	return read, skipped, err
}

// A director leaves what the login may not read out of its list, so a
// director whose list lacks a service that has an env file counts as read
// only once it says that it does not hold the service.
func TestReadLeavesOutADirectorThatHidesAService(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		listed, unsettled, asked []string
		read                     bool
	}{
		"every service is listed": {
			[]string{"lab-mgmt-shield", "lab-mgmt-concourse", "lab-mgmt-jumpbox"}, nil, nil, true,
		},
		"a service that is gone": {
			[]string{"lab-mgmt-shield", "lab-mgmt-jumpbox"}, nil, []string{"lab-mgmt-concourse"}, true,
		},
		"a login that sees nothing": {
			nil, []string{"lab-mgmt-shield", "lab-mgmt-concourse", "lab-mgmt-jumpbox"}, []string{"lab-mgmt-concourse", "lab-mgmt-jumpbox", "lab-mgmt-shield"}, false,
		},
		"a login with one team's scope": {
			[]string{"lab-mgmt-shield"}, []string{"lab-mgmt-concourse"}, []string{"lab-mgmt-concourse", "lab-mgmt-jumpbox"}, false,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := &fakeReader{unsettled: tc.unsettled}

			read, skipped, err := servicesRead(t, r, tc.listed...)
			if err != nil {
				t.Fatal(err)
			}

			wantRead, wantSkipped := []string{"lab-mgmt", "lab-ocf"}, []string(nil)
			if !tc.read {
				wantRead, wantSkipped = []string{"lab-ocf"}, []string{"lab-mgmt"}
			}

			if !slices.Equal(read, wantRead) || !slices.Equal(skipped, wantSkipped) {
				t.Errorf("read %q and skipped %q, want %q and %q", read, skipped, wantRead, wantSkipped)
			}

			// The vault and the cf env are no services, and nobody is asked
			// for a service without an env file, or twice. A director that
			// has left one open is asked for no more.
			want := prefixed("bosh/lab-mgmt ", tc.asked)
			if tc.read && !slices.Equal(r.named, want) || len(slices.Compact(slices.Clone(r.named))) != len(r.named) ||
				slices.ContainsFunc(r.named, func(n string) bool { return !slices.Contains(want, n) }) {
				t.Errorf("asked by name for %q, want %q", r.named, want)
			}
		})
	}
}

// prefixed puts prefix ahead of each of names.
func prefixed(prefix string, names []string) []string {
	var out []string
	for _, n := range names {
		out = append(out, prefix+n)
	}

	return out
}

// A host whose every director hides something has read none.
func TestReadRefusesWhenEveryDirectorHidesAService(t *testing.T) {
	t.Parallel()

	r := &fakeReader{
		versions: map[string]string{"lab-mgmt": "282.0.1"}, deployments: map[string][]string{"lab-mgmt": nil},
		unsettled: []string{"lab-mgmt-vault"},
	}

	_, err := Read(context.Background(), Options{
		DeploymentsDir: labDeployments(t), Reader: r, Services: []string{"vault"},
		Keep: func(env string) bool { return env == "lab-mgmt" },
	})
	if !errors.Is(err, ErrNoDirectorRead) {
		t.Fatalf("the read ends with %v", err)
	}
}
