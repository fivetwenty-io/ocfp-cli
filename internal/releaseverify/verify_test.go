package releaseverify

import (
	"strings"
	"testing"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/sigchain"
)

func TestVerifyAcceptsAWholeSet(t *testing.T) {
	t.Parallel()

	c := newChain(t)
	sums := sumsFor(testVersion)

	v, err := Verify(c.trust(t), testVersion, c.files(t, sums), testNow)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}

	if v.Version != testVersion {
		t.Errorf("version %q, want %q", v.Version, testVersion)
	}

	if v.Statement.Serial != c.serial {
		t.Errorf("serial %d, want %d", v.Statement.Serial, c.serial)
	}

	if !v.HasRevocation || v.Revocation.Sequence != 1 {
		t.Errorf("revocation not reported: %+v", v.Revocation)
	}

	got := v.LinuxTarballDigests()
	for _, arch := range []string{"amd64", "arm64"} {
		want := digestOf("contents of " + LinuxTarball(testVersion, arch))
		if got[arch] != want {
			t.Errorf("%s digest %q, want %q", arch, got[arch], want)
		}
	}

	d, err := v.Digest("ocfp_0.7.0_windows_amd64.zip")
	if err != nil || d != digestOf("contents of ocfp_0.7.0_windows_amd64.zip") {
		t.Errorf("Digest of the zip: %q, %v", d, err)
	}

	if _, err := v.Digest("ocfp_0.7.0_linux_riscv64.tar.gz"); sigchain.CodeOf(err) != CodeAssetMissing {
		t.Errorf("an unlisted asset gave %v, want %s", err, CodeAssetMissing)
	}
}

func TestVerifyRefusesEachBrokenLink(t *testing.T) {
	t.Parallel()

	c := newChain(t)
	sums := sumsFor(testVersion)

	cases := map[string]struct {
		mutate func(*Files)
		trust  func() sigchain.Trust
		now    time.Time
		code   string
	}{
		"the sums changed after signing": {
			mutate: func(f *Files) { f.Sums = append([]byte{}, sumsFor("0.7.1")...) },
			code:   sigchain.CodeSignatureInvalid,
		},
		"the statement signed by another root": {
			mutate: func(f *Files) {
				other := newChain(t)
				other.online = c.online
				f.Statement, f.StatementSig = other.statement(t, sigchain.CLIRelease)
			},
			code: sigchain.CodeSignatureInvalid,
		},
		"a worker manifest key": {
			mutate: func(f *Files) { f.Statement, f.StatementSig = c.statement(t, sigchain.WorkerManifest) },
			code:   sigchain.CodeSignatureInvalid,
		},
		"the sums signed under the worker namespace": {
			mutate: func(f *Files) { f.SumsSig = sign(t, c.online, sigchain.WorkerManifest.PayloadNamespace, sums) },
			code:   sigchain.CodeSignatureInvalid,
		},
		"a revoked key": {
			mutate: func(f *Files) { f.Revocation, f.RevocationSig = c.revocation(t, 2, c.serial) },
			code:   sigchain.CodeSigningKeyRevoked,
		},
		"a lapsed signature": {
			now:  testNotAfter.Add(48 * time.Hour),
			code: sigchain.CodeSignatureExpired,
		},
		"no root built in": {
			trust: func() sigchain.Trust { return sigchain.Trust{} },
			code:  CodeRootMissing,
		},
		"a version that is not a release": {
			mutate: func(f *Files) {},
			code:   CodeVersionInvalid,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := c.files(t, sums)
			if tc.mutate != nil {
				tc.mutate(&f)
			}

			trust := c.trust(t)
			if tc.trust != nil {
				trust = tc.trust()
			}

			now := testNow
			if !tc.now.IsZero() {
				now = tc.now
			}

			version := testVersion
			if tc.code == CodeVersionInvalid {
				version = "0.7.0; rm -rf /"
			}

			_, err := Verify(trust, version, f, now)
			if got := sigchain.CodeOf(err); got != tc.code {
				t.Fatalf("code %q (%v), want %q", got, err, tc.code)
			}
		})
	}
}

func TestVerifyHonorsANewerRevocationItAlreadyTrusts(t *testing.T) {
	t.Parallel()

	c := newChain(t)
	f := c.files(t, sumsFor(testVersion))

	trust := c.trust(t)
	rev, revSig := c.revocation(t, 5, c.serial)
	trust.Revocations = []sigchain.Signed{{Bytes: rev, Signature: revSig}}

	_, err := Verify(trust, testVersion, f, testNow)
	if sigchain.CodeOf(err) != sigchain.CodeSigningKeyRevoked {
		t.Fatalf("an older revocation in the set hid the newer trusted one: %v", err)
	}
}

