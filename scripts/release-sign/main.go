// Command release-sign signs an ocfp release's SHA256SUMS file with the
// release signing key and ships the signature set beside it.
//
// Usage:
//
//	release-sign check [--roots FILE]
//	release-sign sign --sums FILE --out FILE --set-dir DIR [--roots FILE]
//	release-sign resign --repo OWNER/NAME --supported-from VERSION [--dry-run] [--api URL] [--roots FILE]
//	release-sign verify --version VERSION [--roots FILE]
//	release-sign statement --key FILE --serial N --not-before TIME --not-after TIME --out FILE
//	release-sign revocation --sequence N --signed-at TIME [--serials N,N] --out FILE
//
// check proves the signing material before a release build begins. sign
// writes the SSHSIG over the SHA256SUMS file to --out, and the release
// signing key's statement and the root's newest revocation statement,
// each with its signature, into --set-dir. resign gives every published
// release at or above --supported-from a fresh signature set from the
// current key, after proving that its SHA256SUMS file is the one a
// root-approved key signed. verify checks a published release the way a
// workstation does. statement and revocation write the canonical bytes
// that the root signs on the offline machine with ssh-keygen; they read
// only a public key and never touch a private one.
//
// The signing material comes from the environment. OCFP_RELEASE_SIGNING_KEY
// holds the online key as an unencrypted OpenSSH Ed25519 private key.
// OCFP_RELEASE_SIGNING_KEY_STATEMENT and OCFP_RELEASE_SIGNING_KEY_STATEMENT_SIG
// hold the key's statement and the root's signature over it, and
// OCFP_SIGNING_KEY_REVOCATION and OCFP_SIGNING_KEY_REVOCATION_SIG hold the
// root's newest revocation statement and its signature, each as base64 of
// the file's exact bytes. resign and verify read GITHUB_TOKEN.
//
// Every command refuses a key whose window ends within 7 days and warns
// from 21 days before the end. The roots come from the ones built into
// this binary, unless --roots names a file of root key lines, which tests
// and a rehearsal with test keys use.
//
// Exit codes are 0 on success, 1 on a refusal, and 2 on a usage error. No
// output ever holds the key.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/releaseverify"
)

// defaultAPI is the GitHub REST API.
const defaultAPI = "https://api.github.com"

// httpTimeout bounds each API request.
const httpTimeout = 2 * time.Minute

// errUsage marks a usage error, which exits with code 2.
var errUsage = errors.New("usage")

// env is what a command reads from its process, so tests can stand in
// for each part.
type env struct {
	ctx    context.Context //nolint:containedctx // the command's one context, passed down whole
	getenv func(string) string
	now    func() time.Time
	stdout io.Writer
	stderr io.Writer
	http   *http.Client
}

// warn writes a warning that a GitHub Actions log shows as an annotation.
func (e env) warn(msg string) {
	if msg == "" {
		return
	}

	_, _ = fmt.Fprintf(e.stderr, "::warning title=Release signing::%s\n", msg)
}

func main() {
	e := env{
		ctx:    context.Background(),
		getenv: os.Getenv,
		now:    time.Now,
		stdout: os.Stdout,
		stderr: os.Stderr,
		http:   &http.Client{Timeout: httpTimeout},
	}

	os.Exit(run(e, os.Args[1:]))
}

// run dispatches a command and maps its error onto an exit code.
func run(e env, args []string) int {
	err := dispatch(e, args)

	switch {
	case err == nil:
		return 0
	case errors.Is(err, errUsage):
		_, _ = fmt.Fprintf(e.stderr, "release-sign: %v\n", err)

		return 2
	default:
		_, _ = fmt.Fprintf(e.stderr, "::error title=Release signing::%v\n", err)

		return 1
	}
}

func dispatch(e env, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("%w: release-sign check|sign|resign|verify|statement|revocation [flags]", errUsage)
	}

	fs := flag.NewFlagSet("release-sign "+args[0], flag.ContinueOnError)
	fs.SetOutput(e.stderr)

	roots := fs.String("roots", "", "a file of root key lines, in place of the built-in roots")

	switch args[0] {
	case "check":
		if err := parse(fs, args[1:]); err != nil {
			return err
		}

		return runCheck(e, *roots)
	case "sign":
		sums := fs.String("sums", "", "the release's SHA256SUMS file")
		out := fs.String("out", "", "where to write the SSHSIG over the SHA256SUMS file")
		setDir := fs.String("set-dir", "", "the directory for the statement and the revocation")

		if err := parse(fs, args[1:]); err != nil {
			return err
		}

		return runSign(e, *sums, *out, *setDir, *roots)
	case "resign":
		repo := fs.String("repo", "", "the repository whose releases to re-sign, as OWNER/NAME")
		from := fs.String("supported-from", "", "the oldest release version to re-sign")
		dryRun := fs.Bool("dry-run", false, "report what would be re-signed and change nothing")
		api := fs.String("api", defaultAPI, "the GitHub REST API address")

		if err := parse(fs, args[1:]); err != nil {
			return err
		}

		gh := ghClient{http: e.http, api: *api, repo: *repo, token: e.getenv("GITHUB_TOKEN")}

		return runResign(e, gh, *from, *roots, *dryRun)
	case "verify":
		version := fs.String("version", "", "the release version to verify")

		if err := parse(fs, args[1:]); err != nil {
			return err
		}

		src := releaseverify.DefaultSource(e.getenv("GITHUB_TOKEN"))
		src.Client = e.http

		return runVerify(e, src, *version, *roots)
	case "statement":
		key := fs.String("key", "", "the release signing key's public key file")
		serial := fs.String("serial", "", "the key's serial, one more than the last key's")
		from := fs.String("not-before", "", "the start of the key's window, in RFC 3339 UTC")
		to := fs.String("not-after", "", "the end of the key's window, in RFC 3339 UTC")
		out := fs.String("out", "", "where to write the statement")

		if err := parse(fs, args[1:]); err != nil {
			return err
		}

		return runStatement(e, *key, *serial, *from, *to, *out)
	case "revocation":
		sequence := fs.String("sequence", "", "the revocation's sequence, one more than the last one's")
		at := fs.String("signed-at", "", "when the root signs it, in RFC 3339 UTC")
		serials := fs.String("serials", "", "the withdrawn key serials, comma separated")
		out := fs.String("out", "", "where to write the revocation statement")

		if err := parse(fs, args[1:]); err != nil {
			return err
		}

		return runRevocation(e, *sequence, *at, *serials, *out)
	default:
		return fmt.Errorf("%w: unknown command %q; want check, sign, resign, verify, statement, or revocation", errUsage, args[0])
	}
}

func parse(fs *flag.FlagSet, args []string) error {
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("%w: %v", errUsage, err) //nolint:errorlint // the flag error is text for the operator
	}

	if fs.NArg() > 0 {
		return fmt.Errorf("%w: unexpected arguments %v", errUsage, fs.Args())
	}

	return nil
}
