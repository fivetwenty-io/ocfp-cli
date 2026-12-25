package provision

import (
	"slices"

	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

// blocMarkerSnippet reads, in ocfp's state directory on this host, the
// record that `ocfp vault migrate` moved the secrets of the bloc named by
// OCFP_BLOC into its mgmt vault. It sets BLOC_VAULT_MIGRATED to yes or no,
// and BLOC_MARKER_FAULT to why the record cannot be read, or to nothing. The
// record is absent only when nothing is at its path, so a state directory
// that cannot be searched, or something other than a file in the record's
// place, is a fault and never a no. A script that chooses a vault stops on
// the fault. Each line is prefixed with indent.
//
// The directory mirrors config.StateHome: OCFP_HOME when set, else
// $XDG_STATE_HOME/ocfp, else ~/.local/state/ocfp. The loop finds the
// nearest thing that is there on the way to the record, as marker.Held does.
func blocMarkerSnippet(indent string) []string {
	return indented(indent, []string{
		"BLOC_VAULT_MIGRATED=no",
		`BLOC_MARKER_FAULT=""`,
		`OCFP_MARKER="${OCFP_HOME:-${XDG_STATE_HOME:-${HOME:-}/.local/state}/ocfp}/${OCFP_BLOC}/` + vault.MigratedMarkerName + `"`,
		`OCFP_MARKER_AT="$OCFP_MARKER"`,
		`while [ ! -e "$OCFP_MARKER_AT" ] && [ ! -L "$OCFP_MARKER_AT" ]; do`,
		`    case "$OCFP_MARKER_AT" in`,
		`        /*/*|[!/]*/*) OCFP_MARKER_AT="${OCFP_MARKER_AT%/*}" ;;`,
		`        /*) OCFP_MARKER_AT=/ ;;`,
		`        *) OCFP_MARKER_AT=. ;;`,
		"    esac",
		"done",
		`if [ "$OCFP_MARKER_AT" = "$OCFP_MARKER" ]; then`,
		`    if [ -f "$OCFP_MARKER" ]; then`,
		"        BLOC_VAULT_MIGRATED=yes",
		"    else",
		`        BLOC_MARKER_FAULT="the ` + vault.MigratedMarkerName + ` marker cannot be read: $OCFP_MARKER is not a file"`,
		"    fi",
		`elif [ ! -d "$OCFP_MARKER_AT" ] || [ ! -x "$OCFP_MARKER_AT" ]; then`,
		`    BLOC_MARKER_FAULT="the ` + vault.MigratedMarkerName + ` marker cannot be read: $OCFP_MARKER_AT cannot be searched"`,
		"fi",
	})
}

// indented returns lines, each prefixed with indent.
func indented(indent string, lines []string) []string {
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		out = append(out, indent+line)
	}

	return out
}

// blocSafeTargetSnippet resolves the bloc's own safe target into
// BLOC_SAFE_TARGET and defines ocfp_bloc_safe, which runs safe pinned to that
// target with -T. Each line is prefixed with indent.
//
// safe's current target belongs to the operator, and ocfp registers its own
// targets without selecting them, so a bare safe read on the bastion would
// reach whichever vault the operator chose, or none. The bloc's
// <bloc>-inception target holds the bloc's secrets until `ocfp vault
// migrate` records the move in ocfp's state directory, and the bloc vault's
// <bloc>-mgmt target wins from then on, the same order the CLI's own reads
// use. Deploying the mgmt vault registers its target before any secret
// moves, so the target alone never decides. Each name falls back to the
// other when it is not registered. Both are matched whole, as fixed
// strings, so a sibling bloc's target never counts. With neither
// registered, ocfp_bloc_safe refuses instead of falling back to the current
// target. When the record of the move cannot be read, no target is chosen,
// BLOC_MARKER_FAULT and stderr say why, and ocfp_bloc_safe refuses too.
//
// The script may define ocfp_bloc_safe more than once when generated parts
// are joined, which is harmless because every definition is the same.
func blocSafeTargetSnippet(indent string) []string {
	head := []string{
		"# safe's current target belongs to the operator, so every vault read",
		"# here names the bloc's own target with -T: the inception target until",
		"# `ocfp vault migrate` records the move in ocfp's state directory, and",
		"# the bloc vault's mgmt target from then on. Names",
		"# are matched whole, as fixed strings, so a sibling bloc's target never",
		"# counts. grep reads all of safe's output rather than quitting early,",
		"# and the listing ends in || true, so neither SIGPIPE nor pipefail can",
		"# end the script when safe is missing or lists nothing. SAFE_TARGET is",
		"# dropped, because safe refuses to list targets when it names one that",
		"# safe does not know.",
		`BLOC_SAFE_TARGET=""`,
		`BLOC_MARKER_FAULT=""`,
		`if [ -n "${OCFP_BLOC:-}" ]; then`,
		`    OCFP_SAFE_TARGET_NAMES="$(env -u SAFE_TARGET safe targets --json 2>&1 | grep -o '"name"[[:space:]]*:[[:space:]]*"[^"]*"' | sed 's/^"name"[[:space:]]*:[[:space:]]*"\(.*\)"$/\1/' || true)"`,
	}

	tail := []string{
		`    OCFP_SAFE_FIRST="${OCFP_BLOC}-inception"`,
		`    OCFP_SAFE_SECOND="${OCFP_BLOC}-mgmt"`,
		`    if [ "$BLOC_VAULT_MIGRATED" = yes ]; then`,
		`        OCFP_SAFE_FIRST="${OCFP_BLOC}-mgmt"`,
		`        OCFP_SAFE_SECOND="${OCFP_BLOC}-inception"`,
		"    fi",
		`    if [ -n "$BLOC_MARKER_FAULT" ]; then`,
		`        OCFP_SAFE_TARGET_NAMES=""`,
		`        printf '%s, so no vault is chosen for bloc %s\n' "$BLOC_MARKER_FAULT" "$OCFP_BLOC" >&2`,
		"    fi",
		`    for OCFP_SAFE_CANDIDATE in "$OCFP_SAFE_FIRST" "$OCFP_SAFE_SECOND"; do`,
		`        if printf '%s\n' "$OCFP_SAFE_TARGET_NAMES" | grep -Fx -- "$OCFP_SAFE_CANDIDATE" >/dev/null; then`,
		`            BLOC_SAFE_TARGET="$OCFP_SAFE_CANDIDATE"`,
		"            break",
		"        fi",
		"    done",
		"fi",
		"# Runs safe against the bloc's own target, and refuses when the bloc has",
		"# none rather than read whichever target is current.",
		"ocfp_bloc_safe() {",
		`    if [ -z "$BLOC_SAFE_TARGET" ]; then`,
		`        printf '%s\n' "${BLOC_MARKER_FAULT:-no safe target is registered for bloc ${OCFP_BLOC:-}}" >&2`,
		"        return 1",
		"    fi",
		`    safe -T "$BLOC_SAFE_TARGET" "$@"`,
		"}",
	}

	return indented(indent, slices.Concat(head, blocMarkerSnippet("    "), tail))
}
