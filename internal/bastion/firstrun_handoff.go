package bastion

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"golang.org/x/term"

	"github.com/fivetwenty-io/ocfp-cli/firstrun"
	firstrunready "github.com/fivetwenty-io/ocfp-cli/internal/firstrun"
	"github.com/fivetwenty-io/ocfp-cli/internal/logger"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

// firstRunHandoff is the bloc build's close for the first-run code. When
// the bloc's managing system recorded a link, it waits until the managing
// system serves a certificate a browser verifies and its setup page
// answers, and hands the code to the operator's browser in the link's
// fragment. Otherwise, or when the hand-off is refused, it falls back to
// the one-time display on the workstation's terminal. When the bloc's
// certificate comes from an ACME directory, it first accepts the
// directory's terms on the config's consent or the operator's answer. The
// code is a convenience at this point, so nothing here fails the build.
type firstRunHandoff struct {
	w        io.Writer
	log      logger.Logger
	bloc     string
	dryRun   bool
	terminal bool
	// in and askable are where the operator answers the terms question,
	// and whether standard input is a terminal that can.
	in      io.Reader
	askable bool
	open    firstRunVaultOpener
	// ca returns the bloc CA's PEM, or the empty string when the bloc has
	// none, which leaves the system roots alone to verify the page.
	ca func() string
	// options shape the wait. The zero value is the package's defaults.
	options firstrunready.Options
	// wait and browse stand in for the setup page and the browser. Nil
	// means the real ones.
	wait   func(ctx context.Context, target firstrunready.Target, opts firstrunready.Options) error
	browse func(ctx context.Context, link string) error
	// accept signs and sends the terms acceptance, operator names who
	// ran the build, and now is the clock. Nil means the real ones.
	accept   termsAccepter
	operator func() string
	now      func() time.Time
}

// handOffFirstRunCode is the bloc build's last word about the first-run
// code. A later step that deploys the bloc's managing system runs before
// it, so the hand-off finds the link that deploy records.
func (m *Manager) handOffFirstRunCode(ctx context.Context) {
	firstRunHandoff{
		w:        os.Stdout,
		log:      m.log,
		bloc:     m.config.Name,
		dryRun:   m.isDryRun(),
		terminal: term.IsTerminal(int(os.Stdout.Fd())), // #nosec G115 -- a file descriptor fits in int
		in:       os.Stdin,
		askable:  term.IsTerminal(int(os.Stdin.Fd())), // #nosec G115 -- a file descriptor fits in int
		open:     vault.OpenBlocFirstRunVault,
		ca:       m.handOffCA,
		options:  firstrunready.Options{Roots: nil, StatusRoots: nil, Terms: nil, Timeout: 0, Interval: 0, Waiting: nil},
		wait:     nil,
		browse:   nil,
		accept:   nil,
		operator: nil,
		now:      nil,
	}.run(ctx)
}

// handOffCA returns the bloc CA that verifies the setup page, or the empty
// string when the bloc has none.
func (m *Manager) handOffCA() string {
	caPEM, _, err := m.resolveBlocCACert()
	if err != nil {
		m.log.Debugw("No bloc CA for the first-run hand-off, so the system roots alone verify the setup page",
			"bloc", m.config.Name, "error", err)

		return ""
	}

	return caPEM
}

// run hands the code over once. A dry run never opens the vault, and a
// code already shown or handed over is left alone. Output that isn't a
// terminal never shows the code or opens a browser, but an ACME bloc's
// terms are still accepted on the config's consent, or the command that
// accepts them is printed.
func (h firstRunHandoff) run(ctx context.Context) {
	if h.dryRun || h.bloc == "" {
		return
	}

	store, closeVault, err := h.open(h.bloc)
	if err != nil {
		h.unreadable(err)

		return
	}

	defer closeVault()

	state, err := vault.ReadFirstRunState(store, h.bloc)
	if err != nil {
		h.unreadable(err)

		return
	}

	if state.Code == "" || state.Shown {
		return
	}

	terms, stop := h.termsStep(store, state)
	if stop {
		return
	}

	switch {
	case !h.terminal:
		if terms != nil {
			terms.acceptOnly(ctx)
		}

		return
	case state.Link == "":
		if terms != nil && !terms.acceptOnly(ctx) {
			return
		}

		h.display(store)

		return
	}

	h.openOrDisplay(ctx, store, state, terms)
}

