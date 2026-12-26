package workerunit

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"golang.org/x/crypto/ssh"

	"github.com/fivetwenty-io/ocfp-cli/internal/ownerrecord"
)

// The scripts below run on the bastion through the operator's login shell,
// each as one bash -c '...' command, so none of them may hold a single
// quote. Only the steps that must be root run under sudo: the creation of
// the worker's directory, the placing of the enrollment's root-owned
// inputs, and prepare itself. No script ever carries the enrollment
// address, which travels only as an uploaded file.
const (
	// RemoteOCFP is the ocfp binary the worker runs on its bastion, and
	// the one that runs the enrollment's root steps.
	RemoteOCFP = "/usr/local/bin/ocfp"

	// loopbackHost and loopbackPort are where the worker reaches its own
	// bastion's sshd.
	loopbackHost = "127.0.0.1"
	loopbackPort = 22

	// sshDir, spoolDir, and the file names below are inside the worker's
	// directory.
	sshDir           = "ssh"
	spoolDir         = "spool"
	loopbackKey      = "ssh/id_ed25519"
	knownHostsFile   = "ssh/known_hosts"
	recordFile       = "bastion.json"
	attestationFile  = "attestation.json"
	signatureFile    = "attestation.sig"
	enrollmentUpload = ".enrollment.upload"

	// workerName names the worker's loopback key.
	workerName = "bloc-worker"

	// ed25519Type is the key type the host key must have.
	ed25519Type = "ssh-ed25519"
)

var (
	// ErrProbe reports a bastion probe that did not report a value the
	// install needs.
	ErrProbe = errors.New("the bastion probe did not report what the worker install needs")

	// ErrNoHostKey reports a bastion with no usable ed25519 host key, which
	// the attestation must be signed with.
	ErrNoHostKey = errors.New("the bastion has no ed25519 host key at " + HostPublicKeyPath)

	// ErrNoShown reports enrollment output that holds no result.
	ErrNoShown = errors.New("the bastion's ocfp printed no enrollment result")

	// errQuote reports a script that would break out of bash -c '...'.
	errQuote = errors.New("a bastion script holds a single quote")

	// errNotBash reports a step of the update that bash did not wrap.
	errNotBash = errors.New("a step of the worker's update is not a bash script")
)

// Probe is what the bastion reports before the enrollment is set up.
type Probe struct {
	// User and Group are the operator the worker runs as.
	User  string
	Group string
	// Home is the operator's home directory.
	Home string
	// HostKey is the ed25519 host public key, in authorized_keys form.
	HostKey string
	// EnrollCLI reports that the bastion's ocfp has 'worker enroll'.
	EnrollCLI bool
	// IdleCLI reports that the bastion's ocfp has 'worker when-idle'.
	IdleCLI bool
	// OCFP is the signing roots and the digest of the bastion's ocfp.
	OCFP OCFPState
}

// The signing roots that ocfp's version output names: the public test root
// of a lab build, or the shipped roots of every other build.
const (
	SigningRootsTest    = "test"
	SigningRootsShipped = "shipped"
)

// digestPattern matches a sha256 digest as sha256sum prints it.
var digestPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// OCFPState is what the bastion's ocfp reports about itself: the signing
// roots it trusts, as its version output names them, and the sha256
// digest of the binary. Either is empty when the bastion has no ocfp, and
// SigningRoots is empty when its ocfp predates the field.
type OCFPState struct {
	SigningRoots string
	Digest       string
}

// Record is the bastion record the worker reads to reach its own bastion.
// Its fields are exactly the ones the worker's record loader accepts, and
// it refuses any other.
type Record struct {
	Host       string `json:"host"`
	Port       int    `json:"port"`
	User       string `json:"user"`
	KeyPath    string `json:"key_path"`
	KnownHosts string `json:"known_hosts"`
	RemoteOCFP string `json:"remote_ocfp"`
	OwnerDir   string `json:"owner_dir"`
	SpoolRoot  string `json:"spool_root"`
}

// EnrollHelpText and WhenIdleHelpText are what the help of 'worker enroll
// prepare' and 'worker when-idle' holds, and what tells an ocfp that has the
// command from one that prints another command's help.
const (
	EnrollHelpText   = "--start"
	WhenIdleHelpText = "when-idle --"
)

