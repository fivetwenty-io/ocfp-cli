package bastion

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/fivetwenty-io/ocfp-cli/firstrun"
	firstrunready "github.com/fivetwenty-io/ocfp-cli/internal/firstrun"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

const (
	handoffURL  = "https://setup.lab.example"
	handoffLink = "https://setup.lab.example/#/setup?code="
)

// handoffRun is one close of the bloc build, with a fake vault, setup page,
// and browser, and a log that records every entry.
type handoffRun struct {
	store         *summaryFirstRunVault
	out           bytes.Buffer
	logs          *observer.ObservedLogs
	opens, closes int
	waits         int
	waitErr       error
	browseErr     error
	mu            sync.Mutex
	opened        []string
	caAsks        int
}

func newHandoffRun(shown, link string) *handoffRun {
	store := summaryVault(shown)
	store.data[vault.FirstRunPublicPath(summaryBloc)] = map[string]interface{}{
		vault.FirstRunURLKey: handoffURL,
	}

	if link != "" {
		store.data[vault.FirstRunPublicPath(summaryBloc)][vault.FirstRunLinkKey] = link
	}

	return &handoffRun{store: store}
}

func (r *handoffRun) handoff(dryRun, terminal bool) firstRunHandoff {
	core, logs := observer.New(zapcore.DebugLevel)
	r.logs = logs

	return firstRunHandoff{
		w:        &r.out,
		log:      zap.New(core).Sugar(),
		bloc:     summaryBloc,
		dryRun:   dryRun,
		terminal: terminal,
		open:     opener(r.store, nil, &r.opens, &r.closes),
		// The bloc CA's text is checked in internal/firstrun. Here the
		// system roots alone stand behind the fake wait.
		ca: func() string {
			r.mu.Lock()
			defer r.mu.Unlock()

			r.caAsks++

			return ""
		},
		options: firstrunready.Options{Roots: nil, Timeout: 0, Interval: 0, Waiting: nil},
		wait: func(_ context.Context, target firstrunready.Target, opts firstrunready.Options) error {
			r.mu.Lock()
			defer r.mu.Unlock()

			r.waits++

			if opts.Waiting != nil {
				opts.Waiting("the setup page isn't up yet")
			}

			if target.Origin != handoffURL {
				return fmt.Errorf("waited on %s", target.Origin)
			}

			return r.waitErr
		},
		browse: func(_ context.Context, link string) error {
			r.mu.Lock()
			defer r.mu.Unlock()

			r.opened = append(r.opened, link)

			return r.browseErr
		},
	}
}

// logged returns every log entry's message and fields as one string.
func (r *handoffRun) logged() string {
	var b strings.Builder

	for _, entry := range r.logs.All() {
		b.WriteString(entry.Message)

		for k, v := range entry.ContextMap() {
			fmt.Fprintf(&b, " %s=%v", k, v)
		}

		b.WriteString("\n")
	}

	return b.String()
}

func normalizedSummaryCode(t *testing.T) string {
	t.Helper()

	norm, err := firstrun.Normalize(summaryCode)
	if err != nil {
		t.Fatal(err)
	}

	return norm
}

// assertNoCodeIn fails when text holds the code in either form.
func assertNoCodeIn(t *testing.T, where, text string) {
	t.Helper()

	if strings.Contains(text, summaryCode) || strings.Contains(text, normalizedSummaryCode(t)) {
		t.Fatalf("the %s holds the first-run code", where)
	}
}

func TestFirstRunHandoffOpensTheBrowserOnceThePageAnswers(t *testing.T) {
	t.Parallel()

	r := newHandoffRun("false", handoffLink)
	r.handoff(false, true).run(context.Background())

	if len(r.opened) != 1 || r.opened[0] != handoffLink+normalizedSummaryCode(t) {
		t.Fatalf("opened %d links, want the recorded link with the code appended once", len(r.opened))
	}

	if !strings.Contains(r.out.String(), "Opened the managing system's first sign-in at "+handoffURL) {
		t.Fatalf("printed %q, want the origin it opened", r.out.String())
	}

	assertNoCodeIn(t, "output", r.out.String())
	assertNoCodeIn(t, "log", r.logged())

	if r.store.shown(summaryBloc) != "true" {
		t.Fatal("the handed-over code wasn't marked shown")
	}

	if r.opens != 1 || r.closes != 1 {
		t.Fatalf("opened the vault %d times and closed it %d times", r.opens, r.closes)
	}

	if r.caAsks != 1 {
		t.Fatalf("asked for the bloc CA %d times, want once", r.caAsks)
	}

	if !strings.Contains(r.logged(), "isn't up yet") {
		t.Fatal("the wait's reasons weren't logged")
	}

	r.out.Reset()
	r.handoff(false, true).run(context.Background())

	if len(r.opened) != 1 || r.out.Len() != 0 {
		t.Fatalf("a second close opened %d links and printed %q", len(r.opened), r.out.String())
	}
}

