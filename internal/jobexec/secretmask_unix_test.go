//go:build unix

package jobexec

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// checkOutput is genesis's output for a secrets check that fails in each of
// the ways that quote a value, wrapped as genesis wraps it. Every planted
// value holds "planted", and none is a real secret.
var checkOutput = []string{
	"  - validating environment secrets...",
	"  - [1/5] secret/x/app:password Random string - 16 characters ... invalid!",
	"          [x] Only uses characters 'a-z' (found invalid characters in 'planted-one",
	"planted-two",
	"",
	"planted-three')",
	"          [v] Formatted as bcrypt in ':password-bcrypt'",
	"",
	"  - [2/5] secret/x/app:wrapped Random string - 16 characters ... \x1b[31minvalid!\x1b[0m",
	"          [x] Only uses characters 'a-zA-Z0-9' (\x1b[31mfound invalid\x1b[0m",
	"          \x1b[31mcharacters in\x1b[0m 'planted four')",
	"",
	"  - [3/5] secret/x/app:id UUID - random:system RNG ... invalid!",
	"          [x] invalid UUID: expecting",
	"          xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxx, got planted-uuid",
	"",
	"  - [4/5] secret/x/app:named UUID - sha1 ... invalid!",
	"          [x] Correct for given name and",
	"          namespace: expected planted-expected, got planted-got",
	"",
	"  - [5/5] secret/x/ca X509 certificate ... failed!",
	`          expecting a hash, got a string "planted-pem`,
	"-----BEGIN RSA PRIVATE KEY-----",
	"plantedkeybytes",
	"-----END RSA PRIVATE KEY-----",
	"",
	"  - failed in 2 seconds [0 validated/0 skipped/5 errors]",
	"an ordinary line after the check",
}

// checkKept are parts of checkOutput that the job still has to show.
var checkKept = []string{
	"validating environment secrets",
	"secret/x/app:password", "secret/x/app:wrapped", "secret/x/app:id", "secret/x/app:named", "secret/x/ca",
	"found invalid characters in [withheld]",
	"namespace: expected [withheld]",
	"invalid UUID: expecting [withheld]",
	"got a [withheld]",
	"0 validated/0 skipped/5 errors",
	"an ordinary line after the check",
}

// wantMasked fails t when got holds a planted value or lacks what stays.
func wantMasked(t *testing.T, got string, kept ...string) {
	t.Helper()

	for _, v := range []string{"planted", "PRIVATE KEY"} {
		if strings.Contains(got, v) {
			t.Errorf("the output holds %q:\n%s", v, got)
		}
	}

	for _, k := range kept {
		if !strings.Contains(got, k) {
			t.Errorf("the output lacks %q:\n%s", k, got)
		}
	}
}

func TestGenesisStreamWithholdsSecretCheckValues(t *testing.T) {
	t.Parallel()

	all := strings.Join(checkOutput, "\n") + "\n"

	for name, size := range map[string]int{"one write": len(all), "a byte at a time": 1, "small writes": 7} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			j, buf := newTestJob(t)
			o := &genesisOutput{j: j, step: verbGenesisDeploy}
			s := o.stream("stderr")

			for rest := all; rest != ""; {
				n := min(size, len(rest))
				_, err := s.Write([]byte(rest[:n]))
				must(t, err)

				rest = rest[n:]
			}

			o.flush()
			must(t, o.failed())

			wantMasked(t, strings.Join(outputOf(t, buf), "\n"), checkKept...)
		})
	}
}

// The part of a line past the bound is dropped unread, and a marker in it
// still withholds the lines that the value runs on to.
func TestGenesisStreamWithholdsAfterAMarkerInACutLine(t *testing.T) {
	t.Parallel()

	for _, before := range []int{maxGenesisLine - 10, maxGenesisLine + 10} {
		j, buf := newTestJob(t)
		o := &genesisOutput{j: j, step: verbGenesisDeploy}
		s := o.stream("stderr")

		_, err := s.Write([]byte(strings.Repeat("a ", before/2) + "(found invalid characters in 'planted"))
		must(t, err)
		_, err = s.Write([]byte("\nplanted-more')\n  - [2/2] secret/x:next Random ... valid.\n"))
		must(t, err)
		o.flush()
		must(t, o.failed())

		wantMasked(t, strings.Join(outputOf(t, buf), "\n"), "secret/x:next")
	}
}

