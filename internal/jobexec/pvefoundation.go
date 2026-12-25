package jobexec

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/pve/foundation"
	"github.com/fivetwenty-io/ocfp-cli/internal/pve/leftover"
	"github.com/fivetwenty-io/ocfp-cli/internal/workerunit"
)

// verbPVEFoundationCheck reads what a person prepares by hand on Proxmox VE
// before a bloc is built: the CPI's token, the privileges it holds, and the
// datacenter firewall. It reads the API with the token the bloc's config
// already holds, and it changes nothing.
//
// It does not check the firewall rules of a node or the grants on a storage,
// so a check that passes does not prove those.
const verbPVEFoundationCheck = "pve.foundation.check"

// foundationState names the verb's kind of run. The verb keeps no state on
// the bastion.
const foundationState = "pve-foundation"

// foundationBudget is how long the verb has to stop once a cancel arrives.
// Each of its three reads is short.
const foundationBudget = 30 * time.Second

// The steps the verb runs after render.
const (
	foundationStepToken      = "token"
	foundationStepPrivileges = "privileges"
	foundationStepFirewall   = "firewall"
)

//nolint:gochecknoglobals // the verb's registration, which the table needs
var _ = registerVerb(verbs, &verbErrs, verb{name: verbPVEFoundationCheck, cancelBudget: foundationBudget, run: runFoundationCheck})

// foundationCheck is the verb, with what it reads from its host made
// explicit.
type foundationCheck struct {
	// bloc reads the bloc this host serves from its enrollment.
	bloc func() (string, error)

	// config loads the bloc config, and dial reaches the Proxmox VE it names.
	config func(bloc string) (*config.Config, error)
	dial   func(cfg *config.Config) (leftover.Getter, error)
}

// foundationRun is one run of the verb.
type foundationRun struct {
	s foundationCheck

	bloc string
	pve  leftover.Getter
}

// runFoundationCheck checks the foundation of the bloc of the host it runs
// on.
func runFoundationCheck(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return foundationCheck{
		bloc:   func() (string, error) { return blocAt(workerunit.EtcDir) },
		config: func(bloc string) (*config.Config, error) { return config.LoadWithParams("", bloc) },
		dial:   leftover.Dial,
	}.run(ctx, j)
}

// run runs the verb's steps, and stops at the first one that finds something
// left to prepare.
func (s foundationCheck) run(ctx context.Context, j Job) (int, error) {
	x := &foundationRun{s: s} //nolint:exhaustruct // render fills the rest

	return newBlocRun(blocDeploy{}, blocKind{verb: verbPVEFoundationCheck, state: foundationState}, j).runSteps(ctx, []blocStep{ //nolint:exhaustruct // the verb deploys nothing
		{blocStepRender, codedStep(blocenv.CodePVEConfigMissing, x.render)},
		{foundationStepToken, codedStep(blocenv.CodePVECheckFailed, x.token)},
		{foundationStepPrivileges, codedStep(blocenv.CodePVECheckFailed, x.privileges)},
		{foundationStepFirewall, codedStep(blocenv.CodePVECheckFailed, x.firewall)},
	})
}

// render reads the bloc and its config.
func (x *foundationRun) render(context.Context) (string, int, error) {
	bloc, err := x.s.bloc()
	if err != nil {
		return "", 0, mgmtenv.Refuse(blocenv.CodePVEConfigMissing, "the bloc this host serves cannot be read from its enrollment: %s", quote(err.Error()))
	}

	cfg, err := x.s.config(bloc)
	if err != nil {
		return "", 0, mgmtenv.Refuse(blocenv.CodePVEConfigMissing, "the bloc config of %s cannot be loaded", bloc)
	}

	x.bloc = bloc

	x.pve, err = x.s.dial(cfg)
	if err != nil {
		return "", 0, mgmtenv.Refuse(blocenv.CodePVEConfigMissing, "%s: %s", bloc, err.Error())
	}

	return "the check reads the Proxmox VE of " + bloc + " and changes nothing", 0, nil
}

// token proves that the API answers and accepts the bloc's token.
func (x *foundationRun) token(ctx context.Context) (string, int, error) {
	version, err := foundation.Token(ctx, x.pve)

	switch {
	case errors.Is(err, foundation.ErrToken):
		return "", 0, mgmtenv.Refuse(blocenv.CodePVETokenRefused, "Proxmox VE refused the token in the config of %s", x.bloc)
	case err != nil:
		return "", 0, stepFailed(err)
	}

	return "Proxmox VE " + version + " accepts the token of " + x.bloc, 0, nil
}

// privileges proves that the token holds each privilege the CPI needs.
func (x *foundationRun) privileges(ctx context.Context) (string, int, error) {
	missing, err := foundation.Missing(ctx, x.pve)
	if err != nil {
		return "", 0, stepFailed(err)
	}

	if len(missing) > 0 {
		return "", 0, mgmtenv.Refuse(blocenv.CodePVEPrivilegesMissing, "the token of %s lacks these privileges at /: %s", x.bloc, strings.Join(missing, ", "))
	}

	return "the token of " + x.bloc + " holds every privilege the CPI needs", 0, nil
}

// firewall proves that the datacenter firewall is enabled.
func (x *foundationRun) firewall(ctx context.Context) (string, int, error) {
	enabled, err := foundation.Firewall(ctx, x.pve)
	if err != nil {
		return "", 0, stepFailed(err)
	}

	if !enabled {
		return "", 0, mgmtenv.Refuse(blocenv.CodePVEFirewallOff, "the datacenter firewall is off, so the security groups of %s would filter nothing", x.bloc)
	}

	return "the datacenter firewall is enabled", 0, nil
}
