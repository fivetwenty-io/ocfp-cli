package commands

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/firstrun"
	firstrunready "github.com/fivetwenty-io/ocfp-cli/internal/firstrun"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

const (
	firstRunCmdLink = "https://manage.example.test/#/setup?code="
	firstRunCmdURL  = "https://manage.example.test"
)

// firstRunTestDeps wires the first-run commands to a fake vault, a fake
// terminal check, scripted input, and a browser that records its target.
type firstRunTestDeps struct {
	store    *fakeFirstRunVault
	out      bytes.Buffer
	opened   []string
	opens    int
	closes   int
	openErr  error
	terminal bool
	input    string
	ca       string
	caErr    error
	waits    []firstrunready.Target
	waitErr  error
	reasons  []string
}

func (d *firstRunTestDeps) deps() firstRunDeps {
	return firstRunDeps{
		openVault: func(bloc string) (vault.FirstRunVault, func(), error) {
			d.opens++

			if bloc != firstRunCmdBloc {
				return nil, nil, errors.New("opened the wrong bloc's vault")
			}

			if d.openErr != nil {
				return nil, nil, d.openErr
			}

			return d.store, func() { d.closes++ }, nil
		},
		terminal: func() bool { return d.terminal },
		in:       strings.NewReader(d.input),
		out:      &d.out,
		browse: func(_ context.Context, target string) error {
			d.opened = append(d.opened, target)

			return nil
		},
		blocCA: func(bloc string) (string, error) {
			if bloc != firstRunCmdBloc {
				return "", errors.New("read the wrong bloc's CA")
			}

			return d.ca, d.caErr
		},
		wait: func(_ context.Context, target firstrunready.Target, opts firstrunready.Options) error {
			d.waits = append(d.waits, target)

			for _, reason := range d.reasons {
				opts.Waiting(reason)
			}

			return d.waitErr
		},
	}
}

func newFirstRunTestDeps(terminal bool, input string) *firstRunTestDeps {
	store := newFakeFirstRunVault()
	store.put(vault.FirstRunCodePath(firstRunCmdBloc), vault.FirstRunCodeKey, firstRunCmdCode)
	store.put(vault.FirstRunCodePath(firstRunCmdBloc), vault.FirstRunShownKey, "false")
	store.put(vault.FirstRunPublicPath(firstRunCmdBloc), vault.FirstRunPublicKey, firstRunCmdPublic)

	return &firstRunTestDeps{store: store, terminal: terminal, input: input}
}

func TestFirstRunShowPrintsTheCodeAfterConfirmation(t *testing.T) {
	t.Parallel()

	d := newFirstRunTestDeps(true, "y\n")

	err := runFirstRunShow(d.deps(), firstRunCmdBloc)
	if err != nil {
		t.Fatal(err)
	}

	if strings.Count(d.out.String(), firstRunCmdCode) != 1 {
		t.Fatalf("printed %q, want the code once", d.out.String())
	}

	if !strings.Contains(d.out.String(), vault.FirstRunCodeSentence) {
		t.Fatal("the code was printed without its sentence")
	}

	if d.store.get(vault.FirstRunCodePath(firstRunCmdBloc), vault.FirstRunShownKey) != "true" {
		t.Fatal("show didn't mark the code shown")
	}

	if d.closes != d.opens {
		t.Fatal("the vault wasn't closed")
	}
}

func TestFirstRunShowRefusesWithoutConfirmation(t *testing.T) {
	t.Parallel()

	for name, input := range map[string]string{"no": "n\n", "empty": "\n", "end of input": "", "other": "maybe\n"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			d := newFirstRunTestDeps(true, input)

			err := runFirstRunShow(d.deps(), firstRunCmdBloc)
			if firstrun.CodeOf(err) != codeFirstRunNotConfirmed {
				t.Fatalf("got %v, want %s", err, codeFirstRunNotConfirmed)
			}

			if strings.Contains(d.out.String(), firstRunCmdCode) {
				t.Fatal("the code was printed without confirmation")
			}
		})
	}
}

