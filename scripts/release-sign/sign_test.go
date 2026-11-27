package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/releaseverify"
	"github.com/fivetwenty-io/ocfp-cli/sigchain"
	"golang.org/x/crypto/ssh"
)

type signPaths struct {
	sums, sig, setDir string
}

func writeSums(t *testing.T, f *fixture, version string) signPaths {
	t.Helper()

	p := signPaths{
		sums:   filepath.Join(f.dir, "dist", releaseverify.SumsFile(version)),
		setDir: filepath.Join(f.dir, "dist", "release-signing"),
	}
	p.sig = p.sums + releaseverify.SignatureSuffix

	if err := os.MkdirAll(filepath.Dir(p.sums), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(p.sums, sumsFor(version), 0o600); err != nil {
		t.Fatal(err)
	}

	return p
}

func signArgs(f *fixture, t *testing.T, p signPaths) []string {
	t.Helper()

	return []string{"sign", "--sums", p.sums, "--out", p.sig, "--set-dir", p.setDir, "--roots", f.rootsFile(t)}
}

func TestSignWritesASetThatVerifies(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	p := writeSums(t, f, "0.7.0")
	h := &harness{vars: f.environ(t), now: testNow}

	if code := h.run(signArgs(f, t, p)...); code != 0 {
		t.Fatalf("exit %d\n%s", code, h.stderr.String())
	}

	h.assertNoKey(t)

	got := readSet(t, p.sums, p.sig, p.setDir)

	v, err := releaseverify.Verify(f.trust(t), "0.7.0", got, testNow)
	if err != nil {
		t.Fatalf("the written set does not verify: %v", err)
	}

	if v.Statement.Serial != f.serial {
		t.Errorf("serial %d, want %d", v.Statement.Serial, f.serial)
	}

	if strings.Contains(h.stderr.String(), "::warning") {
		t.Errorf("a key with months left warned\n%s", h.stderr.String())
	}

	if !strings.Contains(h.stdout.String(), "serial 4") {
		t.Errorf("stdout does not name the serial\n%s", h.stdout.String())
	}
}

func TestSignHonorsTheWindowRules(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		now    time.Time
		code   int
		output string
	}{
		"21 days ahead warns":        {now: testNotAfter.Add(-20 * 24 * time.Hour), code: 0, output: "::warning title=Release signing::"},
		"just over 7 days signs":     {now: testNotAfter.Add(-7*24*time.Hour - time.Minute), code: 0, output: "::warning"},
		"within 7 days refuses":      {now: testNotAfter.Add(-7*24*time.Hour + time.Minute), code: 1, output: "signs nothing"},
		"after the end refuses":      {now: testNotAfter.Add(time.Hour), code: 1, output: "signs nothing"},
		"before the window refuses":  {now: testNotBefore.Add(-time.Hour), code: 1, output: "is not valid until"},
		"months ahead has no notice": {now: testNow, code: 0},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newFixture(t)
			p := writeSums(t, f, "0.7.0")
			h := &harness{vars: f.environ(t), now: tc.now}

			code := h.run(signArgs(f, t, p)...)
			if code != tc.code {
				t.Fatalf("exit %d, want %d\n%s", code, tc.code, h.stderr.String())
			}

			if tc.output != "" && !strings.Contains(h.stderr.String(), tc.output) {
				t.Errorf("stderr lacks %q\n%s", tc.output, h.stderr.String())
			}

			if _, err := os.Stat(p.sig); (err == nil) != (tc.code == 0) {
				t.Errorf("signature file present=%v after exit %d", err == nil, code)
			}
		})
	}
}

func TestSignRefusesBadMaterial(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		mutate func(t *testing.T, f *fixture, vars map[string]string)
		output string
	}{
		"no key": {
			mutate: func(_ *testing.T, _ *fixture, v map[string]string) { delete(v, envKey) },
			output: envKey + " is not set",
		},
		"another key": {
			mutate: func(t *testing.T, _ *fixture, v map[string]string) { v[envKey] = keyText(t, newKey(t)) },
			output: "is not the key that",
		},
		"an encrypted key": {
			mutate: func(t *testing.T, f *fixture, v map[string]string) {
				block, err := ssh.MarshalPrivateKeyWithPassphrase(f.online, "", []byte("test passphrase"))
				if err != nil {
					t.Fatal(err)
				}

				v[envKey] = string(pemEncode(block))
			},
			output: "is encrypted",
		},
		"not a key": {
			mutate: func(_ *testing.T, _ *fixture, v map[string]string) { v[envKey] = "not a key" },
			output: "is not an OpenSSH private key",
		},
		"no statement": {
			mutate: func(_ *testing.T, _ *fixture, v map[string]string) { delete(v, envStatement) },
			output: envStatement + " is not set",
		},
		"no statement signature": {
			mutate: func(_ *testing.T, _ *fixture, v map[string]string) { delete(v, envStatementSig) },
			output: envStatementSig + " is not set",
		},
		"no revocation": {
			mutate: func(_ *testing.T, _ *fixture, v map[string]string) { delete(v, envRevocation) },
			output: envRevocation + " is not set",
		},
		"no revocation signature": {
			mutate: func(_ *testing.T, _ *fixture, v map[string]string) { delete(v, envRevocationSig) },
			output: envRevocationSig + " is not set",
		},
		"a statement that is not base64": {
			mutate: func(_ *testing.T, _ *fixture, v map[string]string) { v[envStatement] = "{not base64}" },
			output: "is not base64",
		},
		"a statement signed by another root": {
			mutate: func(t *testing.T, f *fixture, v map[string]string) {
				other := *f
				other.root = newKey(t)
				_, sig := other.statement(t)
				v[envStatementSig] = b64(sig)
			},
			output: sigchain.CodeSignatureInvalid,
		},
		"a revoked key": {
			mutate: func(t *testing.T, f *fixture, v map[string]string) {
				other := *f
				other.revSeq, other.revoked = 2, []uint64{f.serial}
				rev, sig := other.revocation(t)
				v[envRevocation], v[envRevocationSig] = b64(rev), b64(sig)
			},
			output: sigchain.CodeSigningKeyRevoked,
		},
		"a worker manifest statement": {
			mutate: func(t *testing.T, f *fixture, v map[string]string) {
				st := sigchain.Statement{
					Domain: sigchain.WorkerManifest.StatementDomain, Key: sigchain.KeyLine(pubOf(t, f.online)),
					Serial: f.serial, NotBefore: f.from, NotAfter: f.to,
				}

				b, err := st.Canonical()
				if err != nil {
					t.Fatal(err)
				}

				v[envStatement] = b64(b)
				v[envStatementSig] = b64(signed(t, f.root, sigchain.WorkerManifest.StatementDomain, b))
			},
			output: "domain",
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newFixture(t)
			p := writeSums(t, f, "0.7.0")
			vars := f.environ(t)
			tc.mutate(t, f, vars)

			h := &harness{vars: vars, now: testNow}
			if code := h.run(signArgs(f, t, p)...); code != 1 {
				t.Fatalf("exit %d, want 1\n%s", code, h.stderr.String())
			}

			if !strings.Contains(h.stderr.String(), tc.output) {
				t.Errorf("stderr lacks %q\n%s", tc.output, h.stderr.String())
			}

			h.assertNoKey(t)

			if _, err := os.Stat(p.sig); err == nil {
				t.Error("a refused run wrote the signature")
			}
		})
	}
}