// A FATAL line reaches the job's error message and result.
func TestFatalLinesWithholdSecretCheckValues(t *testing.T) {
	t.Parallel()

	f := &fatalLines{}

	for _, chunk := range []string{
		"[FATAL] bad secret: found invalid charac", "ters in 'planted-a'\n",
		"  (found invalid\n", "[FATAL] unrelated failure\n",
		strings.Repeat("x ", maxFatalBytes*3) + "expecting a hash, got a string \"planted-b\n",
		"[not yet] planted-c\n",
		"  - failed in 1s [0 validated/1 errors]\n",
		"[FATAL] last failure",
	} {
		_, err := f.Write([]byte(chunk))
		must(t, err)
	}

	wantMasked(t, f.String(), "found invalid characters in [withheld]", "unrelated failure", "last failure")
}

func TestWithholdingLogWithholdsSecretCheckValues(t *testing.T) {
	t.Parallel()

	j, buf := newTestJob(t)
	l := &withholdingLog{j: j, note: stratosWithheld("secret/y/ocf/cf/stratos/db/stratos")}

	_, err := l.stream("stderr").Write([]byte(strings.Join(checkOutput, "\n") + "\n"))
	must(t, err)
	must(t, l.close())

	wantMasked(t, strings.Join(mgmtRecordsOf(t, buf).logs, "\n"), checkKept...)
}

// A relaying run keeps FATAL and ERROR blocks, and names the halt.
func TestRelayWithholdsSecretCheckValues(t *testing.T) {
	t.Parallel()

	w := &withheld{relay: true}

	_, err := w.Write([]byte("[FATAL] Preflight checks failed\n" +
		"   found invalid characters in 'planted words'\n" +
		"   planted more words\n" +
		"[ERROR] invalid UUID: expecting a uuid, got planted words\n"))
	must(t, err)

	got := relayedErrors(w)

	wantMasked(t, strings.Join(got.lines, "\n")+"\n"+got.halt, "Preflight checks failed", "found invalid characters in [withheld]")
}

// genesis info's filter keeps plain prose, so it is masked too.
func TestGenesisInfoWithholdsSecretCheckValues(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	bin := filepath.Join(dir, "genesis")
	//nolint:gosec // a fake genesis in the test's own directory
	must(t, os.WriteFile(bin, []byte("#!/bin/sh\necho 'found invalid characters in planted plain words'\necho 'planted value runs on here'\n"), 0o700))

	j, buf := newTestJob(t)

	code, err := runGenesis(context.Background(), j, bin, genesisTarget{name: "x", dir: dir})
	must(t, err)

	if code != 0 {
		t.Fatalf("code %d", code)
	}

	wantMasked(t, strings.Join(outputOf(t, buf), "\n"), "found invalid characters in [withheld]")
}

// The testdata files are what genesis itself prints for failed checks, at
// two widths, so the markers and the ends of messages are its own.
func TestSecretMaskReadsGenesisOwnOutput(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"testdata/genesis-secret-check-80.txt", "testdata/genesis-secret-check-40.txt"} {
		data, err := os.ReadFile(name) //nolint:gosec // a fixture
		must(t, err)

		j, buf := newTestJob(t)
		o := &genesisOutput{j: j, step: verbGenesisDeploy}
		_, err = o.stream("stderr").Write(data)
		must(t, err)
		o.flush()
		must(t, o.failed())

		out := strings.Join(outputOf(t, buf), "\n")
		wantMasked(t, infoEscape.ReplaceAllString(out, ""),
			"item1", "item2", "item3", "item4", "validated/", "an ordinary line after the check")

		if got := strings.Count(out, infoWithheld); got != 4 {
			t.Errorf("%s: %d values withheld, want 4:\n%s", name, got, out)
		}
	}
}