// TestFirstRunShowRefusesOutputThatIsntATerminal checks the coded refusal
// and that it comes before the vault is opened or a prompt is printed.
func TestFirstRunShowRefusesOutputThatIsntATerminal(t *testing.T) {
	t.Parallel()

	d := newFirstRunTestDeps(false, "y\n")

	err := runFirstRunShow(d.deps(), firstRunCmdBloc)
	if firstrun.CodeOf(err) != codeFirstRunOutputNotTerminal {
		t.Fatalf("got %v, want %s", err, codeFirstRunOutputNotTerminal)
	}

	if d.opens != 0 || d.out.Len() != 0 {
		t.Fatalf("opened the vault %d times and printed %q", d.opens, d.out.String())
	}
}

func TestFirstRunShowRefusesABlocWithNoCode(t *testing.T) {
	t.Parallel()

	d := newFirstRunTestDeps(true, "y\n")
	d.store = newFakeFirstRunVault()

	err := runFirstRunShow(d.deps(), firstRunCmdBloc)
	if firstrun.CodeOf(err) != codeFirstRunCodeMissing {
		t.Fatalf("got %v, want %s", err, codeFirstRunCodeMissing)
	}

	if !strings.Contains(err.Error(), "ocfp first-run rotate --bloc lab") {
		t.Fatalf("the refusal %q doesn't name the rotation", err)
	}
}

func TestFirstRunCommandsRefuseNoBloc(t *testing.T) {
	t.Parallel()

	d := newFirstRunTestDeps(true, "y\n")

	for name, run := range map[string]func() error{
		"show":   func() error { return runFirstRunShow(d.deps(), "") },
		"open":   func() error { return runFirstRunOpen(context.Background(), d.deps(), "") },
		"rotate": func() error { return runFirstRunRotate(d.deps(), "", false) },
	} {
		if err := run(); !errors.Is(err, ErrBlocFlagOrEnvVarRequired) {
			t.Fatalf("%s gave %v", name, err)
		}
	}

	if d.opens != 0 {
		t.Fatal("a command opened a vault with no bloc")
	}
}

// TestFirstRunOpenHandsTheLinkToTheBrowser checks that the browser gets
// the recorded link with the code appended, and that only the address is
// printed.
func TestFirstRunOpenHandsTheLinkToTheBrowser(t *testing.T) {
	t.Parallel()

	for name, terminal := range map[string]bool{"terminal": true, "not a terminal": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			d := newFirstRunTestDeps(terminal, "")
			d.store.put(vault.FirstRunPublicPath(firstRunCmdBloc), vault.FirstRunLinkKey, firstRunCmdLink)
			d.store.put(vault.FirstRunPublicPath(firstRunCmdBloc), vault.FirstRunURLKey, firstRunCmdURL)

			err := runFirstRunOpen(context.Background(), d.deps(), firstRunCmdBloc)
			if err != nil {
				t.Fatal(err)
			}

			norm, _ := firstrun.Normalize(firstRunCmdCode)
			if len(d.opened) != 1 || d.opened[0] != firstRunCmdLink+norm {
				t.Fatalf("the browser got %v", d.opened)
			}

			if strings.Contains(d.out.String(), norm) || strings.Contains(d.out.String(), firstRunCmdCode) {
				t.Fatal("open printed the code")
			}

			if !strings.Contains(d.out.String(), firstRunCmdURL) {
				t.Fatalf("printed %q, want the address", d.out.String())
			}

			if d.store.get(vault.FirstRunCodePath(firstRunCmdBloc), vault.FirstRunShownKey) != "true" {
				t.Fatal("a verified open did not mark the code shown")
			}

			if len(d.waits) != 1 {
				t.Fatalf("open asked the setup page %d times, want once", len(d.waits))
			}
		})
	}
}

// TestFirstRunOpenRefusesALinkWithNoRecordedAddress checks that the link
// is never opened without the recorded address to check it against.
func TestFirstRunOpenRefusesALinkWithNoRecordedAddress(t *testing.T) {
	t.Parallel()

	d := newFirstRunTestDeps(true, "")
	d.store.put(vault.FirstRunPublicPath(firstRunCmdBloc), vault.FirstRunLinkKey, firstRunCmdLink)

	err := runFirstRunOpen(context.Background(), d.deps(), firstRunCmdBloc)
	if firstrun.CodeOf(err) != firstrunready.CodeLinkInvalid {
		t.Fatalf("got %v, want %s", err, firstrunready.CodeLinkInvalid)
	}

	if len(d.opened) != 0 || len(d.waits) != 0 {
		t.Fatal("the link was asked or opened without a recorded address")
	}
}

