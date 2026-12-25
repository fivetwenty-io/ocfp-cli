package jobexec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
	"github.com/fivetwenty-io/ocfp-cli/internal/workerunit"
)

// verbFQDNsPopulate records the base domain a request names as the bloc's
// fqdns.base, and writes the bloc's fqdns to its vault from it. It is
// `ocfp vault populate fqdns --base`, run in process. A bloc that has no
// fqdns yet cannot run Cloud Foundry or Stratos, and this is how the
// requester gives it the base domain.
//
// The request names the base in its env, as envFQDNsBase. The verb adds the
// keys the vault lacks and overwrites none. When the vault already holds the
// bloc's fqdns under another base it refuses with CodeFQDNsBaseConflict,
// and when it holds them under the same base it succeeds and changes nothing.
const verbFQDNsPopulate = "fqdns.populate"

// envFQDNsBase is the request variable that names the base domain.
const envFQDNsBase = "OCFP_FQDNS_BASE"

// fqdnsState is the directory under ocfp's state home that holds each bloc's
// fqdns lock.
const fqdnsState = "fqdns"

// fqdnsBudget is how long the verb has to stop once a cancel arrives. It
// runs no genesis, and each call it makes is short.
const fqdnsBudget = 30 * time.Second

// The step the verb runs after render.
const fqdnsStepPopulate = "populate"

//nolint:gochecknoglobals // the verb's registration, which the table needs
var _ = registerVerb(verbs, &verbErrs, verb{name: verbFQDNsPopulate, cancelBudget: fqdnsBudget, run: runFQDNsPopulate})

// fqdnsPopulator is the bloc's vault, as far as the verb uses it.
type fqdnsPopulator interface {
	// PopulateFQDNsFromBase records base in the bloc config and writes the
	// fqdns it derives, reporting to w.
	PopulateFQDNsFromBase(base string, opts *vault.PopulateOptions, w io.Writer) error

	// Close gives the vault connection back.
	Close() error
}

// fqdnsPopulate is the verb, with what it reads from its host made explicit.
type fqdnsPopulate struct {
	// stateHome is ocfp's state home on the bastion.
	stateHome string

	// bloc reads the bloc this host serves from its enrollment.
	bloc func() (string, error)

	// base is the base domain the request names.
	base string

	// config loads the bloc config, and open reaches the bloc's vault.
	config func(bloc string) (*config.Config, error)
	open   func(cfg *config.Config, bloc string) (fqdnsPopulator, error)
}

// fqdnsRun is one run of the verb.
type fqdnsRun struct {
	*blocRun

	s fqdnsPopulate

	bloc string
	cfg  *config.Config
}

// runFQDNsPopulate populates the fqdns of the bloc of the host it runs on,
// from the base the request names.
func runFQDNsPopulate(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return hostFQDNsPopulate(os.Getenv(envFQDNsBase)).run(ctx, j)
}

// run runs the verb's steps: render, and populate.
func (s fqdnsPopulate) run(ctx context.Context, j Job) (int, error) {
	x := &fqdnsRun{blocRun: newBlocRun(blocDeploy{}, blocKind{verb: verbFQDNsPopulate, state: fqdnsState}, j), s: s}

	return x.runSteps(ctx, []blocStep{
		{blocStepRender, codedStep(blocenv.CodeFQDNsConfigMissing, x.render)},
		{fqdnsStepPopulate, codedStep(blocenv.CodeFQDNsPopulateFailed, x.populate)},
	})
}