const probeScript = `echo "user=$(id -un)"
echo "group=$(id -gn)"
echo "home=$HOME"
enroll_cli=no
if [ -x {{OCFP}} ] && grep -q -- ` + EnrollHelpText + ` <<<"$({{OCFP}} --no-log worker enroll prepare --help 2>/dev/null)"; then enroll_cli=yes; fi
echo "enroll_cli=$enroll_cli"
idle_cli=no
if [ -x {{OCFP}} ] && grep -q "` + WhenIdleHelpText + `" <<<"$({{OCFP}} --no-log worker when-idle --help 2>/dev/null)"; then idle_cli=yes; fi
echo "idle_cli=$idle_cli"
host_key=""
if [ -r {{HOST_KEY}} ]; then host_key="$(head -n 1 {{HOST_KEY}})"; fi
echo "host_key=$host_key"
` + ocfpStateScript

// ocfpStateScript prints the signing roots that the installed ocfp's
// version output names, and the installed binary's sha256 digest. It
// needs no privilege and changes nothing.
const ocfpStateScript = `signing_roots=""
ocfp_digest=""
if [ -x {{OCFP}} ]; then
  signing_roots="$({{OCFP}} --no-log version --output json 2>/dev/null | sed -n "s/.*\"signingRoots\": *\"\([a-z]*\)\".*/\1/p" | head -n 1 || true)"
  ocfp_digest="$(sha256sum {{OCFP}} 2>/dev/null | cut -d" " -f1 || true)"
fi
echo "signing_roots=$signing_roots"
echo "ocfp_digest=$ocfp_digest"`

// directoryScript also gives the operator the owner record's directory,
// because the worker writes the record as the operator, and every job
// reads it as the operator. The store refuses a directory that group or
// other could write, so the mode stays 0750.
const directoryScript = `sudo install -d -m 0755 -o root -g root {{ROOT}}
sudo install -d -m 0700 -o {{USER}} -g {{GROUP}} {{DIR}} {{DIR}}/{{SSH}} {{DIR}}/{{SPOOL}}
sudo install -d -m 0750 -o {{USER}} -g {{GROUP}} {{OWNER}}`

// blocScript places the bloc's name as root beside the enrollment
// address, and only when it differs.
const blocScript = `sudo install -d -m 0755 -o root -g root {{ETC}}
if [ "$(cat {{ETC}}/bloc 2>/dev/null || true)" != "{{BLOC}}" ]; then
  tmp="$(sudo mktemp {{ETC}}/.bloc.XXXXXX)"
  printf "%s\n" {{BLOC}} | sudo tee "$tmp" >/dev/null
  sudo chmod 0644 "$tmp"
  sudo mv -f "$tmp" {{ETC}}/bloc
  echo "{{MARKER}} bloc"
fi
`

// addressScript places the uploaded enrollment address as root at mode
// 0644, only when it differs, and removes the upload however it ends.
const addressScript = `trap "rm -f -- {{UPLOAD}}" EXIT
if ! cmp -s {{UPLOAD}} {{ETC}}/enrollment; then
  tmp="$(sudo mktemp {{ETC}}/.enrollment.XXXXXX)"
  sudo cp -- {{UPLOAD}} "$tmp"
  sudo chmod 0644 "$tmp"
  sudo mv -f "$tmp" {{ETC}}/enrollment
  echo "{{MARKER}} enrollment"
fi
rm -f -- {{UPLOAD}}
`

// prepareCommand runs prepare as root. It prints its result as JSON on
// its last line, and it leaves the service stopped on a bastion with no
// enrollment address.
const prepareCommand = `sudo {{OCFP}} --no-log worker enroll prepare --start --json`

// loopbackScript gives the worker a key that only reaches this bastion's
// own sshd, authorizes it for the operator from the loopback addresses
// alone, and pins this bastion's host keys for 127.0.0.1.
const loopbackScript = `if [ ! -f {{KEY}} ]; then
  ssh-keygen -q -t ed25519 -N "" -C {{COMMENT}} -f {{KEY}}
  echo "{{MARKER}} loopback key"
fi
if [ ! -s {{KEY}}.pub ]; then ssh-keygen -y -f {{KEY}} > {{KEY}}.pub; fi
line="from=\"127.0.0.1,::1\",no-agent-forwarding,no-port-forwarding,no-X11-forwarding $(cut -d" " -f1,2 {{KEY}}.pub) {{COMMENT}}"
if [ ! -d "$HOME/.ssh" ]; then mkdir -m 0700 "$HOME/.ssh"; fi
if [ ! -e "$HOME/.ssh/authorized_keys" ]; then install -m 0600 /dev/null "$HOME/.ssh/authorized_keys"; fi
if ! grep -qxF -- "$line" "$HOME/.ssh/authorized_keys"; then
  tmp="$(mktemp "$HOME/.ssh/authorized_keys.XXXXXX")"
  awk -v c={{COMMENT}} "\$NF != c" "$HOME/.ssh/authorized_keys" > "$tmp"
  printf "%s\n" "$line" >> "$tmp"
  chmod 0600 "$tmp"
  mv -f "$tmp" "$HOME/.ssh/authorized_keys"
  echo "{{MARKER}} loopback authorization"
fi
known="$(for f in /etc/ssh/ssh_host_*_key.pub; do printf "{{LOOPBACK}} %s\n" "$(cut -d" " -f1,2 "$f")"; done)"
if [ "$(cat {{KNOWN}} 2>/dev/null || true)" != "$known" ]; then
  printf "%s\n" "$known" > {{KNOWN}}.tmp
  chmod 0644 {{KNOWN}}.tmp
  mv -f {{KNOWN}}.tmp {{KNOWN}}
  echo "{{MARKER}} loopback known hosts"
fi`

