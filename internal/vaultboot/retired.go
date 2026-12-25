package vaultboot

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

const (
	// RetireRecordName is the file that records that a bloc's inception
	// vault was retired. The job that retires the vault writes it, on the
	// bastion, in the state directory of the bloc's mgmt vault environment.
	RetireRecordName = "inception-decommissioned"

	// retireRecordMax bounds the bytes of the record that are read.
	retireRecordMax = 64 << 10

	// retireRecordTag starts the one line of RetireRecordCommand's output
	// that is its answer, since a login shell's profile can print before it.
	retireRecordTag = "ocfp-retire-record "

	// The answers RetireRecordCommand gives.
	retireRecordAbsent     = "absent"
	retireRecordPresent    = "present"
	retireRecordUnreadable = "unreadable"
)

// RetireRecordError reports a retire record that cannot be read, so nobody
// can tell whether the bloc's inception vault was retired.
type RetireRecordError struct {
	// Path is the record's file on the bastion, or empty when the bastion
	// did not name it.
	Path string

	// Reason is what kept the record from being read.
	Reason string
}

// Error says which record cannot be read, and why.
func (e *RetireRecordError) Error() string {
	where := e.Path
	if where == "" {
		where = "the retire record on the bastion"
	}

	return fmt.Sprintf("cannot tell whether the bloc's inception vault was retired, because %s cannot be read (%s)", where, e.Reason)
}

// FinalStep reports that a retry cannot help, because the record stays as
// it is until someone fixes it.
func (e *RetireRecordError) FinalStep() bool { return true }

// RetireRecord is what the bastion holds about a retired inception vault.
type RetireRecord struct {
	// Retired is whether the record exists.
	Retired bool

	// StoppedAt is when the vault was stopped, in RFC 3339, or empty when
	// the record does not hold a time.
	StoppedAt string
}

// retireRecordScript prints one tagged line with the answer, the record's
// path, and the record or the reason it cannot be read, the last two in
// base64. The directory mirrors config.StateHome. Only a file that is
// missing counts as absent. A link, a directory, or a file or directory the
// operator may not read is unreadable, because it may hide a record.
const retireRecordScript = `f="${OCFP_HOME:-${XDG_STATE_HOME:-${HOME:?}/.local/state}/ocfp}/vault/{{BLOC}}-mgmt/{{NAME}}"
if [ -L "$f" ] || { [ -e "$f" ] && [ ! -f "$f" ]; }; then a={{UNREADABLE}}; b='it is not a regular file'
elif b="$(LC_ALL=C head -c {{LIMIT}} "$f" 2>&1)"; then a={{PRESENT}}
else case "$b" in *'No such file or directory'*) a={{ABSENT}}; b='' ;; *) a={{UNREADABLE}} ;; esac
fi
printf '\n{{TAG}}%s %s %s\n' "$a" "$(printf %s "$f" | base64 | tr -d '\n')" "$(printf %s "$b" | base64 | tr -d '\n')"`

// RetireRecordCommand returns the shell command that reads the bloc's retire
// record on the bastion. It changes nothing, and ParseRetireRecord reads
// what it prints.
func RetireRecordCommand(bloc string) (string, error) {
	_, err := UnitName(bloc)
	if err != nil {
		return "", err
	}

	return strings.NewReplacer(
		"{{BLOC}}", bloc, "{{NAME}}", RetireRecordName, "{{TAG}}", retireRecordTag,
		"{{LIMIT}}", strconv.Itoa(retireRecordMax+1),
		"{{ABSENT}}", retireRecordAbsent, "{{PRESENT}}", retireRecordPresent, "{{UNREADABLE}}", retireRecordUnreadable,
	).Replace(retireRecordScript), nil
}

// ParseRetireRecord reads the output of RetireRecordCommand. A record that
// exists and decodes means the vault was retired, and a missing one means it
// was not. Anything else is a *RetireRecordError.
func ParseRetireRecord(output string) (RetireRecord, error) {
	answer, path, body, err := retireRecordAnswer(output)
	if err != nil {
		return RetireRecord{}, err
	}

	switch answer {
	case retireRecordAbsent:
		return RetireRecord{}, nil
	case retireRecordPresent:
	default:
		return RetireRecord{}, &RetireRecordError{Path: path, Reason: strings.TrimSpace(body)}
	}

	if len(body) > retireRecordMax {
		return RetireRecord{}, &RetireRecordError{Path: path, Reason: fmt.Sprintf("it is longer than %d bytes", retireRecordMax)}
	}

	var held struct {
		StoppedAt string `json:"stopped_at"`
	}

	err = json.Unmarshal([]byte(body), &held)
	if err != nil {
		return RetireRecord{}, &RetireRecordError{Path: path, Reason: "it is not the JSON the retire job writes"}
	}

	record := RetireRecord{Retired: true}

	// A record without a readable time still says the vault was retired.
	at, err := time.Parse(time.RFC3339, held.StoppedAt)
	if err == nil {
		record.StoppedAt = at.Format(time.RFC3339)
	}

	return record, nil
}

// noRetireAnswer is the reason for output that holds no whole answer.
const noRetireAnswer = "the bastion gave no answer"

// retireRecordAnswer takes the answer, the record's path, and its third
// field out of the last tagged line of output.
func retireRecordAnswer(output string) (string, string, string, error) {
	at := strings.LastIndex("\n"+output, "\n"+retireRecordTag)
	if at < 0 {
		return "", "", "", &RetireRecordError{Reason: noRetireAnswer}
	}

	line, _, _ := strings.Cut(output[at+len(retireRecordTag):], "\n")

	fields := strings.Split(strings.TrimRight(line, "\r"), " ")
	if len(fields) != 3 { //nolint:mnd // the answer, the path, and the body
		return "", "", "", &RetireRecordError{Reason: noRetireAnswer}
	}

	path, err := base64.StdEncoding.DecodeString(fields[1])
	if err != nil {
		return "", "", "", &RetireRecordError{Reason: noRetireAnswer}
	}

	body, err := base64.StdEncoding.DecodeString(fields[2])
	if err != nil {
		return "", "", "", &RetireRecordError{Path: string(path), Reason: noRetireAnswer}
	}

	return fields[0], string(path), string(body), nil
}
