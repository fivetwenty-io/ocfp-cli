package jobexec

import (
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestWithheldKeepsOnlyCountsAndTaskNumbers(t *testing.T) {
	t.Parallel()

	var out, errs withheld

	// A line can arrive in pieces, and colored.
	for _, p := range []string{"Ta", "sk 17 | 10:00:00 | Preparing deployment\n", "\x1b[1mTask 18\x1b[0m done\nUnseal Key 1: ", "secret-share\n"} {
		_, _ = out.Write([]byte(p))
	}

	_, _ = errs.Write([]byte("Task 17\n" + strings.Repeat("x", withheldLineMax+1) + " Task 99\nno end"))

	got := withheldSummary("deploy", &out, &errs)

	want := "`genesis deploy` wrote 6 lines of output, which the job's log leaves out, " +
		"because the vault's kit prints the vault's unseal shares and root token there; the BOSH tasks it named are 17, 18"
	if got != want {
		t.Fatalf("summary\n%q\nwant\n%q", got, want)
	}

	if len(out.partial) != 0 || len(errs.partial) != 0 {
		t.Error("a withheld stream kept part of a line")
	}
}

func TestWithheldSaysSoWhenNoTaskRan(t *testing.T) {
	t.Parallel()

	var w withheld

	_, _ = w.Write([]byte("Initial Root Token: hvs.x\n"))

	if got := withheldSummary("do init", &w); strings.Contains(got, "BOSH tasks") || !strings.HasPrefix(got, "`genesis do init` wrote 1 line of output,") {
		t.Fatalf("summary %q", got)
	}
}

func TestGenesisQuietLogsCoversEveryLogSlot(t *testing.T) {
	t.Parallel()

	env := genesisQuietLogs()
	if len(env) != genesisLogSlots {
		t.Fatalf("%d entries, want %d", len(env), genesisLogSlots)
	}

	for i, kv := range env {
		if want := "GENESIS_ACTIVE_LOG_" + strconv.Itoa(i) + "=/dev/null"; kv != want {
			t.Errorf("entry %d is %q, want %q", i, kv, want)
		}
	}
}

// The lines Genesis prints when its preflight halts a deploy at a missing
// stemcell, in its default pointer style, colored, as the vault step's
// streams receive them.
const (
	preflightStdout = "[ocfp-x-mgmt/openbao] running stemcell checks...\n" +
		"\x1b[31m✘\x1b[0m Stemcell default (ubuntu-noble/1.647) missing for CPI pve!\n"
	preflightStderr = "\n" +
		"\x1b[1;37;41m ERROR \x1b[0m\x1b[31m▶\x1b[0m ocfp-x-mgmt/openbao required stemcells source unknown - requires manual upload:\n" +
		"         - ubuntu-noble@1.647\n" +
		"\n" +
		"\x1b[1;33;41m FATAL \x1b[0m\x1b[31m▶\x1b[0m Stemcell check failed: required stemcells source unknown - requires manual upload:\n" +
		"         - ubuntu-noble@1.647\n"
)

// relayStreams returns a relaying stdout and stderr that took out and errs.
func relayStreams(out, errs string) (*withheld, *withheld) {
	o, e := &withheld{relay: true}, &withheld{relay: true}
	_, _ = o.Write([]byte(out))
	_, _ = e.Write([]byte(errs))

	return o, e
}

func TestWithheldRelaysTheErrorsOfAPreflightHalt(t *testing.T) {
	t.Parallel()

	o, e := relayStreams(preflightStdout, preflightStderr)
	got := relayedErrors(o, e)

	want := []string{
		"ERROR: ocfp-x-mgmt/openbao required stemcells source unknown - requires manual upload:",
		"  - ubuntu-noble@1.647",
		"FATAL: Stemcell check failed: required stemcells source unknown - requires manual upload:",
		"  - ubuntu-noble@1.647",
	}
	if !slices.Equal(got.lines, want) {
		t.Fatalf("relayed\n%q\nwant\n%q", got.lines, want)
	}

	if want := "Stemcell check failed: required stemcells source unknown - requires manual upload: - ubuntu-noble@1.647"; got.halt != want {
		t.Errorf("halt %q, want %q", got.halt, want)
	}

	if got.left != 0 {
		t.Errorf("%d lines left out, want none", got.left)
	}
}

func TestWithheldRelaysEachPreflightHalt(t *testing.T) {
	t.Parallel()

	for _, line := range []string{
		" FATAL > Preflight checks failed; deployment operation halted.",
		"[FATAL] Failed to fix secrets: 2 secrets could not be generated",
		"[🛑FATAL] Failed to fix stemcells: the upload failed",
		"[ocfp-x-mgmt] PREFLIGHT FAILED",
	} {
		o, e := relayStreams("", line+"\n")
		if got := relayedErrors(o, e); got.halt == "" || len(got.lines) != 1 {
			t.Errorf("%q relayed %q with halt %q", line, got.lines, got.halt)
		}
	}
}

func TestWithheldNeverRelaysACredentialUnderAMarker(t *testing.T) {
	t.Parallel()

	const (
		share = "q8Zr3XlVd0mN5pYt7aKcE2hW9sJf4uBoG1iLx6vRnQ0="
		hex   = "9f2c4be81d07a6e35c90b4f1d28e7a6c3b5d0f9e8a7c6b5d4e3f2a1b0c9d8e7f"
		token = "hvs.CAESIJ8kq2Xw0dNv4MZt7rYpL3sGfHb1uEaQzW9xC5nK"
		old   = "s.Qz8kLm3NvB7xYt2WpR5cHd9F"
		mixed = "QzkLmNvBxYtWpRcHdFgAsDfGhJk"
	)

	errs := " ERROR ▶ unsealing failed with " + share + "\n" +
		"         - and with key " + hex + "\n" +
		" ERROR ▶ the kit could not log in\n" +
		"         Initial Root Token: " + token + "\n" +
		"         the old one was " + old + "\n" +
		"         and before it " + mixed + "\n" +
		"         and nothing more\n" +
		" ERROR ▶ the unseal shares are kept at secret/x\n" +
		" FATAL ▶ Preflight checks failed; deployment operation halted.\n"

	o, e := relayStreams("", errs)
	got := relayedErrors(o, e)

	all := strings.Join(append(slices.Clone(got.lines), got.halt), "\n")
	for _, v := range []string{share, hex, token, old, mixed, "unseal", "Root Token"} {
		if strings.Contains(all, v) {
			t.Errorf("the relayed lines carry %q:\n%s", v, all)
		}
	}

	want := []string{"ERROR: the kit could not log in", "FATAL: Preflight checks failed; deployment operation halted."}
	if !slices.Equal(got.lines, want) {
		t.Errorf("relayed %q, want %q", got.lines, want)
	}

	// A block that carried one credential-shaped line keeps none of the
	// lines after it, so "and nothing more" is left out too.
	if got.left != 7 {
		t.Errorf("%d lines left out, want 7", got.left)
	}
}

func TestWithheldRelaysNothingOnceTheDeployBegins(t *testing.T) {
	t.Parallel()

	o, e := relayStreams("[ocfp-x-mgmt/openbao] all systems ok, initiating BOSH deploy...\n",
		" FATAL ▶ Preflight checks failed; deployment operation halted.\n")
	if got := relayedErrors(o, e); len(got.lines) != 0 || got.halt != "" {
		t.Fatalf("relayed %q with halt %q after the deploy began", got.lines, got.halt)
	}
}

func TestWithheldRelaysNothingOnceABOSHTaskRan(t *testing.T) {
	t.Parallel()

	o, e := relayStreams("Task 17 | 10:00:00 | Preparing deployment\n",
		" FATAL ▶ Preflight checks failed; deployment operation halted.\n")
	if got := relayedErrors(o, e); len(got.lines) != 0 || got.halt != "" {
		t.Fatalf("relayed %q with halt %q after a BOSH task ran", got.lines, got.halt)
	}

	o, e = relayStreams("", " ERROR ▶ a\n\x1b[1mTask 18\x1b[0m | 10:00:01 | Updating\n FATAL ▶ Preflight checks failed; deployment operation halted.\n")
	if got := relayedErrors(o, e); len(got.lines) != 0 || got.halt != "" {
		t.Fatalf("relayed %q with halt %q after a BOSH task ran", got.lines, got.halt)
	}
}

func TestWithheldRelaysNothingWithoutAPreflightHalt(t *testing.T) {
	t.Parallel()

	o, e := relayStreams("", " ERROR ▶ the post-deploy hook failed\n FATAL ▶ Failed to deploy ocfp-x-mgmt\n")
	if got := relayedErrors(o, e); len(got.lines) != 0 || got.halt != "" {
		t.Fatalf("relayed %q with halt %q without a preflight halt", got.lines, got.halt)
	}
}

func TestWithheldRelaysNothingFromAStreamThatDoesNotRelay(t *testing.T) {
	t.Parallel()

	var o, e withheld

	_, _ = e.Write([]byte(preflightStderr))
	if got := relayedErrors(&o, &e); len(got.lines) != 0 || got.halt != "" {
		t.Fatalf("relayed %q with halt %q from streams that withhold everything", got.lines, got.halt)
	}
}

func TestWithheldCapsTheRelayedLines(t *testing.T) {
	t.Parallel()

	var b strings.Builder

	for range relayLineMax + 5 {
		b.WriteString(" ERROR ▶ " + strings.Repeat("a stemcell is missing ", 40) + "\n")
	}

	b.WriteString(" FATAL ▶ Preflight checks failed; deployment operation halted.\n")

	o, e := relayStreams("", b.String())
	got := relayedErrors(o, e)

	if len(got.lines) != relayLineMax {
		t.Fatalf("relayed %d lines, want %d", len(got.lines), relayLineMax)
	}

	for _, l := range got.lines {
		if n := utf8.RuneCountInString(l); n > relayCharMax {
			t.Errorf("a relayed line runs %d characters, over %d", n, relayCharMax)
		}
	}

	if got.left != 6 {
		t.Errorf("%d lines left out, want 6", got.left)
	}

	if got.halt != "Preflight checks failed; deployment operation halted." {
		t.Errorf("halt %q", got.halt)
	}
}

func TestHeldNoticeNamesTheRunAndTheMinutes(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		what    string
		minutes int
		want    string
	}{
		{"deploy", 1, "VAULT_OUTPUT_HELD: The vault deploy is still running (1 minute so far); its output is held back because it prints secrets."},
		{"do init", 2, "VAULT_OUTPUT_HELD: The vault init is still running (2 minutes so far); its output is held back because it prints secrets."},
		{"do unseal", 21, "VAULT_OUTPUT_HELD: The vault unseal is still running (21 minutes so far); its output is held back because it prints secrets."},
	} {
		if got := heldNotice(c.what, c.minutes); got != c.want {
			t.Errorf("heldNotice(%q, %d) = %q, want %q", c.what, c.minutes, got, c.want)
		}
	}
}