const recordScript = `echo {{RECORD}} | base64 -d > {{FILE}}.tmp
chmod 0600 {{FILE}}.tmp
if cmp -s {{FILE}}.tmp {{FILE}}; then
  rm -f {{FILE}}.tmp
else
  mv -f {{FILE}}.tmp {{FILE}}
  echo "{{MARKER}} record"
fi`

// updateFrame runs the update's steps in order, each in a subshell of its
// own, and restarts the worker when one of them printed a change line. The
// first failure ends it and names the step.
const updateFrame = `log="$(mktemp)"
step="starting"
trap "rc=\$?; rm -f -- \"\$log\"; if [ \$rc -ne 0 ]; then echo \"failed while \$step\" >&2; fi" EXIT
{{STEPS}}if grep -q "^{{MARKER}}" "$log"; then
  step="restarting a running bloc worker"
  {{RESTART}}
fi`

const updateStepFrame = `step="{{WHAT}}"
(
{{SCRIPT}}
) | tee -a "$log"
`

// bash wraps script into one bash -c '...' command that stops at the
// first failure.
func bash(script string, pairs ...string) (string, error) {
	body := "set -euo pipefail\n" + strings.NewReplacer(pairs...).Replace(script)
	if strings.Contains(body, "'") {
		return "", errQuote
	}

	return "bash -c '" + body + "'", nil
}

// ProbeCommand returns the command that reports, one key=value line each,
// the operator's user, group, and home, whether the bastion's ocfp has
// 'worker enroll' and 'worker when-idle', and the ed25519 host public key.
func ProbeCommand(bloc string) (string, error) {
	if _, err := Dir(bloc); err != nil {
		return "", err
	}

	return bash(probeScript, "{{OCFP}}", RemoteOCFP, "{{HOST_KEY}}", HostPublicKeyPath)
}

// OCFPStateCommand returns the command that reads the signing roots and
// the digest of the bastion's ocfp, with a script that changes nothing.
func OCFPStateCommand() (string, error) {
	return bash(ocfpStateScript, "{{OCFP}}", RemoteOCFP)
}

// ParseOCFPState reads what OCFPStateCommand printed, or the same lines in
// the probe's output. A login banner may come first, so each key's last
// line wins.
func ParseOCFPState(out string) OCFPState {
	return ocfpState(probeValues(out))
}

// ocfpState keeps the signing roots only when they name a known build, and
// the digest only when it is a sha256 digest, so anything else reads as
// unknown.
func ocfpState(values map[string]string) OCFPState {
	var state OCFPState

	switch roots := values["signing_roots"]; roots {
	case SigningRootsTest, SigningRootsShipped:
		state.SigningRoots = roots
	}

	if digest := values["ocfp_digest"]; digestPattern.MatchString(digest) {
		state.Digest = digest
	}

	return state
}

// probeValues reads key=value lines, where each key's last line wins.
func probeValues(out string) map[string]string {
	values := map[string]string{}

	for line := range strings.SplitSeq(out, "\n") {
		key, value, ok := strings.Cut(strings.TrimRight(line, "\r"), "=")
		if ok {
			values[key] = strings.TrimSpace(value)
		}
	}

	return values
}

