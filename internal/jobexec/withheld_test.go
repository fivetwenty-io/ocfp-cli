package jobexec

import (
	"strconv"
	"strings"
	"testing"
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
