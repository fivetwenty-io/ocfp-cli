package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/releaseverify"
	"github.com/fivetwenty-io/ocfp-cli/sigchain"
	"golang.org/x/crypto/ssh"
)

func writePublicKey(t *testing.T, f *fixture) string {
	t.Helper()

	path := filepath.Join(f.dir, "online.pub")
	if err := os.WriteFile(path, ssh.MarshalAuthorizedKey(pubOf(t, f.online)), 0o600); err != nil {
		t.Fatal(err)
	}

	return path
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()

	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	return b
}

// TestCeremonyOutputSignsARelease walks a key ceremony with test keys:
// statement and revocation write the bytes, the root signs them, and sign
// uses them to publish a set a workstation accepts.
func TestCeremonyOutputSignsARelease(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	stPath := filepath.Join(f.dir, releaseverify.StatementFile)
	revPath := filepath.Join(f.dir, releaseverify.RevocationFile)
	h := &harness{vars: map[string]string{}, now: testNow}

	if code := h.run("statement", "--key", writePublicKey(t, f), "--serial", "4",
		"--not-before", testNotBefore.Format("2006-01-02T15:04:05Z"), "--not-after", testNotAfter.Format("2006-01-02T15:04:05Z"),
		"--out", stPath); code != 0 {
		t.Fatalf("statement: exit %d\n%s", code, h.stderr.String())
	}

	if !strings.Contains(h.stdout.String(), "ssh-keygen -Y sign -f <root key> -n "+sigchain.CLIRelease.StatementDomain) {
		t.Errorf("statement does not give the signing command\n%s", h.stdout.String())
	}

	if code := h.run("revocation", "--sequence", "1", "--signed-at", "2026-11-01T00:00:00Z", "--out", revPath); code != 0 {
		t.Fatalf("revocation: exit %d\n%s", code, h.stderr.String())
	}

	st, rev := readFile(t, stPath), readFile(t, revPath)

	vars := map[string]string{
		envKey:           keyText(t, f.online),
		envStatement:     b64(st),
		envStatementSig:  b64(signed(t, f.root, sigchain.CLIRelease.StatementDomain, st)),
		envRevocation:    b64(rev),
		envRevocationSig: b64(signed(t, f.root, sigchain.RevocationDomain, rev)),
	}

	p := writeSums(t, f, "0.7.0")
	signer := &harness{vars: vars, now: testNow}

	if code := signer.run(signArgs(f, t, p)...); code != 0 {
		t.Fatalf("sign: exit %d\n%s", code, signer.stderr.String())
	}

	if _, err := releaseverify.Verify(f.trust(t), "0.7.0", readSet(t, p.sums, p.sig, p.setDir), testNow); err != nil {
		t.Fatalf("the set does not verify: %v", err)
	}
}

func TestStatementRefusesBadInput(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	key := writePublicKey(t, f)
	notAKey := filepath.Join(f.dir, "not.pub")

	if err := os.WriteFile(notAKey, []byte("not a key\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	existing := filepath.Join(f.dir, "existing.json")
	if err := os.WriteFile(existing, []byte("signed already"), 0o600); err != nil {
		t.Fatal(err)
	}

	cases := map[string]struct {
		args []string
		code int
		out  string
	}{
		"a window over 92 days": {
			args: []string{"--key", key, "--serial", "1", "--not-before", "2027-01-01T00:00:00Z", "--not-after", "2027-04-04T00:00:00Z"},
			code: 1, out: "longer than 92 days",
		},
		"a time that is not UTC": {
			args: []string{"--key", key, "--serial", "1", "--not-before", "2027-01-01T00:00:00+02:00", "--not-after", "2027-03-01T00:00:00Z"},
			code: 2, out: "whole second in UTC",
		},
		"a fractional second": {
			args: []string{"--key", key, "--serial", "1", "--not-before", "2027-01-01T00:00:00.5Z", "--not-after", "2027-03-01T00:00:00Z"},
			code: 2, out: "whole second in UTC",
		},
		"a zero serial": {
			args: []string{"--key", key, "--serial", "0", "--not-before", "2027-01-01T00:00:00Z", "--not-after", "2027-03-01T00:00:00Z"},
			code: 2, out: "positive whole number",
		},
		"no window end": {
			args: []string{"--key", key, "--serial", "1", "--not-before", "2027-01-01T00:00:00Z"},
			code: 2, out: "--not-after is required",
		},
		"an end before the start": {
			args: []string{"--key", key, "--serial", "1", "--not-before", "2027-03-01T00:00:00Z", "--not-after", "2027-01-01T00:00:00Z"},
			code: 1, out: "",
		},
		"a file that is not a key": {
			args: []string{"--key", notAKey, "--serial", "1", "--not-before", "2027-01-01T00:00:00Z", "--not-after", "2027-03-01T00:00:00Z"},
			code: 1, out: "not.pub",
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			out := filepath.Join(t.TempDir(), "statement.json")
			h := &harness{vars: map[string]string{}, now: testNow}

			if code := h.run(append(append([]string{"statement"}, tc.args...), "--out", out)...); code != tc.code {
				t.Fatalf("exit %d, want %d\n%s", code, tc.code, h.stderr.String())
			}

			if !strings.Contains(h.stderr.String(), tc.out) {
				t.Errorf("stderr lacks %q\n%s", tc.out, h.stderr.String())
			}

			if _, err := os.Stat(out); err == nil {
				t.Error("a refused run wrote the statement")
			}
		})
	}

	h := &harness{vars: map[string]string{}, now: testNow}
	if code := h.run("statement", "--key", key, "--serial", "1", "--not-before", "2027-01-01T00:00:00Z",
		"--not-after", "2027-03-01T00:00:00Z", "--out", existing); code != 1 {
		t.Fatalf("over an existing file: exit %d\n%s", code, h.stderr.String())
	}

	if string(readFile(t, existing)) != "signed already" {
		t.Error("statement replaced a file that existed")
	}
}

func TestRevocationListsSerialsInOrder(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	out := filepath.Join(dir, "revocation.json")
	h := &harness{vars: map[string]string{}, now: testNow}

	if code := h.run("revocation", "--sequence", "3", "--signed-at", "2026-11-01T00:00:00Z", "--serials", "7, 2,5", "--out", out); code != 0 {
		t.Fatalf("exit %d\n%s", code, h.stderr.String())
	}

	r, err := sigchain.ParseRevocation(readFile(t, out))
	if err != nil {
		t.Fatal(err)
	}

	if r.Sequence != 3 || !slices.Equal(r.Serials, []uint64{2, 5, 7}) {
		t.Errorf("revocation %d lists %v", r.Sequence, r.Serials)
	}

	for name, serials := range map[string]string{"a repeat": "2,2", "a zero": "0", "a word": "two"} {
		bad := filepath.Join(dir, strings.ReplaceAll(name, " ", "-")+".json")

		if code := h.run("revocation", "--sequence", "4", "--signed-at", "2026-11-01T00:00:00Z", "--serials", serials, "--out", bad); code != 2 {
			t.Errorf("%s: exit %d, want 2\n%s", name, code, h.stderr.String())
		}

		if _, err := os.Stat(bad); err == nil {
			t.Errorf("%s: a refused run wrote the revocation", name)
		}
	}

	if code := h.run("revocation", "--sequence", "0", "--signed-at", "2026-11-01T00:00:00Z", "--out", filepath.Join(dir, "zero.json")); code != 2 {
		t.Errorf("a zero sequence: exit %d, want 2", code)
	}
}
