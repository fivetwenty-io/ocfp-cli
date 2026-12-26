package provision

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/ownerrecord"
	"github.com/fivetwenty-io/ocfp-cli/internal/workerunit"
)

// OCFPUnsyncedMarker is the line the swap prints when the new ocfp is in
// place and the directory's sync to disk failed.
const OCFPUnsyncedMarker = "ocfp-swap: unsynced"

// ocfpStaleMinutes is how old a cut run's file must be before a later run
// removes it. No live run keeps its file nearly that long, and a run whose
// file is gone fails and leaves the installed ocfp as it was.
const ocfpStaleMinutes = 60

// GenerateOCFPUploadInstallScript returns a bash fragment that puts the
// ocfp uploaded to path upload, whose sha256 is digest, in place of the
// bastion's ocfp, and removes the upload. forWorker refuses an ocfp that
// lacks a command the bloc worker's setup needs.
func GenerateOCFPUploadInstallScript(upload, digest string, forWorker bool) (string, error) {
	if !sha256Hex.MatchString(digest) {
		return "", fmt.Errorf("%w: the upload's digest is not a lower-case hex SHA-256", ErrOCFPReleaseInvalid)
	}

	lines := append(make([]string, 0, scriptBufferBase),
		"# OCFP CLI upload install",
		"",
		`OCFP_INSTALL_PATH="`+OCFPInstallPath+`"`,
		"",
	)
	lines = append(lines, ocfpSwapFunctions()...)

	return strings.Join(append(lines,
		"",
		"OCFP_UPLOAD="+shellSingleQuote(upload),
		`ocfp_remove_stale "$(dirname "${OCFP_UPLOAD}")" "ocfp-upload-*"`,
		`ocfp_swap "${OCFP_UPLOAD}" '`+digest+`' `+yesNo(forWorker),
	), "\n"), nil
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}

	return "no"
}

// ocfpSwapFunctions returns the bash functions that both install paths use
// to replace the bastion's ocfp, and the trap that cleans up after them.
//
// ocfp_swap writes the new ocfp beside the installed one, under a name no
// other run has, checks it there, and renames it into place, so whoever
// starts ocfp finds a whole one at every moment. The rename runs under the
// lock that every job of the bloc worker holds until it ends, taken by the
// new ocfp's 'worker when-idle', or by the installed one's when the new
// one is too old to have it. Beside a running job it keeps the installed
// ocfp, prints when-idle's busy line, and ends the script with success.
// When neither ocfp can check, it goes ahead only on a bastion that surely
// has no owner record, because no job runs without one.
func ocfpSwapFunctions() []string {
	return strings.Split(strings.NewReplacer(
		"{{OWNER}}", ownerrecord.DefaultDir,
		"{{STALE}}", strconv.Itoa(ocfpStaleMinutes),
		"{{BUSY}}", workerunit.BusyMarker,
		"{{UNSYNCED}}", OCFPUnsyncedMarker,
		"{{ENROLL_HELP}}", workerunit.EnrollHelpText,
		"{{IDLE_HELP}}", workerunit.WhenIdleHelpText,
	).Replace(ocfpSwapScript), "\n")
}

