package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/sigchain"
)

// maxPublicKey bounds a public key file.
const maxPublicKey = 4 << 10

// parseUTC reads an RFC 3339 time, refusing one that is not a whole UTC
// second, which the statements require.
func parseUTC(flagName, value string) (time.Time, error) {
	if value == "" {
		return time.Time{}, fmt.Errorf("%w: --%s is required", errUsage, flagName)
	}

	t, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return time.Time{}, fmt.Errorf("%w: --%s: %v", errUsage, flagName, err) //nolint:errorlint // text for the operator
	}

	if _, offset := t.Zone(); offset != 0 || t.Nanosecond() != 0 {
		return time.Time{}, fmt.Errorf("%w: --%s must be a whole second in UTC, such as 2027-01-01T00:00:00Z", errUsage, flagName)
	}

	return t.UTC(), nil
}

// writeNew writes b to path, refusing to replace a file that exists, so a
// ceremony never overwrites a statement it already signed.
func writeNew(path string, b []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644) // #nosec G302 G304 G703 -- a public statement at an operator-given path
	if err != nil {
		return refusef("create %s: %v", path, err)
	}

	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		_ = os.Remove(path) // #nosec G703 -- the file this call just created

		return refusef("write %s: %v", path, err)
	}

	if err := f.Close(); err != nil {
		_ = os.Remove(path) // #nosec G703 -- the file this call just created

		return refusef("close %s: %v", path, err)
	}

	return nil
}

// runStatement writes the canonical statement for a release signing key,
// which the root then signs on the offline machine.
func runStatement(e env, keyPath, serialText, from, to, out string) error {
	if keyPath == "" || out == "" || serialText == "" {
		return fmt.Errorf("%w: statement needs --key, --serial, --not-before, --not-after, and --out", errUsage)
	}

	serial, err := strconv.ParseUint(serialText, 10, 64)
	if err != nil || serial == 0 {
		return fmt.Errorf("%w: --serial must be a positive whole number", errUsage)
	}

	notBefore, err := parseUTC("not-before", from)
	if err != nil {
		return err
	}

	notAfter, err := parseUTC("not-after", to)
	if err != nil {
		return err
	}

	if notAfter.Sub(notBefore) > sigchain.MaxWindow {
		return refusef("the window from %s to %s is longer than %d days, which every verifier refuses",
			from, to, int(sigchain.MaxWindow.Hours()/24))
	}

	line, err := readBounded(keyPath, maxPublicKey)
	if err != nil {
		return err
	}

	pub, err := sigchain.ParsePublicKey(strings.TrimSpace(string(line)))
	if err != nil {
		return refusef("%s: %v", keyPath, err)
	}

	st := sigchain.Statement{
		Domain: sigchain.CLIRelease.StatementDomain, Key: sigchain.KeyLine(pub), Serial: serial,
		NotBefore: notBefore, NotAfter: notAfter,
	}

	b, err := st.Canonical()
	if err != nil {
		return refusef("%v", err)
	}

	if err := writeNew(out, b); err != nil {
		return err
	}

	_, _ = fmt.Fprintf(e.stdout, "wrote %s; sign it on the offline machine with\n  ssh-keygen -Y sign -f <root key> -n %s %s\n",
		out, sigchain.CLIRelease.StatementDomain, filepath.Base(out))

	return nil
}

// parseSerials reads a comma-separated list of serials into ascending
// order, refusing a repeat and a zero.
func parseSerials(text string) ([]uint64, error) {
	serials := []uint64{}

	if strings.TrimSpace(text) == "" {
		return serials, nil
	}

	seen := map[uint64]bool{}

	for _, part := range strings.Split(text, ",") {
		n, err := strconv.ParseUint(strings.TrimSpace(part), 10, 64)
		if err != nil || n == 0 {
			return nil, fmt.Errorf("%w: --serials holds %q, which is not a positive whole number", errUsage, part)
		}

		if seen[n] {
			return nil, fmt.Errorf("%w: --serials names %d twice", errUsage, n)
		}

		seen[n] = true

		serials = append(serials, n)
	}

	sort.Slice(serials, func(i, j int) bool { return serials[i] < serials[j] })

	return serials, nil
}

// runRevocation writes the canonical revocation statement, which the root
// then signs on the offline machine.
func runRevocation(e env, sequenceText, signedAt, serialsText, out string) error {
	if sequenceText == "" || out == "" {
		return fmt.Errorf("%w: revocation needs --sequence, --signed-at, and --out", errUsage)
	}

	sequence, err := strconv.ParseUint(sequenceText, 10, 64)
	if err != nil || sequence == 0 {
		return fmt.Errorf("%w: --sequence must be a positive whole number", errUsage)
	}

	at, err := parseUTC("signed-at", signedAt)
	if err != nil {
		return err
	}

	serials, err := parseSerials(serialsText)
	if err != nil {
		return err
	}

	r := sigchain.Revocation{Domain: sigchain.RevocationDomain, Sequence: sequence, SignedAt: at, Serials: serials}

	b, err := r.Canonical()
	if err != nil {
		return refusef("%v", err)
	}

	if err := writeNew(out, b); err != nil {
		return err
	}

	_, _ = fmt.Fprintf(e.stdout, "wrote %s; sign it on the offline machine with\n  ssh-keygen -Y sign -f <root key> -n %s %s\n",
		out, sigchain.RevocationDomain, filepath.Base(out))

	return nil
}
