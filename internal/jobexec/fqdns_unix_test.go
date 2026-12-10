//go:build unix

package jobexec

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

// fqdnsFake is the verb against a state home, a bloc config, and a vault
// populate of the test's own.
type fqdnsFake struct {
	s     fqdnsPopulate
	state string

	mu       sync.Mutex
	blocs    []string
	asked    []string
	forced   []bool
	closed   int
	loadErr  error
	openErr  error
	popErr   error
	closeErr error
	output   string
}

type fqdnsFakePopulator struct{ f *fqdnsFake }

func (p fqdnsFakePopulator) PopulateFQDNsFromBase(base string, opts *vault.PopulateOptions, w io.Writer) error {
	p.f.mu.Lock()
	defer p.f.mu.Unlock()

	p.f.asked = append(p.f.asked, base)
	p.f.forced = append(p.f.forced, opts.Force)

	_, _ = io.WriteString(w, p.f.output)

	return p.f.popErr
}

func (p fqdnsFakePopulator) Close() error {
	p.f.mu.Lock()
	defer p.f.mu.Unlock()

	p.f.closed++

	return p.f.closeErr
}

func fqdnsFakeWith(t *testing.T, base string) *fqdnsFake {
	t.Helper()

	f := &fqdnsFake{state: filepath.Join(t.TempDir(), "state"), output: "mgmt (secret/config/ocfp-lab-y/mgmt/fqdns)\n  added: shield = shield.x.example.org\n"}

	f.s = fqdnsPopulate{
		stateHome: f.state,
		bloc:      func() (string, error) { return testBlocBloc, nil },
		base:      base,
		config: func(bloc string) (*config.Config, error) {
			f.mu.Lock()
			defer f.mu.Unlock()

			f.blocs = append(f.blocs, bloc)

			if f.loadErr != nil {
				return nil, f.loadErr
			}

			return &config.Config{Name: bloc}, nil
		},
		open: func(cfg *config.Config, bloc string) (fqdnsPopulator, error) {
			if cfg.Name != bloc {
				t.Errorf("opened the vault of %q with the config of %q", bloc, cfg.Name)
			}

			if f.openErr != nil {
				return nil, f.openErr
			}

			return fqdnsFakePopulator{f}, nil
		},
	}

	return f
}

func runFQDNs(t *testing.T, f *fqdnsFake) (int, mgmtRecords) {
	t.Helper()

	j, buf := newTestJob(t)

	code, err := f.s.run(t.Context(), j)
	if err != nil {
		t.Fatalf("%s = %d, %v", verbFQDNsPopulate, code, err)
	}

	return code, mgmtRecordsOf(t, buf)
}

func TestFQDNsVerbIsRegistered(t *testing.T) {
	t.Parallel()

	v, ok := verbs[verbFQDNsPopulate]
	if !ok || v.cancelBudget != fqdnsBudget || v.run == nil {
		t.Errorf("verb %s is %+v, %v", verbFQDNsPopulate, v, ok)
	}

	if verbFQDNsPopulate != "fqdns.populate" {
		t.Errorf("the verb is named %q", verbFQDNsPopulate)
	}
}

func TestFQDNsBaseRidesTheRequestEnv(t *testing.T) {
	t.Parallel()

	got := passedEnv(map[string]string{"PATH": "/evil", envFQDNsBase: "x.example.org"})
	if want := []string{envFQDNsBase + "=x.example.org"}; !slices.Equal(got, want) {
		t.Errorf("passedEnv = %q, want %q", got, want)
	}
}

func TestFQDNsPopulateAddsOnlyWhatIsMissing(t *testing.T) {
	t.Parallel()

	f := fqdnsFakeWith(t, "x.example.org")

	code, got := runFQDNs(t, f)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	if want := stepsOf("render", "populate"); !slices.Equal(got.steps(), want) {
		t.Errorf("steps %q, want %q", got.steps(), want)
	}

	if !slices.Equal(f.asked, []string{"x.example.org"}) || !slices.Equal(f.blocs, []string{testBlocBloc}) {
		t.Errorf("asked %q of %q", f.asked, f.blocs)
	}

	if slices.Contains(f.forced, true) {
		t.Error("the verb forced an overwrite")
	}

	if f.closed != 1 {
		t.Errorf("the vault was closed %d times", f.closed)
	}

	if !slices.ContainsFunc(got.logs, func(l string) bool { return strings.Contains(l, "added: shield = shield.x.example.org") }) {
		t.Errorf("the report is missing from the logs: %q", got.logs)
	}

	// The same base again converges.
	code, got = runFQDNs(t, f)
	if code != 0 {
		t.Fatalf("the repeat exit code %d: %q", code, got.logs)
	}
}