// TestFirstRunHandoffFallsBackToTheOneTimeDisplay checks every refusal:
// the browser is never handed a link the hand-off refused, the code is
// shown once on the terminal instead, and nothing but that display holds
// the code.
func TestFirstRunHandoffFallsBackToTheOneTimeDisplay(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		link       string
		waitErr    error
		browseErr  error
		wantOpened int
		wantSaid   string
	}{
		"no recorded link": {link: ""},
		"cross-origin link": {
			link:     "https://elsewhere.example/#/setup?code=",
			wantSaid: "origin",
		},
		"link without a fragment": {
			link:     handoffURL + "/setup?code=",
			wantSaid: "because",
		},
		"untrusted certificate": {
			link:     handoffLink,
			waitErr:  &firstrun.Error{Code: firstrunready.CodeLinkUntrusted, Detail: "the setup page's certificate isn't trusted"},
			wantSaid: "certificate isn't trusted",
		},
		"already set up": {
			link:     handoffLink,
			waitErr:  &firstrun.Error{Code: firstrunready.CodeAlreadySetUp, Detail: "the managing system is already set up"},
			wantSaid: "already set up",
		},
		"wait stopped": {
			link:     handoffLink,
			waitErr:  context.Canceled,
			wantSaid: "the wait was stopped",
		},
		"browser fails": {
			link:       handoffLink,
			browseErr:  errors.New("exec: no browser"),
			wantOpened: 1,
			wantSaid:   "local open command failed",
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := newHandoffRun("false", tc.link)
			r.waitErr, r.browseErr = tc.waitErr, tc.browseErr
			r.handoff(false, true).run(context.Background())

			if len(r.opened) != tc.wantOpened {
				t.Fatalf("opened %d links, want %d", len(r.opened), tc.wantOpened)
			}

			out := r.out.String()
			if strings.Count(out, summaryCode) != 1 || !strings.Contains(out, vault.FirstRunCodeSentence) {
				t.Fatalf("printed %q, want the code shown once with its sentence", out)
			}

			if tc.wantSaid != "" && !strings.Contains(out, tc.wantSaid) {
				t.Fatalf("printed %q, want the reason %q", out, tc.wantSaid)
			}

			if strings.Contains(out, tc.link+normalizedSummaryCode(t)) {
				t.Fatal("the output holds the link with the code")
			}

			assertNoCodeIn(t, "log", r.logged())

			if r.store.shown(summaryBloc) != "true" {
				t.Fatal("the displayed code wasn't marked shown")
			}

			if r.closes != r.opens {
				t.Fatal("the vault wasn't closed")
			}
		})
	}
}

func TestFirstRunHandoffDoesNothingItShouldnt(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		dryRun, terminal bool
		shown            string
		wantOpens        int
	}{
		"dry run":        {dryRun: true, terminal: true, shown: "false", wantOpens: 0},
		"not a terminal": {dryRun: false, terminal: false, shown: "false", wantOpens: 0},
		"already shown":  {dryRun: false, terminal: true, shown: "true", wantOpens: 1},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := newHandoffRun(tc.shown, handoffLink)
			r.handoff(tc.dryRun, tc.terminal).run(context.Background())

			if r.out.Len() != 0 || len(r.opened) != 0 || r.waits != 0 {
				t.Fatalf("printed %q, waited %d times, and opened %d links", r.out.String(), r.waits, len(r.opened))
			}

			if r.opens != tc.wantOpens || r.store.shown(summaryBloc) != tc.shown {
				t.Fatalf("opened the vault %d times, want %d; shown is %v", r.opens, tc.wantOpens, r.store.shown(summaryBloc))
			}
		})
	}
}

func TestFirstRunHandoffPointsAtShowWhenTheVaultIsOutOfReach(t *testing.T) {
	t.Parallel()

	r := newHandoffRun("false", handoffLink)
	h := r.handoff(false, true)
	h.open = opener(nil, errors.New("no target"), &r.opens, &r.closes)
	h.run(context.Background())

	if !strings.Contains(r.out.String(), "ocfp first-run show --bloc lab") || len(r.opened) != 0 {
		t.Fatalf("printed %q and opened %d links, want the show command alone", r.out.String(), len(r.opened))
	}
}

func TestFirstRunHandoffWarnsWhenTheMarkFails(t *testing.T) {
	t.Parallel()

	r := newHandoffRun("false", handoffLink)
	r.store.writeErr = errors.New("sealed")
	r.handoff(false, true).run(context.Background())

	if len(r.opened) != 1 {
		t.Fatalf("opened %d links, want 1", len(r.opened))
	}

	if !strings.Contains(r.logged(), "not marked as shown") {
		t.Fatalf("logged %q, want the mark warning", r.logged())
	}

	assertNoCodeIn(t, "log", r.logged())
	assertNoCodeIn(t, "output", r.out.String())
}

func TestRefusalDetailPrintsNoUncodedError(t *testing.T) {
	t.Parallel()

	secret := errors.New("dial " + handoffLink + "AAAQEAYEAUDAOCAJBIFQYDIO")

	if got := refusalDetail(fmt.Errorf("wrapped: %w", secret)); strings.Contains(got, "AAAQ") || strings.Contains(got, handoffLink) {
		t.Fatalf("refusalDetail repeated an uncoded error: %q", got)
	}

	coded := fmt.Errorf("wrapped: %w", &firstrun.Error{Code: "X", Detail: "the detail"})
	if got := refusalDetail(coded); got != "the detail" {
		t.Fatalf("refusalDetail = %q, want the coded detail", got)
	}
}
