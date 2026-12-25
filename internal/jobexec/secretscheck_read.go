package jobexec

import (
	"bytes"
	"cmp"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// boundedOutput holds up to secretsCheckMax bytes of a stream in memory.
type boundedOutput struct {
	mu   sync.Mutex
	buf  []byte
	size int
}

// Write keeps what fits of p and counts all of it.
func (b *boundedOutput) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.size += len(p)
	b.buf = append(b.buf, p[:min(len(p), secretsCheckMax-len(b.buf))]...)

	return len(p), nil
}

// wipe clears what was kept.
func (b *boundedOutput) wipe() {
	b.mu.Lock()
	defer b.mu.Unlock()

	clear(b.buf)
	b.buf = nil
}

// secretsState is how far the output of a check could be read.
type secretsState int

const (
	// secretsUnreadable is output that does not add up.
	secretsUnreadable secretsState = iota
	// secretsNotStarted is output that ends before the check begins.
	secretsNotStarted
	// secretsNone is the output for a kit that defines no secrets.
	secretsNone
	// secretsRead is output that was read whole.
	secretsRead
)

// The results that genesis gives a secret, as it prints them.
const (
	resultValid   = "valid."
	resultWarning = "warning!"
	resultInvalid = "invalid!"
	resultMissing = "missing!"
)

