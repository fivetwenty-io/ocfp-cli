package jobexec

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
	"github.com/fivetwenty-io/ocfp-cli/internal/workerunit"
)

// verbIngressTokenSet writes the bloc's Cloudflare API token to the bloc's
// vault, where ingress.reconcile reads it. The token is the verb's input
// line, which the requester writes on stdin right after the request, so
// it never sits in the request, its env, or argv. The verb writes it to
// the vault path and key that the bloc config's
// cloudflare.api_token_vault_path names. When the config names none, the
// verb writes it to secret/<bloc>/cloudflare:api_token and records that
// path in the bloc config. No record, log line, or refusal holds the token.
const verbIngressTokenSet = "ingress.token.set" //nolint:gosec // a verb name, which holds no credential

// verbIngressTokenStatus reports whether the bloc's Cloudflare API token is
// set, as the one line {"set":true} or {"set":false} on stdout. It reads
// the path and key the set verb writes, and it reports true without
// opening the vault when the bloc config sets a literal
// cloudflare.api_token, which ingress.reconcile reads first. A token that
// is empty or not a string is not set. The verb writes nothing, and no
// record holds the token.
const verbIngressTokenStatus = "ingress.token.status" //nolint:gosec // a verb name, which holds no credential

// ingressTokenMax bounds the token. A Cloudflare API token is 40 bytes.
const ingressTokenMax = 1024

// ingressTokenBudget is how long the token verbs have to stop once a cancel
// arrives. Each makes a few vault calls and writes one small file.
const ingressTokenBudget = 30 * time.Second

// ingressStepWrite is the step that writes the token, and ingressStepCheck
// the one that reports whether it is set.
const (
	ingressStepWrite = "write"
	ingressStepCheck = "check"
)

// ingressTokenKey is the key the token sits under at the default path.
const ingressTokenKey = "api_token"

//nolint:gochecknoglobals // the verb's registration, which the table needs
var _ = registerVerb(verbs, &verbErrs, verb{
	name:         verbIngressTokenSet,
	cancelBudget: ingressTokenBudget,
	run:          runIngressTokenSet,
	input:        verbInput{max: ingressTokenMax, code: blocenv.CodeIngressTokenInvalid},
})

//nolint:gochecknoglobals // the verb's registration, which the table needs
var _ = registerVerb(verbs, &verbErrs, verb{name: verbIngressTokenStatus, cancelBudget: ingressTokenBudget, run: runIngressTokenStatus})

// tokenVault is what the token verbs need of the bloc's vault.
type tokenVault interface {
	Set(path, key string, value any) error
	GetAll(path string) (map[string]any, error)
}

// ingressToken is the token verbs, with what they read from their host
// made explicit.
type ingressToken struct {
	// bloc is the bloc this host serves.
	bloc func() (string, error)

	// stateHome is ocfp's state home on the bastion.
	stateHome string

	// config loads the bloc config.
	config func(bloc string) (*config.Config, error)

	// vault opens the bloc's vault, the one ingress.reconcile reads.
	vault func(bloc string) (tokenVault, error)
}

// tokenRun is one run of a token verb.
type tokenRun struct {
	*blocRun

	s ingressToken

	// token is the input line, bloc and cfg the bloc and its config, and
	// path and key where the token goes. record says that the bloc config
	// names no path, so the write records the default one.
	token     []byte
	bloc      string
	cfg       *config.Config
	path, key string
	record    bool
}

// runIngressTokenSet writes the input line as the Cloudflare API token of
// the bloc of the host it runs on.
func runIngressTokenSet(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return hostIngressToken().set(ctx, j)
}

// set runs the set verb's steps: render, and write.
func (s ingressToken) set(ctx context.Context, j Job) (int, error) {
	x := &tokenRun{blocRun: newBlocRun(blocDeploy{}, blocKind{verb: verbIngressTokenSet, state: ingressState}, j), s: s, token: jobInput(j)}

	return x.runSteps(ctx, []blocStep{
		{blocStepRender, codedStep(blocenv.CodeIngressConfigMissing, x.renderSet)},
		{ingressStepWrite, codedStep(blocenv.CodeIngressTokenWriteFailed, x.write)},
	})
}

// runIngressTokenStatus reports whether the Cloudflare API token of the
// bloc of the host it runs on is set.
func runIngressTokenStatus(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return hostIngressToken().status(ctx, j)
}