// ParseProbe reads what ProbeCommand printed. A login banner may come
// first, so each key's last line wins.
func ParseProbe(out string) (Probe, error) {
	values := probeValues(out)

	probe := Probe{
		User:      values["user"],
		Group:     values["group"],
		Home:      values["home"],
		HostKey:   values["host_key"],
		EnrollCLI: values["enroll_cli"] == "yes",
		IdleCLI:   values["idle_cli"] == "yes",
		OCFP:      ocfpState(values),
	}

	for key, value := range map[string]string{"user": probe.User, "group": probe.Group, "home": probe.Home} {
		if value == "" {
			return Probe{}, fmt.Errorf("%w: no %s", ErrProbe, key)
		}
	}

	_, err := HostKeyFingerprint(probe.HostKey)
	if err != nil {
		return Probe{}, err
	}

	return probe, nil
}

// HostKeyFingerprint returns the SHA256 fingerprint of an ed25519 public
// key in authorized_keys form, as ssh-keygen -l prints it.
func HostKeyFingerprint(authorizedKey string) (string, error) {
	fields := strings.Fields(authorizedKey)
	if len(fields) < 2 || fields[0] != ed25519Type {
		return "", ErrNoHostKey
	}

	wire, err := base64.StdEncoding.DecodeString(fields[1])
	if err != nil {
		return "", ErrNoHostKey
	}

	key, err := ssh.ParsePublicKey(wire)
	if err != nil || key.Type() != ed25519Type {
		return "", ErrNoHostKey
	}

	return ssh.FingerprintSHA256(key), nil
}

// DirectoryCommand returns the command that creates DataRoot owned by root
// and bloc's worker directory, with its ssh and spool directories, owned
// by the operator with mode 0700, and the owner record's directory, owned
// by the operator with mode 0750.
func DirectoryCommand(bloc string, probe Probe) (string, error) {
	dir, err := Dir(bloc)
	if err != nil {
		return "", err
	}

	if !userPattern.MatchString(probe.User) || probe.User == "root" || !userPattern.MatchString(probe.Group) {
		return "", fmt.Errorf("%w: user %q and group %q must be the operator's own",
			ErrInvalidUnitParams, probe.User, probe.Group)
	}

	return bash(directoryScript,
		"{{ROOT}}", DataRoot, "{{USER}}", probe.User, "{{GROUP}}", probe.Group,
		"{{DIR}}", dir, "{{SSH}}", sshDir, "{{SPOOL}}", spoolDir, "{{OWNER}}", ownerrecord.DefaultDir)
}

// EnrollmentUploadPath returns where the enrollment address is uploaded
// in bloc's worker directory before the enrollment script places it.
func EnrollmentUploadPath(bloc string) (string, error) {
	return inDir(bloc, enrollmentUpload)
}

// EnrollCommand returns the command that places bloc's name and, with
// address, the uploaded enrollment address in the root-owned enrollment
// directory, and then runs prepare as root, which starts the service
// once the bastion has an address. With no address it leaves any address
// the bastion already holds as it is.
func EnrollCommand(bloc string, address bool) (string, error) {
	upload, err := EnrollmentUploadPath(bloc)
	if err != nil {
		return "", err
	}

	script := blocScript
	if address {
		script += addressScript
	}

	return bash(script+prepareCommand,
		"{{ETC}}", EtcDir, "{{BLOC}}", bloc, "{{UPLOAD}}", upload,
		"{{OCFP}}", RemoteOCFP, "{{MARKER}}", ChangeMarker)
}

// ShowCommand returns the command that prints the enrollment as JSON. It
// needs no root, because nothing it reads is a secret.
func ShowCommand() string {
	return RemoteOCFP + " --no-log worker enroll show --json"
}

// ParseShown reads the result that prepare or show printed as JSON on
// the last such line of out, after any login banner or change lines.
func ParseShown(out string) (Shown, error) {
	lines := strings.Split(strings.TrimRight(out, "\r\n"), "\n")

	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if !strings.HasPrefix(line, "{") {
			continue
		}

		var s Shown
		if err := json.Unmarshal([]byte(line), &s); err != nil {
			return Shown{}, fmt.Errorf("%w: %w", ErrNoShown, err)
		}

		return s, nil
	}

	return Shown{}, ErrNoShown
}

// RestartCommand returns the command that restarts bloc's worker when it
// is running, so a changed unit or record takes effect, and does nothing
// when it is not.
func RestartCommand(bloc string) (string, error) {
	name, err := UnitName(bloc)
	if err != nil {
		return "", err
	}

	return "sudo systemctl try-restart " + name, nil
}

// updateStep is one script of the update, wrapped by bash, and what it does.
type updateStep struct {
	what string
	cmd  string
}

