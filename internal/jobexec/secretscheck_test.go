//go:build unix

package jobexec

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/progress"
)

// Values that a check may quote, none of which a job may ever hold.
const (
	plantedPassword = "planted-password-one"
	plantedSecond   = "planted-second-line"
	plantedUUID     = "planted-uuid-0b6c1f3e"
	plantedKey      = "-----BEGIN RSA PRIVATE KEY-----"
	plantedName     = "planted-subject-name"
	plantedPrompt   = "planted-prompt-text"
)

// planted are the values together.
var planted = []string{plantedPassword, plantedSecond, plantedUUID, plantedKey, plantedName, plantedPrompt, "planted"}

// secretsOutput is what genesis prints for a check of items, each a header
// line and the check lines under it, with the counts that end it.
func secretsOutput(total int, counts string, items ...string) string {
	return "[lab-a/cf] validating environment secrets...\n" +
		"  - loading secrets from source...\x1b[1;32mdone\x1b[0m - 1.2s\n" +
		"  - validating " + strconv.Itoa(total) + " secrets under path '\x1b[36m/secret/lab/a/cf/\x1b[0m':\n" +
		strings.Join(items, "") +
		"    \x1b[31mfailed\x1b[0m in 2s [" + counts + "]\n"
}

// mixedCheck is a check with a good secret, a certificate with every kind
// of problem that has a reason, one that expires soon, a missing secret,
// one that lacks a key, and values quoted over several lines.
func mixedCheck() string {
	return secretsOutput(7, "1 validated/0 skipped/5 errors/1 warnings",
		"    [1/7] \x1b[36madmin\x1b[0m:\x1b[36mpassword\x1b[0m \x1b[3mRandom - 16 bytes\x1b[0m ... \x1b[32mvalid.\x1b[0m\n\n",
		"    [2/7] certs/server X.509 certificate - signed by 'certs/ca' ... invalid!\n"+
			"          [✔ ] Not a CA Certificate\n"+
			"          [✘ ] Signed by certs/ca (specified CA not found - found signed by CN '"+plantedName+"')\n"+
			"          [✘ ] Valid: expired 12 days ago (Dec 12 00:00:00 2026 GMT)\n"+
			"          [✘ ] Modulus Agreement\n"+
			"          [! ] Subject Name 'a.example' (found '"+plantedName+"')\n"+
			"          [! ] Subject Alt Names (missing: a; extra: "+plantedName+")\n"+
			"          [! ] Default key usage (missing: server_auth)\n\n",
		"    [3/7] certs/soon X.509 certificate - signed by 'certs/ca' ... warning!\n"+
			"          [✔ ] Modulus Agreement\n"+
			"          [! ] Valid: expires in 9 days (Jan  2 00:00:00 2027 GMT)\n\n",
		"    [4/7] db:password db_password Random - 32 bytes, fixed ... invalid!\n"+
			"          [✘ ] Only uses characters 'a-z' (found invalid characters in\n"+
			"          '"+plantedPassword+"\n"+plantedSecond+"\n"+plantedKey+"')\n\n",
		"    [5/7] api:id UUID - random:system RNG based (v4) ... invalid!\n"+
			"          [✘ ] invalid UUID: expecting xxxxxxxx, got "+plantedUUID+"\n\n",
		"    [6/7] smtp:password User-provided - "+plantedPrompt+"\n more "+plantedPrompt+" ... missing!\n",
		"    [7/7] keys/host SSH public/private keypair - 2048 bits ... missing!\n"+
			"          [✘ ] missing key ':fingerprint'\n\n",
	)
}