// status runs the status verb's steps: render, and check.
func (s ingressToken) status(ctx context.Context, j Job) (int, error) {
	x := &tokenRun{blocRun: newBlocRun(blocDeploy{}, blocKind{verb: verbIngressTokenStatus, state: ingressState}, j), s: s}

	return x.runSteps(ctx, []blocStep{
		{blocStepRender, codedStep(blocenv.CodeIngressConfigMissing, x.renderStatus)},
		{ingressStepCheck, codedStep(blocenv.CodeIngressTokenReadFailed, x.check)},
	})
}

// ref is where the token goes, as path:key.
func (x *tokenRun) ref() string { return x.path + ":" + x.key }

// renderSet checks the token, and reads the bloc and where its config
// sends the token. It writes nothing.
func (x *tokenRun) renderSet(context.Context) (string, int, error) {
	err := checkToken(x.token)
	if err != nil {
		return "", 0, err
	}

	err = x.resolve()
	if err != nil {
		return "", 0, err
	}

	if x.literal() {
		return "", 0, mgmtenv.Refuse(blocenv.CodeIngressTokenShadowed, "the bloc config of %s sets a literal cloudflare.api_token, which wins over any token in vault; remove it from the bloc config and set the token again", x.bloc)
	}

	if x.record {
		return "the token goes to " + x.ref() + ", which the write records in the bloc config", 0, nil
	}

	return "the token goes to " + x.ref() + ", which the bloc config names", 0, nil
}

// resolve reads the bloc and its config, and where the config sends the
// token: the path its cloudflare.api_token_vault_path names, or the default
// path when it names none.
func (x *tokenRun) resolve() error {
	bloc, err := x.s.bloc()
	if err != nil {
		return mgmtenv.Refuse(blocenv.CodeIngressConfigMissing, "the bloc this host serves cannot be read from its enrollment: %s", quote(err.Error()))
	}

	x.bloc = bloc

	x.cfg, err = x.s.config(bloc)
	if err != nil || x.cfg == nil {
		return mgmtenv.Refuse(blocenv.CodeIngressConfigMissing, "the bloc config of %s cannot be loaded", bloc)
	}

	ref := ""
	if x.cfg.Cloudflare != nil {
		ref = strings.TrimSpace(x.cfg.Cloudflare.APITokenVaultPath)
	}

	if ref == "" {
		ref = defaultTokenRef(bloc)
		x.record = true
	}

	x.path, x.key, err = config.SplitSecretRef(ref)
	if err != nil {
		return mgmtenv.Refuse(blocenv.CodeIngressConfigMissing, "the bloc config's cloudflare.api_token_vault_path is not a vault path and a key joined by a colon")
	}

	return nil
}

// literal reports whether the bloc config sets a literal
// cloudflare.api_token.
func (x *tokenRun) literal() bool {
	return x.cfg.Cloudflare != nil && strings.TrimSpace(x.cfg.Cloudflare.APIToken) != ""
}

// renderStatus reads the bloc and where its config sends the token.
func (x *tokenRun) renderStatus(context.Context) (string, int, error) {
	err := x.resolve()
	if err != nil {
		return "", 0, err
	}

	if x.literal() {
		return "the bloc config sets a literal cloudflare.api_token", 0, nil
	}

	return "the token is read from " + x.ref(), 0, nil
}

// check writes {"set":true} or {"set":false} on stdout.
func (x *tokenRun) check(context.Context) (string, int, error) {
	set, msg := true, "the bloc config sets a literal cloudflare.api_token"

	if !x.literal() {
		v, err := x.s.vault(x.bloc)
		if err != nil {
			return "", 0, vaultRefusal(err, mgmtenv.Refuse(blocenv.CodeIngressTokenReadFailed, "the vault of bloc %s cannot be reached with the host's credentials: %s", x.bloc, quote(err.Error())))
		}

		held, err := v.GetAll(x.path)

		switch {
		case errors.Is(err, vault.ErrSecretNotFound):
			held = nil
		case err != nil:
			return "", 0, mgmtenv.Refuse(blocenv.CodeIngressTokenReadFailed, "%s cannot be read: %s", x.path, quote(err.Error()))
		}

		token, _ := held[x.key].(string)
		set = strings.TrimSpace(token) != ""

		msg = x.ref() + " holds no token"
		if set {
			msg = x.ref() + " holds a token"
		}
	}

	err := x.j.Log("stdout", fmt.Sprintf(`{"set":%t}`, set))
	if err != nil {
		return "", 0, stepFailed(err)
	}

	return msg, 0, nil
}