func TestFirstRunOpenSaysNothingHasDeployed(t *testing.T) {
	t.Parallel()

	d := newFirstRunTestDeps(true, "")

	err := runFirstRunOpen(context.Background(), d.deps(), firstRunCmdBloc)
	if firstrun.CodeOf(err) != codeFirstRunNotDeployed {
		t.Fatalf("got %v, want %s", err, codeFirstRunNotDeployed)
	}

	if !strings.Contains(err.Error(), "no managing system in this bloc has finished deploying") {
		t.Fatalf("the refusal %q doesn't say why", err)
	}

	if len(d.opened) != 0 {
		t.Fatal("the browser was opened")
	}
}

// TestFirstRunOpenRefusesALinkThatFailsACheck checks that plain open
// refuses, before any ask or browser, a link that isn't https, is on
// another origin, has no fragment marker, or fails certificate
// verification, and that each refusal falls back to the one-time display
// without marking the code shown.
func TestFirstRunOpenRefusesALinkThatFailsACheck(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		link      string
		waitErr   error
		wantCode  string
		wantWaits int
	}{
		"http link":         {link: "http://manage.example.test/#/setup?code=", wantCode: firstrunready.CodeLinkInvalid},
		"file link":         {link: "file:///etc/passwd#", wantCode: firstrunready.CodeLinkInvalid},
		"userinfo":          {link: "https://user@manage.example.test/#/setup?code=", wantCode: firstrunready.CodeLinkInvalid},
		"control character": {link: "https://manage.example.test/\n#/setup?code=", wantCode: firstrunready.CodeLinkInvalid},
		"extra argument":    {link: "https://manage.example.test/#/setup?code= --new-window", wantCode: firstrunready.CodeLinkInvalid},
		"no fragment":       {link: "https://manage.example.test/setup?code=", wantCode: firstrunready.CodeLinkInvalid},
		"another origin":    {link: "https://other.example.test/#", wantCode: firstrunready.CodeLinkCrossOrigin},
		"failed certificate": {
			link:      firstRunCmdLink,
			waitErr:   &firstrun.Error{Code: firstrunready.CodeLinkUntrusted, Detail: "the setup page's certificate isn't trusted"},
			wantCode:  firstrunready.CodeLinkUntrusted,
			wantWaits: 1,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			d := newDeployedFirstRunTestDeps(tc.link)
			d.waitErr = tc.waitErr

			err := runFirstRunOpen(context.Background(), d.deps(), firstRunCmdBloc)
			if firstrun.CodeOf(err) != tc.wantCode {
				t.Fatalf("open = %v, want %s", err, tc.wantCode)
			}

			if len(d.opened) != 0 || len(d.waits) != tc.wantWaits {
				t.Fatalf("opened %d links and asked %d times", len(d.opened), len(d.waits))
			}

			if !strings.Contains(err.Error(), "ocfp first-run show --bloc "+firstRunCmdBloc) {
				t.Fatalf("the refusal %q doesn't point at show", err)
			}

			norm, _ := firstrun.Normalize(firstRunCmdCode)
			if strings.Contains(err.Error()+d.out.String(), norm) || strings.Contains(err.Error()+d.out.String(), firstRunCmdCode) {
				t.Fatal("the refusal or the output holds the code")
			}

			if d.store.get(vault.FirstRunCodePath(firstRunCmdBloc), vault.FirstRunShownKey) != "false" {
				t.Fatal("a refused open marked the code shown")
			}
		})
	}
}

// TestFirstRunShowAfterAVerifiedOpenSeesTheCodeShown checks that show
// treats the code as already shown once open handed it off.
func TestFirstRunShowAfterAVerifiedOpenSeesTheCodeShown(t *testing.T) {
	t.Parallel()

	d := newDeployedFirstRunTestDeps(firstRunCmdLink)

	err := runFirstRunOpen(context.Background(), d.deps(), firstRunCmdBloc)
	if err != nil {
		t.Fatal(err)
	}

	state, err := readFirstRunCode(d.deps(), firstRunCmdBloc)
	if err != nil {
		t.Fatal(err)
	}

	if !state.Shown {
		t.Fatal("the code is not marked shown after a verified open")
	}
}