// secretsCheckRun runs the check of lab-a against a genesis that writes
// output to its standard error and exits with code. It returns the job's
// exit code and records.
func secretsCheckRun(t *testing.T, output string, code int) (int, []string) {
	t.Helper()

	f := genesisRunWith(t, verbSecretsCheck, secretsCheckArgs(), "lab-a", map[string][]string{"cf": {"lab-a"}})

	dir := t.TempDir()
	bin := filepath.Join(dir, "genesis")
	must(t, os.WriteFile(filepath.Join(dir, "output"), []byte(output), 0o600))
	must(t, os.WriteFile(bin, []byte("#!/bin/sh\n"+
		"printf '%s\\n' \"$@\" > \"$GENESIS_FAKE_OUT/args\"\n"+
		"env > \"$GENESIS_FAKE_OUT/env\"\n"+
		"echo "+plantedPassword+"\n"+
		"cat '"+filepath.Join(dir, "output")+"' >&2\n"+
		"exit "+strconv.Itoa(code)+"\n"), 0o700)) //nolint:gosec // the fake must be executable

	f.r.lookPath = func(string) (string, error) { return bin, nil }

	j, buf := newTestJob(t)

	got, err := secretsCheck{genesis: f.r}.run(t.Context(), j)
	must(t, err)

	if args := f.recorded(t, "args"); !slices.Equal(args, []string{"lab-a", "secrets-check"}) {
		t.Errorf("genesis was given %q", args)
	}

	env := f.recorded(t, "env")
	for _, want := range []string{"GENESIS_ACTIVE_LOG_0=" + os.DevNull, "GENESIS_OUTPUT_COLUMNS=" + strconv.Itoa(relayColumns)} {
		if !slices.Contains(env, want) {
			t.Errorf("genesis ran without %s", want)
		}
	}

	for _, v := range planted {
		if strings.Contains(buf.String(), v) {
			t.Errorf("the job's records hold %q", v)
		}
	}

	return got, checkRecords(t, buf)
}

// checkRecords returns the job's records, each with the whole of its text.
func checkRecords(t *testing.T, buf *bytes.Buffer) []string {
	t.Helper()

	var out []string

	for _, r := range records(t, append(headerLine(t), buf.Bytes()...))[1:] {
		if r.Kind == progress.KindLog {
			l := bodyOf[progress.LogBody](t, r)
			out = append(out, l.Stream+": "+l.Line)

			continue
		}

		e := bodyOf[progress.Event](t, r)
		out = append(out, strings.Join([]string{string(e.Kind), e.Step, e.Outcome, e.Message}, " "))
	}

	return out
}