const ocfpSwapScript = `OCFP_DL=""
OCFP_ROOT_DIR=""
OCFP_UPLOAD=""
OCFP_NEW=""
ocfp_cleanup() {
    [ -z "${OCFP_DL}" ] || rm -rf -- "${OCFP_DL}" || true
    [ -z "${OCFP_UPLOAD}" ] || rm -f -- "${OCFP_UPLOAD}" || true
    [ -z "${OCFP_ROOT_DIR}" ] || sudo rm -rf -- "${OCFP_ROOT_DIR}" || true
    [ -z "${OCFP_NEW}" ] || sudo rm -f -- "${OCFP_NEW}" || true
}
trap ocfp_cleanup EXIT

# Says why the new ocfp was refused, and ends the script.
ocfp_refuse() {
    log_error "$1. The ocfp on the bastion was not changed"
    exit 1
}

# Removes the files in directory $1 that match $2 and that a cut run left.
ocfp_remove_stale() {
    sudo find "$1" -maxdepth 1 -type f -name "$2" -mmin +{{STALE}} -delete 2>/dev/null \
        || log_warning "Could not look for the files of an earlier run in $1"
}

# Succeeds when the help of the command after $2, in the ocfp at $1, holds $2.
ocfp_has() {
    local bin="$1" text="$2"
    shift 2
    [ -x "${bin}" ] && grep -q -- "${text}" <<<"$("${bin}" --no-log "$@" --help 2>/dev/null </dev/null)"
}

# Puts the ocfp at $1, whose sha256 is $2, in place of the installed one. $3
# is yes when the bloc worker's setup needs it.
ocfp_swap() {
    local src="$1" digest="$2" for_worker="$3"
    local dir checker="" out rc=0 move
    dir="$(dirname "${OCFP_INSTALL_PATH}")"

    # Write it beside the installed one, under a name no other run has.
    ocfp_remove_stale "${dir}" ".ocfp.new.*"
    OCFP_NEW="$(sudo mktemp "${dir}/.ocfp.new.XXXXXXXXXX")" || ocfp_refuse "Could not make a file for the new ocfp in ${dir}"
    out="$(sudo cp -- "${src}" "${OCFP_NEW}" 2>&1)" || ocfp_refuse "Could not write the new ocfp to ${dir}: ${out}"
    out="$(sudo chmod 0755 "${OCFP_NEW}" 2>&1)" || ocfp_refuse "Could not make the new ocfp executable: ${out}"
    out="$(sudo sync -- "${OCFP_NEW}" 2>&1)" || ocfp_refuse "Could not sync the new ocfp to disk: ${out}"

    # Check it before anything can start it.
    printf '%s  %s\n' "${digest}" "${OCFP_NEW}" | sha256sum -c --quiet --strict - >/dev/null 2>&1 \
        || ocfp_refuse "The new ocfp in ${dir} does not match its SHA-256"
    out="$("${OCFP_NEW}" --no-log version 2>&1 </dev/null)" || ocfp_refuse "The new ocfp does not run on this bastion: ${out}"
    if [ "${for_worker}" = yes ]; then
        ocfp_has "${OCFP_NEW}" "{{ENROLL_HELP}}" worker enroll prepare \
            || ocfp_refuse "The new ocfp has no 'ocfp worker enroll', which the bloc worker's setup needs"
        ocfp_has "${OCFP_NEW}" "{{IDLE_HELP}}" worker when-idle \
            || ocfp_refuse "The new ocfp has no 'ocfp worker when-idle', which the bloc worker's setup needs"
    fi

    # Find the ocfp that can tell whether a job is running.
    if ocfp_has "${OCFP_NEW}" "{{IDLE_HELP}}" worker when-idle; then
        checker="${OCFP_NEW}"
    elif ocfp_has "${OCFP_INSTALL_PATH}" "{{IDLE_HELP}}" worker when-idle; then
        checker="${OCFP_INSTALL_PATH}"
    elif out="$(sudo env LC_ALL=C stat -- "{{OWNER}}" 2>&1)"; then
        ocfp_refuse "A job might be running on this bastion, because {{OWNER}} exists, and neither the new ocfp nor the installed one has 'ocfp worker when-idle' to check for one. Choose an ocfp that has it and run init again. Leaving bastion.ocfpCli.version unset gives the bastion the version of the ocfp that runs init"
    elif ! grep -q "No such file or directory$" <<<"${out}"; then
        ocfp_refuse "A job might be running on this bastion, because {{OWNER}} could not be read (${out}), and neither the new ocfp nor the installed one has 'ocfp worker when-idle' to check for one. Make {{OWNER}} readable for sudo, or choose an ocfp that has the command by leaving bastion.ocfpCli.version unset, and run init again"
    fi

    # The sync belongs to the change, so a dropped connection cuts neither.
    move='sudo mv -f -- "$1" "$2" && { sudo sync -- "$3" || echo "{{UNSYNCED}}"; }'
    set -- bash -c "${move}" ocfp-swap "${OCFP_NEW}" "${OCFP_INSTALL_PATH}" "${dir}"
    if [ -n "${checker}" ]; then
        set -- "${checker}" --no-log worker when-idle -- "$@"
    fi
    out="$("$@" 2>&1 </dev/null)" || rc=$?

    if [ "${rc}" -ne 0 ]; then
        ocfp_refuse "Could not check for a running job and put the new ocfp in place: ${out}"
    fi
    if grep "^{{BUSY}}" <<<"${out}"; then
        log_warning "The ocfp on the bastion was not replaced, because the bloc worker is busy"
        exit 0
    fi
    if grep "^{{UNSYNCED}}" <<<"${out}"; then
        log_warning "The new ocfp is in place, but syncing ${dir} to disk failed"
    fi

    OCFP_NEW=""
    log_success "Installed the new ocfp at ${OCFP_INSTALL_PATH}"
}`