func TestFirstRunOpenReportsABrowserFailureWithoutTheCode(t *testing.T) {
	t.Parallel()

	d := newFirstRunTestDeps(true, "")
	d.store.put(vault.FirstRunPublicPath(firstRunCmdBloc), vault.FirstRunLinkKey, firstRunCmdLink)

	deps := d.deps()
	deps.browse = func(_ context.Context, target string) error {
		return errors.New("exec: no browser for " + target)
	}

	err := runFirstRunOpen(context.Background(), deps, firstRunCmdBloc)
	if err == nil {
		t.Fatal("a failed browser was reported as success")
	}

	norm, _ := firstrun.Normalize(firstRunCmdCode)
	if strings.Contains(err.Error(), norm) || strings.Contains(err.Error(), firstRunCmdCode) {
		t.Fatalf("the error %q holds the code", err)
	}
}

// TestFirstRunRotateShowsTheNewCodeOnce checks the interactive rotation:
// both leaves change, the new code is shown once, and it is marked shown.
func TestFirstRunRotateShowsTheNewCodeOnce(t *testing.T) {
	t.Parallel()

	d := newFirstRunTestDeps(true, "")

	err := runFirstRunRotate(d.deps(), firstRunCmdBloc, false)
	if err != nil {
		t.Fatal(err)
	}

	code, _ := d.store.get(vault.FirstRunCodePath(firstRunCmdBloc), vault.FirstRunCodeKey).(string)
	if code == firstRunCmdCode || code == "" {
		t.Fatal("the code didn't change")
	}

	if strings.Count(d.out.String(), code) != 1 || !strings.Contains(d.out.String(), vault.FirstRunCodeSentence) {
		t.Fatalf("printed %q, want the new code once with its sentence", d.out.String())
	}

	want, _ := firstrun.PublicFor(code)
	if d.store.get(vault.FirstRunPublicPath(firstRunCmdBloc), vault.FirstRunPublicKey) != want {
		t.Fatal("the public half isn't the new code's")
	}

	if d.store.get(vault.FirstRunCodePath(firstRunCmdBloc), vault.FirstRunShownKey) != "true" {
		t.Fatal("the shown code isn't marked shown")
	}
}

// TestFirstRunRotateQuietPrintsNothingSecret checks the deploy's form: it
// rotates with no terminal, prints no code, and leaves shown false.
func TestFirstRunRotateQuietPrintsNothingSecret(t *testing.T) {
	t.Parallel()

	d := newFirstRunTestDeps(false, "")

	err := runFirstRunRotate(d.deps(), firstRunCmdBloc, true)
	if err != nil {
		t.Fatal(err)
	}

	code, _ := d.store.get(vault.FirstRunCodePath(firstRunCmdBloc), vault.FirstRunCodeKey).(string)
	if code == firstRunCmdCode {
		t.Fatal("the code didn't change")
	}

	norm, _ := firstrun.Normalize(code)
	if strings.Contains(d.out.String(), code) || strings.Contains(d.out.String(), norm) {
		t.Fatal("the quiet rotation printed the code")
	}

	if d.store.get(vault.FirstRunCodePath(firstRunCmdBloc), vault.FirstRunShownKey) != "false" {
		t.Fatal("the quiet rotation marked the code shown")
	}
}

// TestFirstRunRotateRefusesToShowToAFile checks that the showing form
// refuses output that isn't a terminal before it changes anything.
func TestFirstRunRotateRefusesToShowToAFile(t *testing.T) {
	t.Parallel()

	d := newFirstRunTestDeps(false, "")

	err := runFirstRunRotate(d.deps(), firstRunCmdBloc, false)
	if firstrun.CodeOf(err) != codeFirstRunOutputNotTerminal {
		t.Fatalf("got %v, want %s", err, codeFirstRunOutputNotTerminal)
	}

	if d.store.get(vault.FirstRunCodePath(firstRunCmdBloc), vault.FirstRunCodeKey) != firstRunCmdCode {
		t.Fatal("the refused rotation changed the code")
	}

	if !strings.Contains(err.Error(), "--quiet") {
		t.Fatalf("the refusal %q doesn't name --quiet", err)
	}
}