// UpdateCommand returns the command that creates bloc's worker directory,
// writes its loopback key, the bastion record, and its unit, and restarts a
// running worker when any of them changed. The bastion's ocfp runs it all
// under one hold of the lock that every job holds, so it changes nothing
// while a job runs. ParseBusy reads that answer from the output.
func UpdateCommand(bloc string, probe Probe) (string, error) {
	record, err := NewRecord(bloc, probe.User)
	if err != nil {
		return "", err
	}

	unit, err := Render(bloc, UnitParams{User: probe.User, Home: probe.Home})
	if err != nil {
		return "", fmt.Errorf("rendering %s for %s: %w", TemplateName, probe.User, err)
	}

	var steps []updateStep

	for _, s := range []struct {
		what  string
		build func() (string, error)
	}{
		{"creating the worker directory", func() (string, error) { return DirectoryCommand(bloc, probe) }},
		{"writing the loopback key", func() (string, error) { return LoopbackCommand(bloc) }},
		{"writing the bastion record", func() (string, error) { return RecordCommand(bloc, record) }},
		{"installing " + UnitPath, func() (string, error) { return InstallCommand(bloc, unit) }},
	} {
		cmd, err := s.build()
		if err != nil {
			return "", fmt.Errorf("%s: %w", s.what, err)
		}

		steps = append(steps, updateStep{what: s.what, cmd: cmd})
	}

	restart, err := RestartCommand(bloc)
	if err != nil {
		return "", err
	}

	script, err := updateScript(steps, restart)
	if err != nil {
		return "", err
	}

	return RemoteOCFP + " --no-log worker when-idle -- " + script, nil
}

// updateScript joins steps into one script that runs restart when any of
// them changed something.
func updateScript(steps []updateStep, restart string) (string, error) {
	var all strings.Builder

	for _, s := range steps {
		body, ok := strings.CutPrefix(s.cmd, "bash -c '")
		if !ok {
			return "", fmt.Errorf("%s: %w", s.what, errNotBash)
		}

		all.WriteString(strings.NewReplacer(
			"{{WHAT}}", s.what, "{{SCRIPT}}", strings.TrimSuffix(body, "'")).Replace(updateStepFrame))
	}

	return bash(updateFrame, "{{STEPS}}", all.String(), "{{MARKER}}", ChangeMarker, "{{RESTART}}", restart)
}

// LoopbackCommand returns the command that makes the worker's loopback
// key, authorizes it for the operator from 127.0.0.1 and ::1 only, and
// writes the known_hosts file that pins this bastion's host keys.
func LoopbackCommand(bloc string) (string, error) {
	dir, err := Dir(bloc)
	if err != nil {
		return "", err
	}

	return bash(loopbackScript,
		"{{KEY}}", dir+"/"+loopbackKey, "{{KNOWN}}", dir+"/"+knownHostsFile,
		"{{COMMENT}}", workerName+"@"+bloc, "{{LOOPBACK}}", loopbackHost, "{{MARKER}}", ChangeMarker)
}

// NewRecord returns bloc's bastion record for the operator user.
func NewRecord(bloc, user string) (Record, error) {
	dir, err := Dir(bloc)
	if err != nil {
		return Record{}, err
	}

	if !userPattern.MatchString(user) || user == "root" {
		return Record{}, fmt.Errorf("%w: user %q must be the operator's own user name", ErrInvalidUnitParams, user)
	}

	return Record{
		Host:       loopbackHost,
		Port:       loopbackPort,
		User:       user,
		KeyPath:    dir + "/" + loopbackKey,
		KnownHosts: dir + "/" + knownHostsFile,
		RemoteOCFP: RemoteOCFP,
		OwnerDir:   ownerrecord.DefaultDir,
		SpoolRoot:  dir + "/" + spoolDir,
	}, nil
}

// RecordCommand returns the command that writes record as bloc's
// bastion.json with mode 0600, and reports a change only when it differs.
func RecordCommand(bloc string, record Record) (string, error) {
	file, err := inDir(bloc, recordFile)
	if err != nil {
		return "", err
	}

	body, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return "", fmt.Errorf("encoding the bastion record: %w", err)
	}

	return bash(recordScript,
		"{{RECORD}}", base64.StdEncoding.EncodeToString(append(body, '\n')),
		"{{FILE}}", file, "{{MARKER}}", ChangeMarker)
}

// inDir returns name inside bloc's worker directory.
func inDir(bloc, name string) (string, error) {
	dir, err := Dir(bloc)
	if err != nil {
		return "", err
	}

	return dir + "/" + name, nil
}