func TestVerifyRefusesAnIncompleteSet(t *testing.T) {
	t.Parallel()

	c := newChain(t)

	for name, drop := range map[string]func(*Files){
		"sums":           func(f *Files) { f.Sums = nil },
		"sums signature": func(f *Files) { f.SumsSig = nil },
		"statement":      func(f *Files) { f.Statement = nil },
		"statement sig":  func(f *Files) { f.StatementSig = nil },
		"revocation":     func(f *Files) { f.Revocation = nil },
		"revocation sig": func(f *Files) { f.RevocationSig = nil },
	} {
		f := c.files(t, sumsFor(testVersion))
		drop(&f)

		_, err := Verify(c.trust(t), testVersion, f, testNow)
		if sigchain.CodeOf(err) != CodeSetIncomplete {
			t.Errorf("without the %s: %v, want %s", name, err, CodeSetIncomplete)
		}
	}
}

func TestVerifyBindsTheSumsToTheVersion(t *testing.T) {
	t.Parallel()

	c := newChain(t)

	// A validly signed SHA256SUMS of another release, served as this
	// version's, names no tarball of this version.
	_, err := Verify(c.trust(t), "0.8.0", c.files(t, sumsFor(testVersion)), testNow)
	if sigchain.CodeOf(err) != CodeAssetMissing {
		t.Fatalf("replayed sums: %v, want %s", err, CodeAssetMissing)
	}
}

func TestVerifyRefusesMalformedSums(t *testing.T) {
	t.Parallel()

	good := digestOf("x")
	name := LinuxTarball(testVersion, "amd64")

	cases := map[string]string{
		"one space":         good + " " + name + "\n",
		"binary marker":     good + " *" + name + "\n",
		"short digest":      good[:63] + "  " + name + "\n",
		"upper-case digest": strings.ToUpper(good) + "  " + name + "\n",
		"a path":            good + "  dir/" + name + "\n",
		"a parent path":     good + "  ../" + name + "\n",
		"a blank line":      good + "  " + name + "\n\n",
		"carriage return":   good + "  " + name + "\r\n",
		"name repeated":     good + "  " + name + "\n" + good + "  " + name + "\n",
		"trailing space":    good + "  " + name + " \n",
		"empty name":        good + "  \n",
	}

	c := newChain(t)

	for label, sums := range cases {
		_, err := Verify(c.trust(t), testVersion, c.files(t, []byte(sums)), testNow)
		if sigchain.CodeOf(err) != CodeSumsInvalid {
			t.Errorf("%s: %v, want %s", label, err, CodeSumsInvalid)
		}
	}
}

func TestVerifyAcceptsSumsWithoutAFinalNewline(t *testing.T) {
	t.Parallel()

	c := newChain(t)
	sums := strings.TrimSuffix(string(sumsFor(testVersion)), "\n")

	if _, err := Verify(c.trust(t), testVersion, c.files(t, []byte(sums)), testNow); err != nil {
		t.Fatalf("Verify: %v", err)
	}
}

func TestVerifyRefusesSumsOverTheBound(t *testing.T) {
	t.Parallel()

	c := newChain(t)
	sums := append(sumsFor(testVersion), make([]byte, MaxSums)...)

	_, err := Verify(c.trust(t), testVersion, c.files(t, sums), testNow)
	if sigchain.CodeOf(err) != CodeSumsInvalid {
		t.Fatalf("oversized sums: %v, want %s", err, CodeSumsInvalid)
	}
}

func TestLinuxTarballDigestsOmitsAMissingArch(t *testing.T) {
	t.Parallel()

	c := newChain(t)
	name := LinuxTarball(testVersion, "amd64")
	sums := []byte(digestOf("a") + "  " + name + "\n")

	v, err := Verify(c.trust(t), testVersion, c.files(t, sums), testNow)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}

	got := v.LinuxTarballDigests()
	if len(got) != 1 || got["amd64"] != digestOf("a") {
		t.Fatalf("digests %v, want amd64 alone", got)
	}
}

func TestValidVersion(t *testing.T) {
	t.Parallel()

	for v, want := range map[string]bool{
		"0.7.0":                          true,
		"1.12.3":                         true,
		"0.7.0-rc1":                      true,
		"0.7.0-rc.1":                     true,
		"v0.7.0":                         false,
		"":                               false,
		"0.7":                            false,
		"0.7.0-":                         false,
		"0.7.0 ":                         false,
		"0.7.0'":                         false,
		"0.7.0/../x":                     false,
		strings.Repeat("1", 70) + ".0.0": false,
	} {
		if got := ValidVersion(v); got != want {
			t.Errorf("ValidVersion(%q) = %v, want %v", v, got, want)
		}
	}
}