func TestFirstRunCommandsReportAnUnreachableVault(t *testing.T) {
	t.Parallel()

	d := newFirstRunTestDeps(true, "y\n")
	d.openErr = errors.New("no target for the bloc")

	if err := runFirstRunShow(d.deps(), firstRunCmdBloc); err == nil || !strings.Contains(err.Error(), "no target") {
		t.Fatalf("show gave %v", err)
	}

	if err := runFirstRunOpen(context.Background(), d.deps(), firstRunCmdBloc); err == nil {
		t.Fatal("open succeeded with no vault")
	}

	if err := runFirstRunRotate(d.deps(), firstRunCmdBloc, true); err == nil {
		t.Fatal("rotate succeeded with no vault")
	}
}

// TestFirstRunCommandTree checks the command's shape: three subcommands,
// --quiet on rotate only, and --bloc reachable on each.
func TestFirstRunCommandTree(t *testing.T) {
	t.Parallel()

	cmd := NewFirstRunCmd()
	if cmd.Use != "first-run" {
		t.Fatalf("Use = %q", cmd.Use)
	}

	names := map[string]bool{}
	for _, sub := range cmd.Commands() {
		names[sub.Name()] = true

		if sub.Flags().Lookup("bloc") == nil {
			t.Errorf("%s has no --bloc", sub.Name())
		}

		if (sub.Flags().Lookup("quiet") != nil) != (sub.Name() == "rotate") {
			t.Errorf("%s has the wrong --quiet", sub.Name())
		}
	}

	for _, want := range []string{"show", "open", "rotate"} {
		if !names[want] {
			t.Errorf("no %s subcommand", want)
		}
	}
}

// newDeployedFirstRunTestDeps is a bloc whose managing system recorded its
// address and link.
func newDeployedFirstRunTestDeps(link string) *firstRunTestDeps {
	d := newFirstRunTestDeps(true, "")
	d.store.put(vault.FirstRunPublicPath(firstRunCmdBloc), vault.FirstRunURLKey, firstRunCmdURL)
	d.store.put(vault.FirstRunPublicPath(firstRunCmdBloc), vault.FirstRunLinkKey, link)

	return d
}

var waitOpen = firstRunOpenOptions{wait: true, timeout: time.Minute}

func TestFirstRunOpenWaitOpensOnceThePageAnswers(t *testing.T) {
	t.Parallel()

	d := newDeployedFirstRunTestDeps(firstRunCmdLink)
	d.reasons = []string{"the setup page isn't up yet", "the setup page isn't up yet", "it has no public half yet"}

	err := runFirstRunOpenWith(context.Background(), d.deps(), firstRunCmdBloc, waitOpen)
	if err != nil {
		t.Fatal(err)
	}

	norm, _ := firstrun.Normalize(firstRunCmdCode)

	if len(d.waits) != 1 || d.waits[0].Origin != firstRunCmdURL {
		t.Fatalf("waited on %v, want the recorded origin once", d.waits)
	}

	if len(d.opened) != 1 || d.opened[0] != firstRunCmdLink+norm {
		t.Fatalf("opened %d links, want the link with the code once", len(d.opened))
	}

	out := d.out.String()
	if strings.Contains(out, norm) || strings.Contains(out, firstRunCmdCode) {
		t.Fatal("open --wait printed the code")
	}

	if !strings.Contains(out, "Opened the managing system's first sign-in at "+firstRunCmdURL) {
		t.Fatalf("printed %q, want the origin", out)
	}

	if strings.Count(out, "isn't up yet") != 1 || !strings.Contains(out, "no public half yet") {
		t.Fatalf("printed %q, want each new reason once", out)
	}

	if d.store.get(vault.FirstRunCodePath(firstRunCmdBloc), vault.FirstRunShownKey) != "true" {
		t.Fatal("open --wait did not mark the code shown")
	}
}

