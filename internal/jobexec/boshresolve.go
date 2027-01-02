package jobexec

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
)

// envBOSHResolutions names the resolutions to apply, separated by commas.
const envBOSHResolutions = "OCFP_BOSH_RESOLUTIONS"

// boshProblemOffers gives the resolutions that the director offers for each
// kind of problem. It leaves out ignore and close, which change nothing,
// because bosh already skips a problem that no name matches.
func boshProblemOffers() map[string][]string {
	return map[string][]string{
		"inactive_disk":       {"delete_disk", "activate_disk"},
		"missing_disk":        {"delete_disk_reference"},
		"missing_vm":          {"recreate_vm_without_wait", "recreate_vm", "delete_vm_reference"},
		"mount_info_mismatch": {"reattach_disk", "reattach_disk_and_reboot"},
		"unresponsive_agent":  {"reboot_vm", "recreate_vm_without_wait", "recreate_vm", "delete_vm", "delete_vm_reference"},
		"invalid_problem":     {},
	}
}

// boshProblemRow is a row of the problems that bosh lists before it applies
// a resolution, with the kind of the problem.
var boshProblemRow = regexp.MustCompile(`^\s*[0-9]+\s+([a-z]+(?:_[a-z]+)+)\s`)

// boshResolutions is the resolutions that a request names, each once.
func boshResolutions(value boshValue) ([]string, error) {
	refusal := errors.New("the resolutions are not a list of names that a cloud check offers, each once and separated by commas")
	names := strings.Split(value(envBOSHResolutions), ",")

	for i, name := range names {
		offered := false
		for _, offers := range boshProblemOffers() {
			offered = offered || slices.Contains(offers, name)
		}

		if !offered || slices.Contains(names[:i], name) {
			return nil, refusal
		}
	}

	return names, nil
}

// boshCloudCheckResolveArgs applies to each problem the first of the named
// resolutions that the problem offers.
func boshCloudCheckResolveArgs(value boshValue) ([]string, error) {
	names, err := boshResolutions(value)
	if err != nil {
		return nil, err
	}

	args := []string{"bosh", "--parent", "cloud-check", "-n"}
	for _, name := range names {
		args = append(args, "--resolution="+name)
	}

	return args, nil
}

// boshResolved is what a cloud check said of the problems it found.
type boshResolved struct {
	names []string

	// matched is set by a problem that a name may have resolved.
	matched bool

	// skipped counts, by kind, the problems that offer none of the names,
	// and unknown those of a kind that boshProblemOffers does not list.
	skipped, unknown map[string]int
}

// hear takes one line of genesis's output.
func (r *boshResolved) hear(line string) {
	m := boshProblemRow.FindStringSubmatch(line)
	if m == nil {
		return
	}

	offers, known := boshProblemOffers()[m[1]]

	switch {
	case !known:
		r.matched = true
		r.unknown[m[1]]++
	case slices.ContainsFunc(r.names, func(n string) bool { return slices.Contains(offers, n) }):
		r.matched = true
	default:
		r.skipped[m[1]]++
	}
}

// left says which problems the run left as they were, or may have, one line
// for each. bosh says nothing of a problem that it skips.
func (r *boshResolved) left() []string {
	var lines []string

	if len(r.skipped) > 0 {
		lines = append(lines, "problems that offer none of the chosen resolutions, which BOSH left as they were: "+countKinds(r.skipped))
	}

	if len(r.unknown) > 0 {
		lines = append(lines, "problems of a kind that this ocfp does not know, which BOSH may have left as they were: "+countKinds(r.unknown))
	}

	return lines
}

// countKinds is how many problems there are, and how many of each kind.
func countKinds(kinds map[string]int) string {
	total := 0
	each := make([]string, 0, len(kinds))

	for _, kind := range slices.Sorted(maps.Keys(kinds)) {
		total += kinds[kind]
		each = append(each, fmt.Sprintf("%d %s", kinds[kind], kind))
	}

	return fmt.Sprintf("%d (%s)", total, strings.Join(each, ", "))
}

// judge refuses a run that found problems and could have resolved none. bosh
// skips them and reports success.
func (r *boshResolved) judge() error {
	if len(r.skipped) > 0 && !r.matched {
		return mgmtenv.Refuse(codeBOSHNothingResolved, "none of the problems that BOSH found offers a resolution that was chosen, so nothing was changed; run a cloud check again, and choose from what it finds")
	}

	return nil
}

// The bosh.cloudcheck-resolve verb registers itself in the verb table.
var _ = registerVerb(verbs, &verbErrs, verb{name: "bosh.cloudcheck-resolve", cancelBudget: boshOpBudget, run: runBOSHCloudCheckResolve})

func runBOSHCloudCheckResolve(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	resolved := &boshResolved{skipped: map[string]int{}, unknown: map[string]int{}}
	build := func(value boshValue) ([]string, error) {
		args, err := boshCloudCheckResolveArgs(value)
		if err != nil {
			return nil, err
		}

		resolved.names, err = boshResolutions(value)

		return args, err
	}

	worked := func() error {
		for _, line := range resolved.left() {
			err := j.Log("stderr", "bosh.cloudcheck-resolve: "+line)
			if err != nil {
				return err
			}
		}

		return resolved.judge()
	}

	return runBOSHOpWith(ctx, j, "bosh.cloudcheck-resolve", true, build, boshHooks{hear: resolved.hear, worked: worked})
}