// termsStep returns an ACME bloc's terms step, or nil when the bloc has
// none or its terms can't be accepted here. It reports stop when the
// terms can't be accepted and no one can be asked, which leaves the code
// unshown.
func (h firstRunHandoff) termsStep(store vault.FirstRunVault, state vault.FirstRunState) (*acmeTerms, bool) {
	terms := h.acmeTerms(store, state)

	switch {
	case terms == nil:
		return nil, false
	case !terms.consent && (!h.terminal || !h.askable):
		terms.pointAtCommand("the bloc's config doesn't set acme.accept_terms, and no terminal can ask", true)

		return nil, true
	case terms.problem != nil && h.terminal:
		// The terms can't be accepted here, so the hand-off goes on as
		// it would without them and falls back to the display.
		terms.pointAtCommand(refusalDetail(terms.problem), false)

		return nil, false
	}

	return terms, false
}

// openOrDisplay hands the code to the browser once the managing system
// serves a certificate a browser trusts, and otherwise shows it once on
// the terminal, unless the operator declined the terms.
func (h firstRunHandoff) openOrDisplay(ctx context.Context, store vault.FirstRunVault, state vault.FirstRunState, terms *acmeTerms) {
	origin, err := h.handOff(ctx, state, terms)
	if firstrun.CodeOf(err) == CodeTermsDeclined {
		terms.pointAtCommand("the terms weren't accepted at the prompt", true)

		return
	}

	if terms.unfinished(err) {
		terms.pointAtCommand(refusalDetail(err), false)
	}

	if err != nil {
		h.log.Warnw("The first-run code was not handed to the browser, so it is shown once here instead",
			"bloc", h.bloc, "refusal", firstrun.CodeOf(err))

		_, _ = fmt.Fprintf(h.w, "\nocfp didn't open the managing system's first sign-in, because %s.\n", refusalDetail(err))

		h.display(store)

		return
	}

	_, _ = fmt.Fprintf(h.w, "\nOpened the managing system's first sign-in at %s\n", origin)

	err = vault.MarkFirstRunCodeShown(store, h.bloc)
	if err != nil {
		h.log.Warnw("The first-run code was handed to the browser but not marked as shown, so ocfp may hand it over once more",
			"bloc", h.bloc, "error", err)
	}
}

// unreadable reports a vault that couldn't be read, on a terminal only.
func (h firstRunHandoff) unreadable(err error) {
	if !h.terminal {
		h.log.Debugw("Could not read the bloc's first-run code, and no terminal is attached", "bloc", h.bloc, "error", err)

		return
	}

	pointAtFirstRunShow(h.w, h.log, h.bloc, err)
}

// handOff waits for the setup page and opens the link with the code in its
// fragment, and returns the origin it opened. An ACME bloc's terms are
// accepted during the wait.
func (h firstRunHandoff) handOff(ctx context.Context, state vault.FirstRunState, terms *acmeTerms) (string, error) {
	ca := h.blocCA()

	opts := h.options
	opts.Waiting = h.waiting()

	statusCA := ""
	if terms != nil {
		statusCA = terms.deploymentCA
		opts.Terms = terms.hook(false)
	}

	_, _ = fmt.Fprintln(h.w, "\nWaiting for the managing system to serve a certificate a browser trusts "+
		"and its setup page to answer before opening its first sign-in.")

	origin, err := firstrunready.HandOff{
		URL:      state.URL,
		Link:     state.Link,
		Code:     state.Code,
		CA:       ca,
		StatusCA: statusCA,
		Options:  opts,
		Wait:     h.wait,
		Browse:   h.browse,
	}.Run(ctx)
	if err != nil {
		return "", fmt.Errorf("handing the first-run code to the browser: %w", err)
	}

	return origin, nil
}

// blocCA returns the bloc CA's PEM, or the empty string.
func (h firstRunHandoff) blocCA() string {
	if h.ca == nil {
		return ""
	}

	return h.ca()
}

// waiting logs every reason the wait gives and prints each new one, which
// carries the managing system's certificate codes.
func (h firstRunHandoff) waiting() func(string) {
	last := ""

	return func(reason string) {
		h.log.Infow("Waiting for the managing system's setup page", "bloc", h.bloc, "reason", reason)

		if reason != last {
			last = reason
			_, _ = fmt.Fprintf(h.w, "  %s\n", reason)
		}
	}
}

// display falls back to the one-time display of the code on the terminal,
// from the vault that is already open.
func (h firstRunHandoff) display(store vault.FirstRunVault) {
	showFirstRunCodeAtClose(h.w, h.log, h.bloc, false, h.terminal,
		func(string) (vault.FirstRunVault, func(), error) { return store, func() {}, nil })
}

// refusalDetail returns a coded refusal's detail, which holds no secret,
// or a plain reason for any other error, whose text may not be safe to
// print.
func refusalDetail(err error) string {
	var refusal *firstrun.Error
	if errors.As(err, &refusal) {
		return refusal.Detail
	}

	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return "the wait was stopped"
	}

	return "the hand-off failed"
}
