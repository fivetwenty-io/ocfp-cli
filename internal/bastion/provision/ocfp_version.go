package provision

import (
	"regexp"
	"strings"
)

// populateOCFPMarker starts the line in which the populate script names the
// ocfp it runs. The version follows, or populateOCFPUnknown, and then where
// the script found that ocfp. ocfpNowhere alone follows when it found none.
const (
	populateOCFPMarker  = "ocfp-version: "
	populateOCFPUnknown = "unknown"
	ocfpAtInstallPath   = "installed"
	ocfpInHome          = "home"
	ocfpNowhere         = "none"
)

// uncheckedReposMarker starts the line in which the deployment repositories
// script says that no ocfp could check the env files, so that it made no
// repository. Where the script found the ocfp follows.
const uncheckedReposMarker = "ocfp-envfiles: "

// ocfpVersionText is what a version may hold.
var ocfpVersionText = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z.+-]*$`)

// PopulateOCFP is the ocfp that ran vault populate on the bastion, or word
// that there was none.
type PopulateOCFP struct {
	// Missing says that the script found no ocfp, so it ran nothing.
	Missing bool
	// Version has no leading v. It is empty when the script couldn't read it.
	Version string
	// InHome says that it was a copy in the login's home directory, which
	// the script finds before the installed one.
	InHome bool
}

// ParsePopulateOCFP reads which ocfp the populate script ran from what the
// script printed. It reports false when the script named none. The first
// marker wins, because the script prints it before populate prints anything.
func ParsePopulateOCFP(out string) (PopulateOCFP, bool) {
	for line := range strings.SplitSeq(out, "\n") {
		rest, ok := strings.CutPrefix(strings.TrimRight(line, "\r"), populateOCFPMarker)
		if !ok {
			continue
		}

		version, place, _ := strings.Cut(rest, " ")
		if version == ocfpNowhere {
			return PopulateOCFP{Missing: true}, true
		}

		if version == populateOCFPUnknown || !ocfpVersionText.MatchString(version) {
			version = ""
		}

		return PopulateOCFP{Version: version, InHome: place == ocfpInHome}, true
	}

	return PopulateOCFP{}, false
}

// UncheckedRepos says why a deployment directory was not made a git
// repository. The bastion has no ocfp, or it has one that can't check the
// directory's files.
type UncheckedRepos struct {
	// NoOCFP says that the script found no ocfp at all.
	NoOCFP bool
	// InHome says that the ocfp was a copy in the login's home directory.
	InHome bool
}

// ParseUncheckedRepos reads what the deployment repositories script, or the
// configure script that holds the same block, printed. It reports false
// when every directory was in a repository or an ocfp could check it.
func ParseUncheckedRepos(out string) (UncheckedRepos, bool) {
	for line := range strings.SplitSeq(out, "\n") {
		place, ok := strings.CutPrefix(strings.TrimRight(line, "\r"), uncheckedReposMarker)
		if ok {
			return UncheckedRepos{NoOCFP: place == ocfpNowhere, InHome: place == ocfpInHome}, true
		}
	}

	return UncheckedRepos{}, false
}

// ocfpPlaceFunction defines ocfp_place, which says where the script found
// the ocfp it runs.
func ocfpPlaceFunction() []string {
	return []string{
		"# Say where the ocfp that runs came from",
		"ocfp_place() {",
		`    if [ -z "$OCFP_CLI_PATH" ]; then echo ` + ocfpNowhere + "; return; fi",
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
