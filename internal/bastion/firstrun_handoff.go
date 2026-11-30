package bastion

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"golang.org/x/term"

	"github.com/fivetwenty-io/ocfp-cli/firstrun"
	firstrunready "github.com/fivetwenty-io/ocfp-cli/internal/firstrun"
	"github.com/fivetwenty-io/ocfp-cli/internal/logger"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

// firstRunHandoff is the bloc build's close for the first-run code. When
// the bloc's managing system recorded a link, it waits for the setup page
// to answer over verified TLS and hands the code to the operator's browser
// in the link's fragment. Otherwise, or when the hand-off is refused, it
// falls back to the one-time display on the workstation's terminal. The
// code is a convenience at this point, so nothing here fails the build.
type firstRunHandoff struct {
	w        io.Writer
	log      logger.Logger
	bloc     string
	dryRun   bool
	terminal bool
	open     firstRunVaultOpener
	// ca returns the bloc CA's PEM, or the empty string when the bloc has
	// none, which leaves the system roots alone to verify the page.
	ca func() string
	// options shape the wait. The zero value is the package's defaults.
	options firstrunready.Options
	// wait and browse stand in for the setup page and the browser. Nil
	// means the real ones.
	wait   func(ctx context.Context, target firstrunready.Target, opts firstrunready.Options) error
	browse func(ctx context.Context, link string) error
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
		open:     vault.OpenBlocFirstRunVault,
		ca:       m.handOffCA,
		options:  firstrunready.Options{Roots: nil, Timeout: 0, Interval: 0, Waiting: nil},
		wait:     nil,
		browse:   nil,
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

// run hands the code over once. A dry run and output that isn't a terminal
// never open the vault, and a code already shown or handed over is left
// alone.
func (h firstRunHandoff) run(ctx context.Context) {
	if h.dryRun || !h.terminal || h.bloc == "" {
		return
	}

	store, closeVault, err := h.open(h.bloc)
	if err != nil {
		pointAtFirstRunShow(h.w, h.log, h.bloc, err)

		return
	}

	defer closeVault()

	state, err := vault.ReadFirstRunState(store, h.bloc)
	if err != nil {
		pointAtFirstRunShow(h.w, h.log, h.bloc, err)

		return
	}

	if state.Code == "" || state.Shown {
		return
	}

	if state.Link == "" {
		h.display(store)

		return
	}

	origin, err := h.handOff(ctx, state)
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

// handOff waits for the setup page and opens the link with the code in its
// fragment, and returns the origin it opened.
func (h firstRunHandoff) handOff(ctx context.Context, state vault.FirstRunState) (string, error) {
	ca := ""
	if h.ca != nil {
		ca = h.ca()
	}

	opts := h.options
	opts.Waiting = func(reason string) {
		h.log.Infow("Waiting for the managing system's setup page", "bloc", h.bloc, "reason", reason)
	}

	_, _ = fmt.Fprintln(h.w, "\nWaiting for the managing system's setup page to answer before opening its first sign-in.")

	origin, err := firstrunready.HandOff{
		URL:     state.URL,
		Link:    state.Link,
		Code:    state.Code,
		CA:      ca,
		Options: opts,
		Wait:    h.wait,
		Browse:  h.browse,
	}.Run(ctx)
	if err != nil {
		return "", fmt.Errorf("handing the first-run code to the browser: %w", err)
	}

	return origin, nil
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
