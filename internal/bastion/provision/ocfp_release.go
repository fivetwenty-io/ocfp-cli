package provision

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/releaseverify"
)

const (
	// ocfpReleaseRepo is the GitHub repository that publishes ocfp releases.
	ocfpReleaseRepo = "fivetwenty-io/ocfp-cli"
	// OCFPInstallPath is where the bastion expects the ocfp binary. The
	// locators in directories.go and ocfp.go both search this path, so the
	// release install must land here rather than the /usr/bin the deb and rpm
	// packages would use.
	OCFPInstallPath = "/usr/local/bin/ocfp"
)

// ErrOCFPReleaseInvalid is the error every refusal of an OCFPRelease wraps.
var ErrOCFPReleaseInvalid = errors.New("the ocfp release to install is invalid")

// sha256Hex is a lower-case hex SHA-256, the only form a digest takes in
// a verified SHA256SUMS file.
var sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)

// OCFPRelease is an ocfp release whose signature set the workstation has
// verified. Digests maps each linux architecture of
// releaseverify.LinuxArches that the release ships to the SHA-256 of its
// tarball, read from the verified SHA256SUMS file.
type OCFPRelease struct {
	Version string
	Digests map[string]string
}

// OCFPReleaseFromVerified takes the version and the linux tarball
// digests of a verified release.
func OCFPReleaseFromVerified(v releaseverify.Verified) OCFPRelease {
	return OCFPRelease{Version: v.Version, Digests: v.LinuxTarballDigests()}
}

// validate refuses a version outside the release pattern and a digest
// that is not a lower-case hex SHA-256 for a known architecture. Both
// are spliced into the script, so nothing else may reach it.
func (r OCFPRelease) validate() error {
	if !releaseverify.ValidVersion(r.Version) {
		return fmt.Errorf("%w: %q is not a release version", ErrOCFPReleaseInvalid, r.Version)
	}

	if len(r.Digests) == 0 {
		return fmt.Errorf("%w: release %s has no verified linux tarball digest", ErrOCFPReleaseInvalid, r.Version)
	}

	known := map[string]bool{}
	for _, arch := range releaseverify.LinuxArches() {
		known[arch] = true
	}

	for arch, digest := range r.Digests {
		if !known[arch] {
			return fmt.Errorf("%w: %q is not a linux architecture a release ships", ErrOCFPReleaseInvalid, arch)
		}

		if !sha256Hex.MatchString(digest) {
			return fmt.Errorf("%w: the %s digest is not a lower-case hex SHA-256", ErrOCFPReleaseInvalid, arch)
		}
	}

	return nil
}

