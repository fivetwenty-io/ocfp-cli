package blocmark

import (
	"fmt"
	"slices"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
)

// The tags that the Proxmox BOSH CPI writes on its guests.
const (
	directorPrefix   = "director--"
	deploymentPrefix = "deployment--"
	ownerPrefix      = "bosh-owner--"
	parkerTag        = "bosh-parker"
	// createEnv is what the CPI writes as the director of a VM that
	// "bosh create-env" made.
	createEnv = "bosh-init"
)

// The environments a bloc has, and what their directors are named after.
const (
	mgmtEnv        = "-mgmt-"
	ocfEnv         = "-ocf-"
	directorSuffix = "bosh"
)

// cpiValue cleans name as the Proxmox BOSH CPI cleans a tag's value, in the
// lower case that Proxmox stores it in. The CPI cuts no value short, but it
// drops whole tags when a guest's list grows past its limit.
func cpiValue(name string) string {
	cleaned := []byte(strings.ToLower(name))

	for i, c := range cleaned {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			cleaned[i] = '-'
		}
	}

	return strings.Trim(string(cleaned), "-")
}

// tagValues returns what follows prefix in each of guest's tags that has it.
func tagValues(guest *cpi.Instance, prefix string) []string {
	var values []string

	for tag := range guest.Tags {
		if value, ok := strings.CutPrefix(strings.ToLower(tag), prefix); ok && !slices.Contains(values, value) {
			values = append(values, value)
		}
	}

	return values
}

// protected reports whether guest is one that no teardown deletes: a disk
// parker or a disk holder, which hold detached persistent disks, or a
// template.
func protected(guest *cpi.Instance) bool {
	return guest.Template || isParker(guest) || isHolder(guest)
}

func isParker(guest *cpi.Instance) bool {
	for tag := range guest.Tags {
		if strings.EqualFold(tag, parkerTag) {
			return true
		}
	}

	return false
}

// directorNames returns what the directors of the bloc named name are called.
func directorNames(name string) []string {
	return []string{cpiValue(name + mgmtEnv + directorSuffix), cpiValue(name + ocfEnv + directorSuffix)}
}

// directorsBlocs adds to others the blocs that only a director's or a
// director's deployment's name shows to be on the cluster.
func (r *Rule) directorsBlocs(guests []*cpi.Instance) {
	for _, guest := range guests {
		if guest == nil {
			continue
		}

		for _, value := range append(tagValues(guest, directorPrefix), tagValues(guest, deploymentPrefix)...) {
			for _, env := range []string{mgmtEnv, ocfEnv} {
				name, ok := strings.CutSuffix(value, env+directorSuffix)
				if !ok || name == "" || r.isOwnName(name) || slices.Contains(r.others, name) {
					continue
				}

				r.others = append(r.others, name)
			}
		}
	}
}

// isOwnName reports whether name, cleaned as the CPI cleans it, is the bloc's.
func (r *Rule) isOwnName(name string) bool {
	return slices.ContainsFunc(r.names, func(own string) bool { return cpiValue(own) == name })
}

// deploymentIsAnothers reports whether the deployment's name begins with
// another bloc's "<other>-mgmt-" or "<other>-ocf-", and with none of the
// bloc's own that is as long.
func (r *Rule) deploymentIsAnothers(deployment string) bool {
	longest := func(names []string) int {
		fit := 0

		for _, name := range names {
			for _, env := range []string{mgmtEnv, ocfEnv} {
				if start := cpiValue(name) + env; strings.HasPrefix(deployment, start) {
					fit = max(fit, len(start))
				}
			}
		}

		return fit
	}

	return longest(r.others) > longest(r.names)
}

// runsAnothersDeployment reports whether one of deployments is another bloc's.
// On a guest of the bloc's director that also means any deployment named for an
// environment that isn't the bloc's, whether or not anything else names it.
func (r *Rule) runsAnothersDeployment(directors, deployments []string) bool {
	ownDirector := slices.ContainsFunc(directors, r.isOwnDirector)

	return slices.ContainsFunc(deployments, func(deployment string) bool {
		return r.deploymentIsAnothers(deployment) || (ownDirector && r.isForeignEnvironment(deployment))
	})
}

// isForeignEnvironment reports whether the deployment is named for a mgmt or
// ocf environment, and not for one of the bloc's.
func (r *Rule) isForeignEnvironment(deployment string) bool {
	if !strings.Contains(deployment, mgmtEnv) && !strings.Contains(deployment, ocfEnv) {
		return false
	}

	return !slices.ContainsFunc(r.names, func(own string) bool {
		name := cpiValue(own)

		return strings.HasPrefix(deployment, name+mgmtEnv) || strings.HasPrefix(deployment, name+ocfEnv)
	})
}