// render checks the base the request names, and reads the bloc and its
// config.
func (x *fqdnsRun) render(context.Context) (string, int, error) {
	err := config.ValidateFQDNBase(x.s.base)
	if err != nil {
		return "", 0, mgmtenv.Refuse(blocenv.CodeFQDNsBaseInvalid, "the request's %s is not a base domain: %s", envFQDNsBase, quote(strings.TrimPrefix(err.Error(), config.ErrInvalidFQDNBase.Error()+" ")))
	}

	x.bloc, err = x.s.bloc()
	if err != nil {
		return "", 0, mgmtenv.Refuse(blocenv.CodeFQDNsConfigMissing, "the bloc this host serves cannot be read from its enrollment: %s", quote(err.Error()))
	}

	x.cfg, err = x.s.config(x.bloc)
	if err != nil {
		return "", 0, mgmtenv.Refuse(blocenv.CodeFQDNsConfigMissing, "the bloc config of %s cannot be loaded", x.bloc)
	}

	return "the fqdns base of " + x.bloc + " will be " + x.s.base, 0, nil
}

// populate claims the bloc's fqdns, and records the base and writes the
// fqdns that the vault lacks.
func (x *fqdnsRun) populate(ctx context.Context) (string, int, error) {
	err := x.claim(ctx)
	if err != nil {
		return "", 0, err
	}

	release, err := lockConfigFile(ctx, x.s.stateHome)
	if err != nil {
		return "", 0, err
	}
	defer release()

	p, err := x.s.open(x.cfg, x.bloc)
	if err != nil {
		return "", 0, stepFailed(fmt.Errorf("reach the vault of %s: %w", x.bloc, err))
	}

	var out bytes.Buffer

	err = p.PopulateFQDNsFromBase(x.s.base, &vault.PopulateOptions{}, &out) //nolint:exhaustruct // no force: existing keys stay
	closeErr := p.Close()

	for _, line := range strings.Split(strings.TrimRight(out.String(), "\n"), "\n") {
		if line == "" {
			continue
		}

		logErr := x.j.Log("stdout", line)
		if logErr != nil {
			return "", 0, logErr
		}
	}

	switch {
	case errors.Is(err, vault.ErrFQDNBaseConflict):
		return "", 0, mgmtenv.Refuse(blocenv.CodeFQDNsBaseConflict, "%s", err.Error())
	case err != nil:
		return "", 0, stepFailed(fmt.Errorf("populate the fqdns of %s: %w", x.bloc, err))
	case closeErr != nil:
		return "", 0, stepFailed(fmt.Errorf("close the vault of %s: %w", x.bloc, closeErr))
	}

	return "the fqdns of " + x.bloc + " are populated from " + x.s.base, 0, nil
}

// claim takes the bloc's fqdns lock for the rest of the run.
func (x *fqdnsRun) claim(ctx context.Context) error {
	dir := filepath.Join(x.s.stateHome, fqdnsState, x.bloc)

	err := os.MkdirAll(dir, 0o700)
	if err != nil {
		return stepFailed(fmt.Errorf("make the fqdns state directory of %s: %w", x.bloc, err))
	}

	f, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // the bloc's own lock under ocfp's state home
	if err != nil {
		return stepFailed(fmt.Errorf("open the fqdns lock of %s: %w", x.bloc, err))
	}

	err = lockServices(ctx, f)
	if err != nil {
		_ = f.Close()

		return mgmtenv.Refuse(blocenv.CodeFQDNsBusy, "another run of %s for %s holds its lock", verbFQDNsPopulate, x.bloc)
	}

	x.unlock = func() { unlockClose(f) }

	return nil
}

// hostFQDNsPopulate is the verb as it runs on the bastion, for base.
func hostFQDNsPopulate(base string) fqdnsPopulate {
	return fqdnsPopulate{
		stateHome: config.StateHome(),
		bloc:      func() (string, error) { return blocAt(workerunit.EtcDir) },
		base:      base,
		config:    func(bloc string) (*config.Config, error) { return config.LoadWithParams("", bloc) },
		open: func(cfg *config.Config, bloc string) (fqdnsPopulator, error) {
			return vault.NewManagerFromEnv(cfg, bloc) //nolint:wrapcheck // the caller names the bloc
		},
	}
}