// GenerateOCFPReleaseInstallScript returns a bash fragment that installs
// the ocfp CLI on the bastion from the published GitHub release rel. The
// script runs inside the phase preamble, so it can rely on set -euo
// pipefail and the log_* helpers.
//
// The workstation has already verified the release's signature set, and
// rel carries the tarball digests it read from the verified SHA256SUMS
// file. The bastion never downloads a SHA256SUMS file. It copies the
// tarball into a directory that only root can write, made with sudo
// mktemp -d, checks the copy there against the verified digest, and
// extracts and installs from that directory, so nothing can change the
// tarball between the check and the install.
//
// The tarball is used instead of the deb or rpm so the binary lands at
// /usr/local/bin/ocfp where every bastion locator already looks. Unless
// force is set, an install whose `ocfp version` banner already reports
// the wanted version is skipped so re-runs stay cheap, unless that ocfp
// doesn't report the shipped signing roots, which includes an ocfp whose
// version output can't be read or carries no roots at all.
//
// forWorker refuses a release that lacks a command the bloc worker's setup
// needs. ocfpSwapFunctions says how the new ocfp takes the installed one's
// place, and when it doesn't.
func GenerateOCFPReleaseInstallScript(rel OCFPRelease, force, forWorker bool) (string, error) {
	if err := rel.validate(); err != nil {
		return "", err
	}

	lines := make([]string, 0, scriptBufferBase)

	lines = append(lines,
		"# OCFP CLI release install",
		"",
		`OCFP_INSTALL_PATH="`+OCFPInstallPath+`"`,
		"OCFP_VERSION='"+rel.Version+"'",
		`log_info "Installing ocfp ${OCFP_VERSION}, whose signed SHA256SUMS the workstation verified"`,
		"",
	)

	lines = append(lines, ocfpSwapFunctions()...)
	lines = append(lines, "")
	lines = append(lines, ocfpReleaseArchLines(rel)...)
	lines = append(lines, "")

	if force {
		lines = append(lines, `log_info "Forcing reinstall of ocfp ${OCFP_VERSION}"`)
	} else {
		// A matching version is kept only when the installed ocfp's JSON
		// version output names the shipped roots. Anything else, the test
		// roots, no roots field, or output that can't be read, reinstalls,
		// so a lab build that carries the release's version is replaced.
		lines = append(lines,
			`if [ -x "${OCFP_INSTALL_PATH}" ] && grep -qF "OCFP CLI v${OCFP_VERSION} " <<<"$("${OCFP_INSTALL_PATH}" version 2>/dev/null)" \`,
			`    && OCFP_VERSION_JSON="$("${OCFP_INSTALL_PATH}" --no-log version --output json 2>/dev/null)" \`,
			`    && grep -qE '"signingRoots": *"shipped"' <<<"${OCFP_VERSION_JSON}"; then`,
			`    log_info "ocfp ${OCFP_VERSION} is already installed at ${OCFP_INSTALL_PATH}"`,
			"else",
		)
	}

	lines = append(lines, ocfpReleaseDownloadLines(forWorker)...)

	if !force {
		lines = append(lines, "fi")
	}

	lines = append(lines,
		"",
		`"${OCFP_INSTALL_PATH}" version`,
	)

	return strings.Join(lines, "\n"), nil
}

// GenerateOCFPCompletionsScript returns a bash fragment that writes the ocfp
// shell completions from the installed binary into the system completion
// directories. It works for a release download and a local upload alike, and
// re-running it simply refreshes the files.
func GenerateOCFPCompletionsScript() string {
	return strings.Join([]string{
		"# OCFP CLI shell completions",
		"",
		`OCFP_INSTALL_PATH="` + OCFPInstallPath + `"`,
		`if [ ! -x "${OCFP_INSTALL_PATH}" ]; then`,
		`    log_warning "ocfp is not installed at ${OCFP_INSTALL_PATH}; skipping shell completions"`,
		"else",
		"    sudo mkdir -p /usr/share/bash-completion/completions /usr/share/zsh/site-functions /usr/share/fish/vendor_completions.d",
		`    "${OCFP_INSTALL_PATH}" completion bash | sudo tee /usr/share/bash-completion/completions/ocfp >/dev/null`,
		`    "${OCFP_INSTALL_PATH}" completion zsh | sudo tee /usr/share/zsh/site-functions/_ocfp >/dev/null`,
		`    "${OCFP_INSTALL_PATH}" completion fish | sudo tee /usr/share/fish/vendor_completions.d/ocfp.fish >/dev/null`,
		`    log_success "Installed ocfp shell completions"`,
		"fi",
	}, "\n")
}

// ocfpReleaseArchLines maps the bastion's architecture onto the release
// asset naming and the verified digest of that architecture's tarball. An
// architecture the verified release has no tarball for fails before any
// download.
func ocfpReleaseArchLines(rel OCFPRelease) []string {
	unames := map[string]string{"amd64": "x86_64", "arm64": "aarch64|arm64"}

	lines := []string{
		"# Map the bastion architecture onto the release asset naming and the",
		"# tarball digest the workstation read from the verified SHA256SUMS",
		`case "$(uname -m)" in`,
	}

	for _, arch := range releaseverify.LinuxArches() {
		digest, ok := rel.Digests[arch]
		if !ok {
			lines = append(lines,
				`    `+unames[arch]+`) log_error "the verified ocfp release ${OCFP_VERSION} has no linux `+arch+` tarball"; exit 1 ;;`)

			continue
		}

		lines = append(lines, `    `+unames[arch]+`) OCFP_ARCH="`+arch+`"; OCFP_SHA256='`+digest+`' ;;`)
	}

	return append(lines,
		`    *) log_error "unsupported architecture for the ocfp release: $(uname -m)"; exit 1 ;;`,
		"esac",
	)
}

// ocfpReleaseDownloadLines fetches the release tarball, checks it in a
// root-owned directory against the verified digest, and installs it from
// there. Every line is indented for the else branch it may live in.
func ocfpReleaseDownloadLines(forWorker bool) []string {
	return []string{
		`    OCFP_ASSET="ocfp_${OCFP_VERSION}_linux_${OCFP_ARCH}.tar.gz"`,
		`    OCFP_URL="https://github.com/` + ocfpReleaseRepo + `/releases/download/v${OCFP_VERSION}/${OCFP_ASSET}"`,
		`    OCFP_DL="$(mktemp -d)"`,
		"",
		`    log_info "Downloading ${OCFP_URL}"`,
		`    curl -fsSL "${OCFP_URL}" -o "${OCFP_DL}/${OCFP_ASSET}"`,
		"",
		"    # Check a copy in a directory only root can write, so nothing can",
		"    # change the tarball between the check and the install.",
		`    OCFP_ROOT_DIR="$(sudo mktemp -d)"`,
		`    sudo chmod 0700 "${OCFP_ROOT_DIR}"`,
		`    sudo install -m 0600 -o root -g root "${OCFP_DL}/${OCFP_ASSET}" "${OCFP_ROOT_DIR}/ocfp.tar.gz"`,
		`    rm -rf "${OCFP_DL}"`,
		`    if ! printf '%s  %s\n' "${OCFP_SHA256}" "${OCFP_ROOT_DIR}/ocfp.tar.gz" | sudo sha256sum -c --quiet --strict -; then`,
		`        log_error "${OCFP_ASSET} does not match the SHA-256 the workstation verified; nothing was installed"`,
		"        exit 1",
		"    fi",
		`    log_success "Checksum verified for ${OCFP_ASSET}"`,
		"",
		`    sudo mkdir -m 0700 "${OCFP_ROOT_DIR}/extract"`,
		`    sudo tar --no-same-owner --no-same-permissions -C "${OCFP_ROOT_DIR}/extract" -xzf "${OCFP_ROOT_DIR}/ocfp.tar.gz" ocfp`,
		`    if sudo test -L "${OCFP_ROOT_DIR}/extract/ocfp" || ! sudo test -f "${OCFP_ROOT_DIR}/extract/ocfp"; then`,
		`        log_error "${OCFP_ASSET} holds no regular ocfp file; nothing was installed"`,
		"        exit 1",
		"    fi",
		"    # The tarball's digest covers this file, and its own digest covers the",
		"    # copy that the swap makes.",
		`    OCFP_BIN_SHA256="$(sudo sha256sum "${OCFP_ROOT_DIR}/extract/ocfp" | cut -d" " -f1)"`,
		`    ocfp_swap "${OCFP_ROOT_DIR}/extract/ocfp" "${OCFP_BIN_SHA256}" ` + yesNo(forWorker),
		`    sudo rm -rf "${OCFP_ROOT_DIR}"`,
		`    OCFP_ROOT_DIR=""`,
		`    log_success "Installed ocfp ${OCFP_VERSION} to ${OCFP_INSTALL_PATH}"`,
	}
}
