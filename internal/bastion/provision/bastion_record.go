package provision

import (
	"fmt"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

// BastionHostKeyRecordScript returns the script that records fingerprint,
// the bastion's ed25519 host key fingerprint, in the bloc's bastion leaf.
// It runs on the bastion, so the record lands in the bloc's own vault and
// not in the workstation's inception vault, which the bloc build stops at
// its close. It resolves the bloc's target the way vault_populate does,
// refuses when the bloc has none, and writes only when the leaf holds
// another value. safe set merges the key into the leaf, so any other key
// stays. The fingerprint is checked first, so the script holds nothing but
// a SHA256 fingerprint in single quotes.
func BastionHostKeyRecordScript(fingerprint string) (string, error) {
	err := vault.CheckHostKeyFingerprint(fingerprint)
	if err != nil {
		return "", fmt.Errorf("building the host key record script: %w", err)
	}

	recordPath := strings.Join([]string{
		vault.SecretPrefix, vault.ConfigPrefix, "${OCFP_BLOC}", vault.MgmtEnvType, vault.BastionLeaf,
	}, "/")

	lines := make([]string, 0, scriptBufferOCFP2)
	lines = append(lines,
		"# Record the bastion's ed25519 host key fingerprint",
		"",
		`if [ -z "${OCFP_BLOC:-}" ]; then`,
		`    log_error "host key record: OCFP_BLOC is not set"`,
		"    exit 1",
		"fi",
		"",
		fmt.Sprintf(`BASTION_RECORD_PATH="%s"`, recordPath),
		"BASTION_HOST_KEY_FINGERPRINT='"+fingerprint+"'",
		"",
	)

	lines = append(lines, blocSafeTargetSnippet("")...)
	lines = append(lines,
		`if [ -z "$BLOC_SAFE_TARGET" ]; then`,
		`    log_error "host key record: ${BLOC_MARKER_FAULT:-no safe target is registered for bloc ${OCFP_BLOC} (expected ${OCFP_BLOC}-mgmt or ${OCFP_BLOC}-inception)}"`,
		"    exit 1",
		"fi",
		"",
		`BASTION_RECORDED_FINGERPRINT=""`,
		fmt.Sprintf(`if ocfp_bloc_safe exists "${BASTION_RECORD_PATH}:%s"; then`, vault.BastionHostKeyFingerprintKey),
		fmt.Sprintf(`    BASTION_RECORDED_FINGERPRINT="$(ocfp_bloc_safe get "${BASTION_RECORD_PATH}:%s")"`,
			vault.BastionHostKeyFingerprintKey),
		"fi",
		"",
		`if [ "$BASTION_RECORDED_FINGERPRINT" = "$BASTION_HOST_KEY_FINGERPRINT" ]; then`,
		`    log_info "host key record: ${BASTION_RECORD_PATH} already holds the bastion's host key fingerprint"`,
		"else",
		fmt.Sprintf(`    ocfp_bloc_safe set "$BASTION_RECORD_PATH" "%s=${BASTION_HOST_KEY_FINGERPRINT}" >/dev/null`,
			vault.BastionHostKeyFingerprintKey),
		`    if [ -n "$BASTION_RECORDED_FINGERPRINT" ]; then`,
		`        log_success "host key record: replaced the bastion's host key fingerprint at ${BASTION_RECORD_PATH}"`,
		"    else",
		`        log_success "host key record: recorded the bastion's host key fingerprint at ${BASTION_RECORD_PATH}"`,
		"    fi",
		"fi",
	)

	return strings.Join(lines, "\n"), nil
}
