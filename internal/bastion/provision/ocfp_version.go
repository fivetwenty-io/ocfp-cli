package provision

import (
	"regexp"
	"strings"
)

// populateOCFPMarker starts the line in which the populate script names the
// ocfp it runs. The version follows, or populateOCFPUnknown, and then where
// the script found that ocfp.
const (
	populateOCFPMarker  = "ocfp-version: "
	populateOCFPUnknown = "unknown"
	ocfpAtInstallPath   = "installed"
	ocfpInHome          = "home"
)

// ocfpVersionText is what a version may hold.
var ocfpVersionText = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z.+-]*$`)

// PopulateOCFP is the ocfp that ran vault populate on the bastion.
type PopulateOCFP struct {
	// Version has no leading v. It is empty when the script couldn't read it.
	Version string
	// InHome says that it was a copy in the login's home directory, which
	// the script finds before the installed one.
	InHome bool
}

// ParsePopulateOCFP reads which ocfp the populate script ran from what the
// script printed. It reports false when the script ran none. The first
// marker wins, because the script prints it before populate prints anything.
func ParsePopulateOCFP(out string) (PopulateOCFP, bool) {
	for line := range strings.SplitSeq(out, "\n") {
		rest, ok := strings.CutPrefix(strings.TrimRight(line, "\r"), populateOCFPMarker)
		if !ok {
			continue
		}

		version, place, _ := strings.Cut(rest, " ")
		if version == populateOCFPUnknown || !ocfpVersionText.MatchString(version) {
			version = ""
		}

		return PopulateOCFP{Version: version, InHome: place == ocfpInHome}, true
	}

	return PopulateOCFP{}, false
}

// ocfpPlaceFunction defines ocfp_place, which says where the script found
// the ocfp it runs.
func ocfpPlaceFunction() []string {
	return []string{
		"# Say where the ocfp that runs came from",
		"ocfp_place() {",
		`    if [ "$OCFP_CLI_PATH" = "` + OCFPInstallPath + `" ]; then echo ` + ocfpAtInstallPath + "; else echo " + ocfpInHome + "; fi",
		"}",
		"",
	}
}

// populateOCFPMarkerLines prints the marker. An ocfp that can't say its
// version doesn't stop the populate.
func populateOCFPMarkerLines() []string {
	return []string{
		"    # Name the ocfp that runs, for init to compare with its own version",
		`    POPULATE_OCFP_VERSION="$("$OCFP_CLI_PATH" --version 2>/dev/null </dev/null | sed -n 's/^OCFP CLI v\([0-9A-Za-z][0-9A-Za-z.+-]*\) .*/\1/p' | head -n 1 || true)"`,
		`    echo "` + populateOCFPMarker + "${POPULATE_OCFP_VERSION:-" + populateOCFPUnknown + `} $(ocfp_place)"`,
	}
}