func TestSignRefusesWithNoRootBuiltIn(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	p := writeSums(t, f, "0.7.0")
	empty := filepath.Join(f.dir, "none.pub")

	if err := os.WriteFile(empty, []byte("# no root yet\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	h := &harness{vars: f.environ(t), now: testNow}
	if code := h.run("sign", "--sums", p.sums, "--out", p.sig, "--set-dir", p.setDir, "--roots", empty); code != 1 {
		t.Fatalf("exit %d, want 1\n%s", code, h.stderr.String())
	}

	if !strings.Contains(h.stderr.String(), releaseverify.CodeRootMissing) {
		t.Errorf("stderr lacks %s\n%s", releaseverify.CodeRootMissing, h.stderr.String())
	}
}

func TestSignRefusesARevocationOlderThanTheTrustedOne(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	m, err := loadMaterial(func(k string) string { return f.environ(t)[k] }, testNow)
	if err != nil {
		t.Fatal(err)
	}

	newer := *f
	newer.revSeq = 5
	rev, sig := newer.revocation(t)

	trust := f.trust(t)
	trust.Revocations = []sigchain.Signed{{Bytes: rev, Signature: sig}}

	_, err = signFiles(m, trust, "0.7.0", sumsFor("0.7.0"), testNow)
	if !errors.Is(err, errRefused) || !strings.Contains(err.Error(), "older than revocation 5") {
		t.Fatalf("signFiles: %v", err)
	}
}

func TestSignRefusesABadSumsFile(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	h := &harness{vars: f.environ(t), now: testNow}

	p := writeSums(t, f, "0.7.0")
	renamed := filepath.Join(f.dir, "dist", "checksums.txt")

	if err := os.Rename(p.sums, renamed); err != nil {
		t.Fatal(err)
	}

	if code := h.run("sign", "--sums", renamed, "--out", p.sig, "--set-dir", p.setDir, "--roots", f.rootsFile(t)); code != 1 ||
		!strings.Contains(h.stderr.String(), "is not named") {
		t.Errorf("a misnamed sums file: exit %d\n%s", code, h.stderr.String())
	}

	other := writeSums(t, f, "0.8.0")
	if err := os.WriteFile(other.sums, sumsFor("0.7.0"), 0o600); err != nil {
		t.Fatal(err)
	}

	if code := h.run(signArgs(f, t, other)...); code != 1 || !strings.Contains(h.stderr.String(), releaseverify.CodeAssetMissing) {
		t.Errorf("sums of another version: exit %d\n%s", code, h.stderr.String())
	}
}

func TestCheckProvesTheMaterial(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	h := &harness{vars: f.environ(t), now: testNow}

	if code := h.run("check", "--roots", f.rootsFile(t)); code != 0 {
		t.Fatalf("exit %d\n%s", code, h.stderr.String())
	}

	other := newFixture(t)
	if code := h.run("check", "--roots", other.rootsFile(t)); code != 1 || !strings.Contains(h.stderr.String(), sigchain.CodeSignatureInvalid) {
		t.Fatalf("another root: exit %d\n%s", code, h.stderr.String())
	}

	h.assertNoKey(t)
}

func TestUsageErrorsExitTwo(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	h := &harness{vars: f.environ(t), now: testNow}

	for _, args := range [][]string{
		{},
		{"publish"},
		{"sign"},
		{"sign", "--sums", "x"},
		{"check", "extra"},
		{"check", "--nope"},
		{"verify"},
		{"resign", "--supported-from", "0.7.0"},
	} {
		if code := h.run(args...); code != 2 {
			t.Errorf("%v: exit %d, want 2\n%s", args, code, h.stderr.String())
		}
	}
}