func TestSecretsCheckListsEachProblemAndNoValue(t *testing.T) {
	t.Parallel()

	code, got := secretsCheckRun(t, mixedCheck(), 1)
	if code != 1 {
		t.Errorf("the check exited %d, want 1", code)
	}

	want := []string{
		"certs/server (certificate) is invalid: its signing CA is missing, it expired 12 days ago, its key does not match it, its subject name differs, its alternative names differ, its key usage differs",
		"db:password (random value) is invalid: its value is not of the form the kit asks for",
		"api:id (UUID) is invalid: its value is not of the form the kit asks for",
		"smtp:password (user-provided value) is missing",
		"keys/host (SSH key) is missing: it lacks the key fingerprint",
		"certs/soon (certificate) has a warning: it expires in 9 days",
	}

	if lines := streamLines(got, "stdout"); !slices.Equal(lines, want) {
		t.Errorf("the job lists\n%s\nwant\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}
}

// TestSecretsCheckReadsGenesissOwnOutput reads a check that Genesis's own
// code printed, color codes and all.
func TestSecretsCheckReadsGenesissOwnOutput(t *testing.T) {
	t.Parallel()

	output, err := os.ReadFile("testdata/genesis-secrets-check.txt")
	must(t, err)

	code, got := secretsCheckRun(t, string(output), 1)
	if code != 1 {
		t.Errorf("the check exited %d, want 1", code)
	}

	want := []string{
		"certs/server (certificate) is invalid: it expired 3 days ago, its subject name differs",
		"keys/host (SSH key) is missing: it lacks the key fingerprint",
		"db:password (random value) has a warning: its value is not of the form the kit asks for",
	}

	if lines := streamLines(got, "stdout"); !slices.Equal(lines, want) {
		t.Errorf("the job lists\n%s\nwant\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}
}

// TestSecretsCheckRecordsOutsideTheLogHoldOnlyCounts checks what a viewer of
// the job list can read: everything but the log's lines.
func TestSecretsCheckRecordsOutsideTheLogHoldOnlyCounts(t *testing.T) {
	t.Parallel()

	_, got := secretsCheckRun(t, mixedCheck(), 1)

	last := got[len(got)-1]
	if !strings.Contains(last, codeSecretsProblems+": 3 invalid, 2 missing, 1 with a warning, and 1 valid") {
		t.Errorf("the last record is %q, want the counts", last)
	}

	for _, l := range got {
		if strings.HasPrefix(l, "stdout: ") {
			continue
		}

		for _, name := range []string{"certs", "db:", "smtp", "keys/host", "fingerprint"} {
			if strings.Contains(l, name) {
				t.Errorf("the record %q names a secret", l)
			}
		}
	}
}

func TestSecretsCheckSucceedsOnGoodSecretsAndWarnings(t *testing.T) {
	t.Parallel()

	good := "    [1/2] a:b Random - 16 bytes ... valid.\n\n"

	for name, c := range map[string]struct {
		output string
		want   string
		lines  int // besides the summary
	}{
		"all valid": {
			secretsOutput(2, "2 validated/0 skipped/0 errors", good, "    [2/2] c RSA public/private keypair - 2048 bits ... valid.\n\n"),
			"All 2 secrets are valid.", 0,
		},
		"a warning": {
			secretsOutput(2, "1 validated/0 skipped/0 errors/1 warnings", good, "    [2/2] c X.509 certificate - CA, self-signed ... warning!\n          [! ] Valid: expires in 30 days (x)\n\n"),
			"0 invalid, 0 missing, 1 with a warning, and 1 valid", 1,
		},
		"none defined": {"[lab-a/cf] doesn't have any secrets to be validated.\n", "The kit defines no secrets for this deployment.", 0},
	} {
		code, got := secretsCheckRun(t, c.output, 0)
		if code != 0 || !strings.Contains(got[len(got)-1], c.want) {
			t.Errorf("%s: exited %d with %q, want 0 and %q", name, code, got[len(got)-1], c.want)
		}

		if lines := streamLines(got, "stdout"); len(lines) != c.lines+1 {
			t.Errorf("%s: the job lists %q, want %d lines", name, lines, c.lines+1)
		}
	}
}

// TestSecretsCheckRefusesOutputItCannotTrust checks that a value that
// imitates genesis's own lines, or output that was cut, ends in a refusal
// that lists nothing.
func TestSecretsCheckRefusesOutputItCannotTrust(t *testing.T) {
	t.Parallel()

	first := "    [1/2] a:b Random - 16 bytes ... invalid!\n          [✘ ] found invalid characters in 'x\n"
	second := "    [2/2] c:d Random - 16 bytes ... valid.\n\n"
	forged := "    [2/2] planted/path:key Random - 16 bytes ... missing!\n"
	counts := "1 validated/0 skipped/1 errors"

	for name, output := range map[string]string{
		"a forged item":             secretsOutput(2, counts, first, forged, second),
		"a forged item and end":     secretsOutput(2, counts, first, forged, "    failed in 1s [0 validated/0 skipped/2 errors]\n", second),
		"a forged start":            secretsOutput(2, counts, first, "  - validating 1 secrets under path 'x':\n", second),
		"a missing item":            secretsOutput(2, counts, first),
		"a number passed over":      secretsOutput(3, counts, "    [1/3] a:b Random - 16 bytes ... invalid!\n", "    [3/3] c:d Random - 16 bytes ... valid.\n"),
		"a wrong count":             secretsOutput(2, "2 validated/0 skipped/0 errors", first, second),
		"a skipped secret":          secretsOutput(2, "1 validated/1 skipped/1 errors", first, second),
		"an item with no result":    secretsOutput(2, counts, first, "    [2/2] c:d Random - 16 bytes ... \n"),
		"no end":                    strings.TrimSuffix(secretsOutput(2, counts, first, second), "    \x1b[31mfailed\x1b[0m in 2s ["+counts+"]\n"),
		"more than the check reads": strings.Repeat("x", secretsCheckMax) + "\n" + secretsOutput(2, counts, first, second),
	} {
		code, got := secretsCheckRun(t, output, 1)
		if code != 1 || !strings.Contains(got[len(got)-1], codeSecretsUnreadable) {
			t.Errorf("%s: exited %d with %q, want a refusal", name, code, got[len(got)-1])
		}

		if lines := streamLines(got, "stdout"); len(lines) != 0 {
			t.Errorf("%s: the job lists %q", name, lines)
		}
	}
}

func TestSecretsCheckRefusesAnExitThatDisagrees(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		output string
		code   int
	}{
		{mixedCheck(), 0},
		{secretsOutput(1, "1 validated/0 skipped/0 errors", "    [1/1] a:b Random - 16 bytes ... valid.\n"), 1},
	} {
		code, got := secretsCheckRun(t, c.output, c.code)
		if code != 1 || !strings.Contains(got[len(got)-1], codeSecretsUnreadable) {
			t.Errorf("genesis exited %d: the job exited %d with %q, want a refusal", c.code, code, got[len(got)-1])
		}
	}
}

func TestSecretsCheckSaysWhenGenesisNeverChecked(t *testing.T) {
	t.Parallel()

	code, got := secretsCheckRun(t, "[FATAL] cannot reach the vault with "+plantedPassword+"\n", 2)
	if code != 1 || !strings.Contains(got[len(got)-1], codeSecretsNotChecked+": genesis exited 2 before it checked a secret") {
		t.Errorf("exited %d with %q, want a refusal", code, got[len(got)-1])
	}
}

func TestSecretsCheckLeavesOutANameItCannotVouchFor(t *testing.T) {
	t.Parallel()

	_, got := secretsCheckRun(t, secretsOutput(1, "0 validated/0 skipped/1 errors", "    [1/1] ../"+plantedKey+" Bad request - "+plantedName+" ... invalid!\n"), 1)

	want := []string{"a secret whose name is left out (secret) is invalid: its value is not of the form the kit asks for"}
	if lines := streamLines(got, "stdout"); !slices.Equal(lines, want) {
		t.Errorf("the job lists %q, want %q", lines, want)
	}
}

func TestSecretsCheckBoundsItsList(t *testing.T) {
	t.Parallel()

	const total = secretsListMax + 3

	items := make([]string, total)
	for i := range items {
		items[i] = "    [" + strconv.Itoa(i+1) + "/" + strconv.Itoa(total) + "] a" + strconv.Itoa(i) + ":b Random - 16 bytes ... missing!\n"
	}

	_, got := secretsCheckRun(t, secretsOutput(total, "0 validated/0 skipped/"+strconv.Itoa(total)+" errors", items...), 1)

	lines := streamLines(got, "stdout")
	if len(lines) != secretsListMax+1 || lines[secretsListMax] != "and 3 more, which this list leaves out" {
		t.Errorf("the job lists %d lines, the last %q", len(lines), lines[len(lines)-1])
	}
}

func TestSecretsCheckStopsOnACancel(t *testing.T) {
	t.Parallel()

	f := genesisRunWith(t, verbSecretsCheck, secretsCheckArgs(), "slow", map[string][]string{"cf": {"slow"}})
	j, buf := newTestJob(t)

	go func() {
		f.waitFor(t, "started")
		j.cancel()
	}()

	_, err := secretsCheck{genesis: f.r}.run(t.Context(), j)
	if !errors.Is(err, ErrCanceled) {
		t.Fatalf("run = %v, want a cancel", err)
	}

	if strings.Contains(buf.String(), "BOSH task") {
		t.Error("the cancel of a check warns of a BOSH task, and a check starts none")
	}

	if !strings.Contains(buf.String(), "the cancel interrupted genesis, which had changed nothing") {
		t.Error("the cancel of a check does not say that nothing changed")
	}
}

func TestSecretsCheckRunsInTheDeploymentsOwnRepository(t *testing.T) {
	t.Setenv(envBloc, "lab")

	repos := map[string][]string{"bosh": {"lab-mgmt", "lab-b-mgmt"}, "cf": {"lab-mgmt"}}

	g := startGenesisVerb(t, verbSecretsCheck, map[string]string{envGenesisEnv: "lab-mgmt", envBOSHDeployment: "lab-mgmt-cf"}, repos)
	g.wait(t)

	if got := strings.Join(g.recorded(t, "args"), " "); got != "lab-mgmt secrets-check" {
		t.Errorf("genesis was given %q", got)
	}

	if pwd := g.recorded(t, "pwd"); filepath.Base(pwd[0]) != "cf" {
		t.Errorf("genesis ran in %q, want the cf repository", pwd)
	}

	for _, c := range []struct{ env, deployment string }{
		{"lab-b-mgmt", "lab-b-mgmt-bosh"}, {"lab-mgmt", ""}, {"lab-mgmt", "lab-b-mgmt-bosh"}, {"", ""},
	} {
		g := startGenesisVerb(t, verbSecretsCheck, map[string]string{envGenesisEnv: c.env, envBOSHDeployment: c.deployment}, repos)

		if code, lines := g.wait(t); code == 0 {
			t.Errorf("a check of %q %q ran:\n%q", c.env, c.deployment, lines)
		}

		if _, err := os.Stat(filepath.Join(g.out, "args")); err == nil {
			t.Errorf("genesis ran for %q %q", c.env, c.deployment)
		}
	}
}

func TestSecretsCheckIsRegistered(t *testing.T) {
	t.Parallel()

	if v, ok := verbs[verbSecretsCheck]; !ok || v.cancelBudget != 60*time.Second || v.run == nil {
		t.Errorf("the verb table holds %+v", v)
	}
}