// defaultTokenRef is where the token of bloc goes when its config names no
// path.
func defaultTokenRef(bloc string) string {
	return vault.SecretPrefix + "/" + bloc + "/cloudflare:" + ingressTokenKey
}

// checkToken refuses a token that is missing, longer than ingressTokenMax,
// or holds anything but printable ASCII with no spaces. No refusal quotes
// the token.
func checkToken(token []byte) error {
	switch {
	case len(token) == 0:
		return mgmtenv.Refuse(blocenv.CodeIngressTokenInvalid, "the request carries no token on its input line")
	case len(token) > ingressTokenMax:
		return mgmtenv.Refuse(blocenv.CodeIngressTokenInvalid, "the token is longer than %d bytes", ingressTokenMax)
	}

	for i, c := range token {
		if c < '!' || c > '~' {
			return mgmtenv.Refuse(blocenv.CodeIngressTokenInvalid, "the token holds a byte that is not printable ASCII, or a space, at offset %d", i)
		}
	}

	return nil
}

// write writes the token to the bloc's vault, reads it back to check it,
// and records the default path in the bloc config when the config named
// none. No message quotes the token, and a vault error that holds it has
// it withheld.
func (x *tokenRun) write(ctx context.Context) (string, int, error) {
	if x.record {
		release, err := lockConfigFile(ctx, x.s.stateHome)
		if err != nil {
			return "", 0, err
		}
		defer release()
	}

	v, err := x.s.vault(x.bloc)
	if err != nil {
		return "", 0, vaultRefusal(err, mgmtenv.Refuse(blocenv.CodeIngressTokenWriteFailed, "the vault of bloc %s cannot be reached with the host's credentials: %s", x.bloc, x.withheld(err)))
	}

	err = v.Set(x.path, x.key, string(x.token))
	if err != nil {
		return "", 0, mgmtenv.Refuse(blocenv.CodeIngressTokenWriteFailed, "the token cannot be written to %s: %s", x.ref(), x.withheld(err))
	}

	held, err := v.GetAll(x.path)
	if err != nil {
		return "", 0, mgmtenv.Refuse(blocenv.CodeIngressTokenWriteFailed, "the token written to %s cannot be read back: %s", x.ref(), x.withheld(err))
	}

	if got, _ := held[x.key].(string); got != string(x.token) {
		return "", 0, mgmtenv.Refuse(blocenv.CodeIngressTokenWriteFailed, "%s does not hold the token that was written to it", x.ref())
	}

	if !x.record {
		return "wrote the token to " + x.ref(), 0, nil
	}

	err = config.SetCloudflareTokenVaultPath(x.cfg, x.ref())
	if err != nil {
		return "", 0, mgmtenv.Refuse(blocenv.CodeIngressTokenWriteFailed, "the token is in %s, and the bloc config cannot record that path as cloudflare.api_token_vault_path: %s", x.ref(), x.withheld(err))
	}

	return "wrote the token to " + x.ref() + " and recorded the path as the bloc config's cloudflare.api_token_vault_path", 0, nil
}

// withheld is err's text, quoted, with the token withheld wherever it
// appears.
func (x *tokenRun) withheld(err error) string {
	msg := err.Error()
	if len(x.token) > 0 {
		msg = strings.ReplaceAll(msg, string(x.token), "<withheld>")
	}

	return quote(msg)
}

// hostIngressToken is the token verbs as they run on the bastion. They
// reach the bloc's vault the way ingress.reconcile does, so the token goes
// where that verb reads it.
func hostIngressToken() ingressToken {
	return ingressToken{
		stateHome: config.StateHome(),
		bloc:      func() (string, error) { return blocAt(workerunit.EtcDir) },
		config:    func(bloc string) (*config.Config, error) { return config.LoadWithParams("", bloc) },
		vault: func(bloc string) (tokenVault, error) {
			c, err := vault.NewClientForBloc(bloc)
			if err != nil {
				return nil, fmt.Errorf("reach the vault of %s: %w", bloc, err)
			}

			return vault.NewSafe(c), nil
		},
	}
}