// Unproven reports whether guest names the bloc's director and no deployment,
// and nothing else says whose it is. A VM that the director runs for another
// bloc looks like this when the CPI has dropped its deployment tag.
func (r *Rule) Unproven(guest *cpi.Instance) bool {
	if guest == nil || protected(guest) {
		return false
	}

	ours, another := r.read(guest)

	return !ours && !another && slices.ContainsFunc(tagValues(guest, directorPrefix), r.isOwnDirector)
}

// read reports what guest's tags say: that it is the bloc's, and that it is
// another's. Tags that contradict each other make both true, or the second.
func (r *Rule) read(guest *cpi.Instance) (bool, bool) {
	var ours, another bool

	// No bloc has no guests.
	if len(r.directors) == 0 {
		return false, false
	}

	marks := marksOf(guest)
	for _, mark := range marks {
		ours = ours || mark == r.mark
		another = another || mark != r.mark
	}

	directors := tagValues(guest, directorPrefix)
	for _, director := range directors {
		switch {
		case r.isOwnDirector(director):
			// The CPI can drop a tag, so the director's name proves nothing
			// without the deployment beside it.
			ours = ours || len(tagValues(guest, deploymentPrefix)) == 1
		case director != createEnv:
			another = true
		}
	}

	deployments := tagValues(guest, deploymentPrefix)
	if r.runsAnothersDeployment(directors, deployments) || len(directors) > 1 || len(deployments) > 1 {
		another = true
	}

	// A create-env director VM names no director, only its deployment.
	if slices.Equal(directors, []string{createEnv}) && slices.Equal(deployments, []string{r.directors[0]}) {
		ours = true
	}

	return ours, another
}

// Conflicted reports whether one of guest's tags says it is the bloc's and
// another says it isn't.
func (r *Rule) Conflicted(guest *cpi.Instance) bool {
	if guest == nil || protected(guest) {
		return false
	}

	ours, another := r.read(guest)

	// The director's tag speaks for the bloc even where it isn't proof.
	return another && (ours || slices.ContainsFunc(tagValues(guest, directorPrefix), r.isOwnDirector))
}

// Stranded reports whether the bloc's director runs guest for another bloc, so
// that nobody could manage guest once the director is gone.
func (r *Rule) Stranded(guest *cpi.Instance) bool {
	if guest == nil || protected(guest) {
		return false
	}

	directors := tagValues(guest, directorPrefix)
	if !slices.ContainsFunc(directors, r.isOwnDirector) {
		return false
	}

	return slices.ContainsFunc(marksOf(guest), func(mark string) bool { return mark != r.mark }) ||
		r.runsAnothersDeployment(directors, tagValues(guest, deploymentPrefix)) ||
		slices.ContainsFunc(directors, func(director string) bool {
			return director != createEnv && !r.isOwnDirector(director)
		})
}

func (r *Rule) isOwnDirector(director string) bool {
	return slices.Contains(r.directors, director)
}

// Parkers returns the disk parkers among guests that belong to the bloc's
// directors. A parker carries its director's ID, and the director's VMs carry
// the same ID as their owner.
func (r *Rule) Parkers(guests []*cpi.Instance) []*cpi.Instance {
	var owners []string

	for _, guest := range guests {
		if guest == nil || protected(guest) {
			continue
		}

		directors := tagValues(guest, directorPrefix)
		ours, _ := r.read(guest)

		// A guest that the bloc's director runs for another still shows the
		// director's ID, and a create-env director VM shows it by deployment.
		if slices.ContainsFunc(directors, r.isOwnDirector) || (ours && len(directors) > 0) {
			owners = append(owners, tagValues(guest, ownerPrefix)...)
		}
	}

	var parkers []*cpi.Instance

	for _, guest := range guests {
		if guest == nil || guest.Template || !isParker(guest) {
			continue
		}

		if slices.ContainsFunc(tagValues(guest, directorPrefix), func(id string) bool { return slices.Contains(owners, id) }) {
			parkers = append(parkers, guest)
		}
	}

	return parkers
}

// checkCPINames refuses another bloc's name that the BOSH CPI would write the
// same as bloc's.
func checkCPINames(bloc string, names []string) error {
	for _, name := range names {
		if name != bloc && cpiValue(name) == cpiValue(bloc) {
			return fmt.Errorf("%w: %q and %q", ErrSameMark, bloc, name)
		}
	}

	return nil
}