// The lines of a check that are read. Each is matched from its start, and
// nothing of a line is kept but a name of the strict form below and digits.
var (
	secretsStart  = regexp.MustCompile(`^\s*(?:-\s+)?validating (\d{1,6}) secrets? under path '`)
	secretsAbsent = regexp.MustCompile(`^\[[^\]]{1,128}\]\s+doesn't have any secrets to be validated\.$`)
	secretsItem   = regexp.MustCompile(`^\s*(?:-\s+)?\[\s*(\d{1,6})/\s*(\d{1,6})\]\s+(\S+)\s*(.*)$`)
	secretsResult = regexp.MustCompile(` \.\.\. (valid\.|warning!|invalid!|missing!)$`)
	secretsEnd    = regexp.MustCompile(`^\s*(?:-\s+)?(?:completed|failed)\b[^\[]*\[(\d{1,6}) validated/(\d{1,6}) skipped/(\d{1,6}) errors(?:/(\d{1,6}) warnings)?\]$`)
	secretsDetail = regexp.MustCompile(`^\s*\[(\S)\s*\]\s+(\S.*)$`)

	secretsName       = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*(?:/[A-Za-z0-9_][A-Za-z0-9_.-]*)*(?::[A-Za-z0-9_][A-Za-z0-9_.-]*)?$`)
	secretsMissingKey = regexp.MustCompile(`^missing key ':([a-z][a-z0-9_-]{0,63})'$`)
	secretsExpiry     = regexp.MustCompile(`^Valid: (expires in|expired) (\d{1,6}) days`)
)

// secretsNameMax bounds the length of a name that a check lists.
const secretsNameMax = 256

// kindCertificate is what a check calls an X.509 certificate.
const kindCertificate = "certificate"

// secretsKinds are the starts of the labels that genesis gives secrets,
// each with what a check calls that kind.
var secretsKinds = [][2]string{
	{"X.509 certificate", kindCertificate},
	{"Random", "random value"},
	{"RSA public/private keypair", "RSA key"},
	{"SSH public/private keypair", "SSH key"},
	{"Diffie-Hellman", "Diffie-Hellman parameters"},
	{"UUID", "UUID"},
	{"User-provided", "user-provided value"},
}

// checkedSecret is a secret with a problem.
type checkedSecret struct {
	name    string
	kind    string
	result  string
	reasons []string
}

// line is the line a job lists the secret on.
func (s checkedSecret) line() string {
	verb := map[string]string{resultInvalid: " is invalid", resultMissing: " is missing", resultWarning: " has a warning"}[s.result]

	out := s.name + " (" + s.kind + ")" + verb
	if len(s.reasons) > 0 {
		out += ": " + strings.Join(s.reasons, ", ")
	}

	return out
}

// secretsReport is what a check found.
type secretsReport struct {
	valid, warned, invalid, missing int

	// problems are the secrets that are not valid, the worst first.
	problems []checkedSecret
}

// secretsReader reads the output of a check line by line.
type secretsReader struct {
	report secretsReport

	total, seen int
	started     bool
	none        bool
	ended       bool
	bad         bool

	// item is the secret whose lines are being read, and open is set until
	// its result has been read.
	item *checkedSecret
	open bool
}

// readSecretsCheck reads what genesis wrote during a check. A value that
// genesis quotes can hold anything, lines that look like genesis's own
// among it. So the result counts as read only when the secrets are numbered
// from one to the number that genesis gave before it quoted anything, each
// once and in order, and the counts at the end agree.
func readSecretsCheck(out *boundedOutput) (secretsReport, secretsState) {
	out.mu.Lock()
	defer out.mu.Unlock()

	if out.size > len(out.buf) {
		return secretsReport{}, secretsUnreadable
	}

	var r secretsReader

	for raw := range bytes.Lines(out.buf) {
		r.line(plainLine(strings.TrimRight(string(raw), "\r\n")))
	}

	switch {
	case r.bad:
		return secretsReport{}, secretsUnreadable
	case !r.started && r.none:
		return secretsReport{}, secretsNone
	case !r.started:
		return secretsReport{}, secretsNotStarted
	case !r.ended:
		return secretsReport{}, secretsUnreadable
	}

	order := []string{resultInvalid, resultMissing, resultWarning}

	slices.SortStableFunc(r.report.problems, func(a, b checkedSecret) int {
		return cmp.Compare(slices.Index(order, a.result), slices.Index(order, b.result))
	})

	return r.report, secretsRead
}

// line reads one line.
func (r *secretsReader) line(text string) {
	if m := secretsStart.FindStringSubmatch(text); m != nil {
		r.bad = r.bad || r.started
		r.started, r.total = true, number(m[1])

		return
	}

	if !r.started {
		r.none = r.none || secretsAbsent.MatchString(text)

		return
	}

	if m := secretsItem.FindStringSubmatch(text); m != nil {
		r.begin(number(m[1]), number(m[2]), m[3], m[4])

		return
	}

	if m := secretsEnd.FindStringSubmatch(text); m != nil {
		r.end(number(m[1]), number(m[2]), number(m[3]), number(m[4]))

		return
	}

	switch {
	case r.ended || r.item == nil:
	case r.open:
		r.result(text)
	default:
		r.detail(text)
	}
}

// begin reads the line that starts a secret.
func (r *secretsReader) begin(index, total int, name, rest string) {
	r.close()

	if r.open || r.ended || total != r.total || index != r.seen+1 {
		r.bad = true
	}

	r.seen = index
	r.item = &checkedSecret{name: "a secret whose name is left out"}
	r.open = true

	if len(name) <= secretsNameMax && secretsName.MatchString(name) {
		r.item.name = name
	}

	r.item.kind = secretKind(rest)

	r.result(" " + rest)
}

// secretKind is what a check calls the kind that a secret's label starts
// with. A secret from the manifest has its CredHub name ahead of its label.
func secretKind(label string) string {
	_, after, _ := strings.Cut(label, " ")

	for _, text := range []string{label, after} {
		for _, k := range secretsKinds {
			if strings.HasPrefix(text, k[0]) {
				return k[1]
			}
		}
	}

	return "secret"
}

// result reads a secret's result from the end of a line, when it is there.
// What the kit says of a secret can run over several lines ahead of it.
func (r *secretsReader) result(text string) {
	m := secretsResult.FindStringSubmatch(text)
	if m == nil {
		return
	}

	r.item.result, r.open = m[1], false

	switch m[1] {
	case resultValid:
		r.report.valid++
	case resultWarning:
		r.report.warned++
	case resultInvalid:
		r.report.invalid++
	case resultMissing:
		r.report.missing++
	}
}

// detail reads one line of what genesis says of a secret. It keeps only
// the reasons below, and never the line.
func (r *secretsReader) detail(text string) {
	m := secretsDetail.FindStringSubmatch(text)
	if m == nil || m[1] == "✔" {
		return
	}

	reason := ""

	switch r.item.result {
	case resultMissing:
		if key := secretsMissingKey.FindStringSubmatch(m[2]); key != nil {
			reason = "it lacks the key " + key[1]
		}
	case resultInvalid, resultWarning:
		if r.item.kind == kindCertificate {
			reason = certificateReason(m[2])
		}
	}

	if reason != "" && !slices.Contains(r.item.reasons, reason) {
		r.item.reasons = append(r.item.reasons, reason)
	}
}

// close ends the secret being read.
func (r *secretsReader) close() {
	if r.item == nil || r.open {
		return
	}

	if r.item.result != resultValid {
		if len(r.item.reasons) == 0 && r.item.result != resultMissing {
			r.item.reasons = []string{"its value is not of the form the kit asks for"}
		}

		r.report.problems = append(r.report.problems, *r.item)
	}

	r.item = nil
}

// end reads the counts that end a check.
func (r *secretsReader) end(valid, skipped, failed, warned int) {
	r.close()

	got := r.report
	if r.open || r.ended || r.seen != r.total || skipped != 0 ||
		valid != got.valid || warned != got.warned || failed != got.invalid+got.missing {
		r.bad = true
	}

	r.ended = true
}

// certificateReasons are the starts of the checks that genesis makes of a
// certificate, each with what a failure of it means. The first match counts.
var certificateReasons = [][2]string{
	{"Valid: not yet valid", "it is not valid yet"},
	{"Modulus Agreement", "its key does not match it"},
	{"Self-Signed", "it is not self-signed as the kit asks"},
	{"CA Certificate", "it is not a CA as the kit asks"},
	{"Not a CA Certificate", "it is a CA and the kit asks for one that is not"},
	{"Subject Name ", "its subject name differs"},
	{"Subject Alt Names", "its alternative names differ"},
	{"Specified key usage", reasonUsage},
	{"No key usage", reasonUsage},
	{"Default key usage", reasonUsage},
	{"Default CA key usage", reasonUsage},
}

const reasonUsage = "its key usage differs"

// certificateReason says what a failed check of a certificate means, in
// words that hold nothing of the check's line but a number of days.
func certificateReason(check string) string {
	if m := secretsExpiry.FindStringSubmatch(check); m != nil {
		if m[1] == "expired" {
			return "it expired " + m[2] + " days ago"
		}

		return "it expires in " + m[2] + " days"
	}

	if strings.HasPrefix(check, "Signed by ") {
		if strings.Contains(check, " (specified CA ") {
			return "its signing CA is missing"
		}

		return "it is not signed by the CA the kit names"
	}

	for _, r := range certificateReasons {
		if strings.HasPrefix(check, r[0]) {
			return r[1]
		}
	}

	return "it fails a check that this list cannot name"
}

// number reads digits that a pattern matched, and is zero for none.
func number(digits string) int {
	n, err := strconv.Atoi(digits)
	if err != nil {
		return 0
	}

	return n
}