func TestFirstRunOpenWaitRefusesWithoutOpening(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		link      string
		ca        string
		waitErr   error
		wantCode  string
		wantWaits int
	}{
		"cross-origin link": {
			link:     "https://elsewhere.example.test/#/setup?code=",
			wantCode: firstrunready.CodeLinkCrossOrigin,
		},
		"bloc CA without a certificate": {
			link:     firstRunCmdLink,
			ca:       "not a certificate",
			wantCode: firstrunready.CodeCAInvalid,
		},
		"untrusted certificate": {
			link:      firstRunCmdLink,
			waitErr:   &firstrun.Error{Code: firstrunready.CodeLinkUntrusted, Detail: "the setup page's certificate isn't trusted"},
			wantCode:  firstrunready.CodeLinkUntrusted,
			wantWaits: 1,
		},
		"already set up": {
			link:      firstRunCmdLink,
			waitErr:   &firstrun.Error{Code: firstrunready.CodeAlreadySetUp, Detail: "the managing system is already set up"},
			wantCode:  firstrunready.CodeAlreadySetUp,
			wantWaits: 1,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			d := newDeployedFirstRunTestDeps(tc.link)
			d.ca, d.waitErr = tc.ca, tc.waitErr

			err := runFirstRunOpenWith(context.Background(), d.deps(), firstRunCmdBloc, waitOpen)
			if firstrun.CodeOf(err) != tc.wantCode {
				t.Fatalf("open --wait = %v, want %s", err, tc.wantCode)
			}

			if len(d.opened) != 0 || len(d.waits) != tc.wantWaits {
				t.Fatalf("opened %d links and waited %d times", len(d.opened), len(d.waits))
			}

			if !strings.Contains(err.Error(), "ocfp first-run show --bloc "+firstRunCmdBloc) {
				t.Fatalf("the refusal %q doesn't point at show", err)
			}

			norm, _ := firstrun.Normalize(firstRunCmdCode)
			if strings.Contains(err.Error()+d.out.String(), norm) {
				t.Fatal("the refusal or the output holds the code")
			}
		})
	}
}

func TestFirstRunOpenWaitUsesTheSystemRootsWithoutABlocCA(t *testing.T) {
	t.Parallel()

	d := newDeployedFirstRunTestDeps(firstRunCmdLink)
	d.caErr = errors.New("no CA in this bloc's vault")

	err := runFirstRunOpenWith(context.Background(), d.deps(), firstRunCmdBloc, waitOpen)
	if err != nil {
		t.Fatal(err)
	}

	if len(d.waits) != 1 || len(d.opened) != 1 {
		t.Fatalf("waited %d times and opened %d links, want one of each", len(d.waits), len(d.opened))
	}
}

func TestFirstRunOpenWaitRefusesANonPositiveTimeout(t *testing.T) {
	t.Parallel()

	d := newDeployedFirstRunTestDeps(firstRunCmdLink)

	err := runFirstRunOpenWith(context.Background(), d.deps(), firstRunCmdBloc, firstRunOpenOptions{wait: true, timeout: 0})
	if firstrun.CodeOf(err) != codeFirstRunWaitInvalid || len(d.waits) != 0 || len(d.opened) != 0 {
		t.Fatalf("open --wait --timeout 0 = %v, waited %d, opened %d", err, len(d.waits), len(d.opened))
	}
}

func TestFirstRunOpenHasTheWaitFlags(t *testing.T) {
	t.Parallel()

	cmd := newFirstRunOpenCmd()

	wait := cmd.Flags().Lookup("wait")
	if wait == nil || wait.DefValue != "false" {
		t.Fatal("open has no --wait flag that defaults to off")
	}

	timeout := cmd.Flags().Lookup("timeout")
	if timeout == nil || timeout.DefValue != firstrunready.DefaultTimeout.String() {
		t.Fatal("open has no --timeout flag that defaults to the wait's default")
	}
}

// TestFirstRunOpenFilesNameNoProduct checks that the first-run command and
// its tests never name the closed managing system.
func TestFirstRunOpenFilesNameNoProduct(t *testing.T) {
	t.Parallel()

	product := "cos" + "mos"

	for _, name := range []string{"firstrun.go", "firstrun_cmd_test.go"} {
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}

		if strings.Contains(strings.ToLower(string(data)), product) {
			t.Fatalf("%s names the managing system's product", name)
		}
	}
}