func TestFQDNsPopulateRefusesAMalformedBase(t *testing.T) {
	t.Parallel()

	for _, base := range []string{"", "Example.com", "example", "a.example.org\nx: y", "https://example.org", " x.example.org"} {
		f := fqdnsFakeWith(t, base)

		code, got := runFQDNs(t, f)
		wantRefused(t, code, got, blocStepRender, blocenv.CodeFQDNsBaseInvalid)

		if len(f.blocs) != 0 || len(f.asked) != 0 {
			t.Errorf("base %q reached the vault: %q %q", base, f.blocs, f.asked)
		}
	}
}

func TestFQDNsPopulateRefusesAnotherBase(t *testing.T) {
	t.Parallel()

	f := fqdnsFakeWith(t, "new.example.org")
	f.popErr = fmt.Errorf("%w: the ocf plane's fqdns at p are under old.example.org, and new.example.org was asked for", vault.ErrFQDNBaseConflict)

	code, got := runFQDNs(t, f)
	wantRefused(t, code, got, fqdnsStepPopulate, blocenv.CodeFQDNsBaseConflict)

	msg := got.finished(fqdnsStepPopulate).Message
	if !strings.Contains(msg, "old.example.org") || !strings.Contains(msg, "new.example.org") {
		t.Errorf("the refusal does not name both bases: %q", msg)
	}

	if f.closed != 1 {
		t.Errorf("the vault was closed %d times", f.closed)
	}
}

func TestFQDNsPopulateRefusesWhatItCannotRead(t *testing.T) {
	t.Parallel()

	f := fqdnsFakeWith(t, "x.example.org")
	f.s.bloc = func() (string, error) { return "", errors.New("no bloc file") }

	code, got := runFQDNs(t, f)
	wantRefused(t, code, got, blocStepRender, blocenv.CodeFQDNsConfigMissing)

	f = fqdnsFakeWith(t, "x.example.org")
	f.loadErr = errors.New("no such bloc")

	code, got = runFQDNs(t, f)
	wantRefused(t, code, got, blocStepRender, blocenv.CodeFQDNsConfigMissing)
}

func TestFQDNsPopulateReportsAVaultItCannotOpen(t *testing.T) {
	t.Parallel()

	f := fqdnsFakeWith(t, "x.example.org")
	f.openErr = errors.New("no vault target")

	code, got := runFQDNs(t, f)
	wantRefused(t, code, got, fqdnsStepPopulate, blocenv.CodeFQDNsPopulateFailed)
}

func TestFQDNsPopulateReportsAnyOtherFailure(t *testing.T) {
	t.Parallel()

	f := fqdnsFakeWith(t, "x.example.org")
	f.popErr = errors.New("vault connection validation failed")

	code, got := runFQDNs(t, f)
	wantRefused(t, code, got, fqdnsStepPopulate, blocenv.CodeFQDNsPopulateFailed)
}

func TestFQDNsPopulateRefusesWhileAnotherRunHoldsTheLock(t *testing.T) {
	t.Parallel()

	f := fqdnsFakeWith(t, "x.example.org")
	dir := filepath.Join(f.state, fqdnsState, testBlocBloc)
	must(t, os.MkdirAll(dir, 0o700))

	held, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	must(t, err)

	t.Cleanup(func() { _ = held.Close() })
	must(t, lockOut(held))

	code, got := runFQDNs(t, f)
	wantRefused(t, code, got, fqdnsStepPopulate, blocenv.CodeFQDNsBusy)

	if len(f.asked) != 0 {
		t.Errorf("a busy run asked the vault: %q", f.asked)
	}
}
